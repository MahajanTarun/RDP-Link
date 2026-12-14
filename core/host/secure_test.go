package host

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOnePortServesBothAndOnlyThisMachineMayUsePlain(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile, err := SelfSignedCert(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	ln := newSniffListener(inner, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requireTLS(w, r) {
			_, _ = io.WriteString(w, map[bool]string{true: "tls", false: "plain"}[r.TLS != nil])
		}
	})}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	// A connection that says nothing must not hold up the others.
	silent, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // test only
	for scheme, want := range map[string]string{"http": "plain", "https": "tls"} {
		resp, err := client.Get(scheme + "://" + inner.Addr().String() + "/")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(got) != want {
			t.Fatalf("%s: got %q", scheme, got)
		}
	}
	_ = srv.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the listener did not stop")
	}
}

func TestPlainRequestFromAnotherMachineIsTurnedAway(t *testing.T) {
	ask := func(method, accept, remote string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://192.168.1.5:8088/ui?x=1", nil)
		r.Header.Set("Accept", accept)
		r.RemoteAddr = remote
		w := httptest.NewRecorder()
		if requireTLS(w, r) {
			w.Code = 0
		}
		return w
	}
	if w := ask("GET", "text/html,*/*", "192.168.1.9:5000"); w.Code != http.StatusTemporaryRedirect ||
		w.Header().Get("Location") != "https://192.168.1.5:8088/ui?x=1" {
		t.Fatalf("page: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := ask("POST", "text/html", "192.168.1.9:5000"); w.Code != http.StatusUpgradeRequired {
		t.Fatalf("post: %d", w.Code)
	}
	if w := ask("GET", "*/*", "[fe80::1]:5000"); w.Code != http.StatusUpgradeRequired {
		t.Fatalf("api: %d", w.Code)
	}
	if w := ask("GET", "*/*", "127.0.0.1:5000"); w.Code != 0 {
		t.Fatalf("this machine: %d", w.Code)
	}
}

func TestCodesMatchTheStandard(t *testing.T) {
	// RFC 6238, appendix B, last six digits.
	key := []byte("12345678901234567890")
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 2000000000: "279037"} {
		if got := codeAt(key, at/codeStep); got != want {
			t.Errorf("at %d: %s, want %s", at, got, want)
		}
	}
}

func loginTry(t *testing.T, a *Agent, fields map[string]string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	nonce := a.newChallenge("guest")
	body := map[string]string{"nonce": nonce, "proof": loginProof(a.Password, nonce)}
	for k, v := range fields {
		body[k] = strings.ReplaceAll(v, "NONCE", nonce)
	}
	if secret := body["useSecret"]; secret != "" {
		body["codeProof"] = loginProof(secret, nonce)
	}
	data, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/session", bytes.NewReader(data))
	w := httptest.NewRecorder()
	a.handleSession(w, r)
	return w, nonce
}

func TestTwoFactorLogin(t *testing.T) {
	a := New("1", "h", "secret-password", 0)
	a.TwoFactorFile = filepath.Join(t.TempDir(), "two-factor.json")
	if w, _ := loginTry(t, a, nil); w.Code != http.StatusOK {
		t.Fatalf("off: %d", w.Code)
	}
	secret, _, err := NewTwoFactorSecret("desk")
	if err != nil {
		t.Fatal(err)
	}
	if EnableTwoFactor(a.TwoFactorFile, secret, "000") == nil {
		t.Fatal("enabled with a wrong code")
	}
	key, _ := base32NoPad.DecodeString(secret)
	code := func() string { return codeAt(key, time.Now().Unix()/codeStep) }
	if err := EnableTwoFactor(a.TwoFactorFile, secret, code()); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(a.TwoFactorFile); info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("mode %v", info.Mode())
	}
	if w, _ := loginTry(t, a, nil); w.Code != http.StatusUnauthorized || w.Header().Get("X-Rdp-Need") != "code" {
		t.Fatalf("no code: %d", w.Code)
	}
	// A wrong password must not reveal that a code is needed.
	if w, _ := loginTry(t, a, map[string]string{"proof": "bad"}); w.Header().Get("X-Rdp-Need") != "" {
		t.Fatal("two-factor login shown to a guest without the password")
	}
	good := code()
	if w, _ := loginTry(t, a, map[string]string{"code": good}); w.Code != http.StatusOK {
		t.Fatalf("right code: %d %s", w.Code, w.Body)
	}
	if w, _ := loginTry(t, a, map[string]string{"code": good}); w.Code != http.StatusUnauthorized {
		t.Fatalf("used code: %d", w.Code)
	}
	if w, _ := loginTry(t, a, map[string]string{"useSecret": secret}); w.Code != http.StatusOK {
		t.Fatalf("local proof: %d", w.Code)
	}
	// The password header alone must not get around it.
	for _, path := range []string{"/info", "/media-token"} {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		r.Header.Set("X-Office-Password", a.Password)
		w := httptest.NewRecorder()
		if path == "/media-token" {
			a.handleMediaToken(w, r)
		} else if a.auth(w, r) {
			t.Fatal("the password header skipped the code")
		}
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
	for i := 0; i < maxWrongCodes; i++ {
		loginTry(t, a, map[string]string{"code": "123"})
	}
	a.fails = map[string]*failEntry{} // other addresses have their own limit
	if w, _ := loginTry(t, a, map[string]string{"code": code()}); w.Code != http.StatusTooManyRequests {
		t.Fatalf("guessing: %d", w.Code)
	}
	// A damaged file keeps the door shut.
	if err := os.WriteFile(a.TwoFactorFile, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if w, _ := loginTry(t, a, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("damaged file: %d", w.Code)
	}
	if err := DisableTwoFactor(a.TwoFactorFile); err != nil {
		t.Fatal(err)
	}
	if w, _ := loginTry(t, a, nil); w.Code != http.StatusOK {
		t.Fatalf("off again: %d", w.Code)
	}
}

func TestHostProofNamesTheCertificate(t *testing.T) {
	a := New("1", "h", "secret-password", 0)
	a.tlsPin = strings.Repeat("ab", 32)
	w, nonce := loginTry(t, a, nil)
	var answer struct{ HostProof string }
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if answer.HostProof != loginProof("secret-password", "rdplink-host|"+nonce+"|"+a.tlsPin) {
		t.Fatal("the proof does not name the certificate")
	}
}
