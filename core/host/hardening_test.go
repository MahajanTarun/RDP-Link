package host

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestThrottleKeyGroupsAddressesOneMachineOwns(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1":              "loopback",
		"::1":                    "loopback",
		"192.168.1.20":           "192.168.1.20",
		"::ffff:192.168.1.20":    "192.168.1.20",
		"fd00:1:2:3::10":         "fd00:1:2:3::/64",
		"fd00:1:2:3:ffff::99":    "fd00:1:2:3::/64",
		"fe80::1%en0":            "fe80::/64",
		"not-an-address":         "not-an-address",
		"2001:db8:aaaa:bbbb::42": "2001:db8:aaaa:bbbb::/64",
	}
	for in, want := range cases {
		if got := throttleKey(in); got != want {
			t.Errorf("throttleKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPagesCarrySecurityHeaders(t *testing.T) {
	startAgent(t, 18130)
	for _, path := range []string{"/", "/ui", "/info"} {
		resp, err := http.Get("http://127.0.0.1:18130" + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		for _, header := range []string{"Content-Security-Policy", "X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy"} {
			if resp.Header.Get(header) == "" {
				t.Errorf("%s: missing %s", path, header)
			}
		}
	}
}

func TestLogoutEndsTheSession(t *testing.T) {
	startAgent(t, 18131)
	base := "http://127.0.0.1:18131"
	resp, err := http.Post(base+"/session", "application/json", strings.NewReader(`{"password":"secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if body.Token == "" {
		t.Fatal("no session token")
	}
	get := func() int {
		req, _ := http.NewRequest(http.MethodGet, base+"/info", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: body.Token})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if status := get(); status != http.StatusOK {
		t.Fatalf("session before logout: %d", status)
	}
	req, _ := http.NewRequest(http.MethodPost, base+"/session/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: body.Token})
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	if cookie := resp.Header.Get("Set-Cookie"); !strings.Contains(cookie, "Max-Age=0") {
		t.Errorf("logout did not expire the cookie: %q", cookie)
	}
	if status := get(); status != http.StatusUnauthorized {
		t.Fatalf("session still valid after logout: %d", status)
	}
}

func TestChallengeFloodDoesNotEvictAnotherClient(t *testing.T) {
	a := New("123", "host", "secret", 0)
	victim := a.newChallenge("10.0.0.1")
	for i := 0; i < maxChallengesPerClient*50; i++ {
		a.newChallenge("10.0.0.66")
	}
	if !a.takeChallenge(victim) {
		t.Fatal("another client's flood evicted a pending login challenge")
	}
	a.chalMu.Lock()
	n := len(a.challenges)
	a.chalMu.Unlock()
	if n > maxChallengesPerClient {
		t.Fatalf("one client holds %d challenges, limit %d", n, maxChallengesPerClient)
	}
}

func TestGuestMicrophoneIsOptIn(t *testing.T) {
	startAgent(t, 18132)
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:18132/mic", nil)
	req.Header.Set("X-Office-Password", "secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("/mic without --allow-audio: %d, want 403", resp.StatusCode)
	}
}

func TestForwardedPortIsSandboxed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<script>fetch('/clipboard')</script>")
	}))
	defer upstream.Close()
	_, portStr, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "http://"))
	var port int
	fmt.Sscanf(portStr, "%d", &port)
	a := New("123", "host", "secret", 18133)
	a.Forwards = map[int]bool{port: true}
	go func() { _ = a.Serve() }()
	time.Sleep(200 * time.Millisecond)
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:18133/port/%d/", port), nil)
	req.Header.Set("X-Office-Password", "secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("forwarded port: %d", resp.StatusCode)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "sandbox") || strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("forwarded page is not sandboxed away from the host origin: %q", csp)
	}
}

func TestStalledRequestBodyIsCutOff(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the read deadline")
	}
	if got := bodyReadLimit("/session"); got != 30*time.Second {
		t.Fatalf("limit for /session: %v", got)
	}
	for _, path := range []string{"/mic", "/serial", "/camera/in", "/audio", "/port/80/x"} {
		if bodyReadLimit(path) != 0 {
			t.Errorf("%s must not get a read deadline", path)
		}
	}
	if os.Getenv("RDPLINK_SLOW_TESTS") == "" {
		return
	}
	startAgent(t, 18134)
	conn, err := net.Dial("tcp", "127.0.0.1:18134")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "POST /session HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{")
	_ = conn.SetReadDeadline(time.Now().Add(40 * time.Second))
	if _, err := io.ReadAll(conn); err != nil {
		t.Fatalf("stalled connection was not closed by the host: %v", err)
	}
}

func TestBindLimitsTheListenerToOneAddress(t *testing.T) {
	a := New("123", "host", "secret", 18135)
	a.Bind = "127.0.0.1"
	listeners, err := a.listen()
	if err != nil {
		t.Fatal(err)
	}
	defer listeners[0].Close()
	if len(listeners) != 1 || !strings.HasPrefix(listeners[0].Addr().String(), "127.0.0.1:") {
		t.Fatalf("bound to %v", listeners[0].Addr())
	}
	a.Bind = "not-an-ip"
	if _, err := a.listen(); err == nil {
		t.Fatal("a bind value that is not an address must be refused")
	}
}

func TestInputNeedsPost(t *testing.T) {
	startAgent(t, 18136)
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:18136/input", nil)
	req.Header.Set("X-Office-Password", "secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /input: %d", resp.StatusCode)
	}
}

func TestDirSizeCountsNestedFiles(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(dir+"/recordings", 0o700)
	_ = os.WriteFile(dir+"/a", make([]byte, 100), 0o600)
	_ = os.WriteFile(dir+"/recordings/b", make([]byte, 50), 0o600)
	if got := dirSize(dir); got != 150 {
		t.Fatalf("dirSize = %d", got)
	}
}
