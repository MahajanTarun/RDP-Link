package rendezvous

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MahajanTarun/Remote-Setu/core/relay"
	"github.com/gorilla/websocket"
)

// startTunnelledHost runs a fake host agent behind a relay and returns the
// guest-facing base URL (ws scheme) for it.
func startTunnelledHost(t *testing.T, agent http.Handler) string {
	t.Helper()
	local := httptest.NewServer(agent)
	t.Cleanup(local.Close)
	_, portText, _ := net.SplitHostPort(strings.TrimPrefix(local.URL, "http://"))
	port, _ := strconv.Atoi(portText)

	srv := NewServer()
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	peer := newTestPeer(t)
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go (&relay.Client{Rendezvous: ts.URL, PeerID: peer.id, PrivateKey: peer.priv,
		LocalPort: port, Done: done}).Run()
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv.mu.RLock()
		_, up := srv.tunnels[peer.id]
		srv.mu.RUnlock()
		if up {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("host tunnel did not come up")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return "ws" + strings.TrimPrefix(ts.URL, "http") + "/t/" + peer.id
}

func TestWebSocketPassesThroughTheRelay(t *testing.T) {
	up := websocket.Upgrader{}
	sawSession := make(chan string, 1)
	base := startTunnelledHost(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/serial" {
			http.NotFound(w, r)
			return
		}
		sawSession <- r.Header.Get("X-Rdp-Session")
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte("ready"))
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.WriteMessage(kind, append([]byte("echo:"), data...))
		}
	}))

	header := http.Header{"X-Rdp-Session": {"tok"}}
	guest, _, err := websocket.DefaultDialer.Dial(base+"/serial", header)
	if err != nil {
		t.Fatalf("guest could not open a WebSocket through the relay: %v", err)
	}
	defer guest.Close()
	_ = guest.SetReadDeadline(time.Now().Add(5 * time.Second))
	if got := <-sawSession; got != "tok" {
		t.Errorf("the host did not receive the guest's session: %q", got)
	}
	if _, data, err := guest.ReadMessage(); err != nil || string(data) != "ready" {
		t.Fatalf("host greeting: %q %v", data, err)
	}
	// Both directions, text and binary, in order.
	for i, kind := range []int{websocket.TextMessage, websocket.BinaryMessage, websocket.BinaryMessage} {
		payload := strings.Repeat(strconv.Itoa(i), 3000)
		if err := guest.WriteMessage(kind, []byte(payload)); err != nil {
			t.Fatal(err)
		}
		gotKind, data, err := guest.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if gotKind != kind || string(data) != "echo:"+payload {
			t.Fatalf("message %d came back as kind %d, %d bytes", i, gotKind, len(data))
		}
	}
}

func TestWebSocketRefusalReachesTheGuestAsItsStatus(t *testing.T) {
	base := startTunnelledHost(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "host audio is not enabled", http.StatusForbidden)
	}))
	_, resp, err := websocket.DefaultDialer.Dial(base+"/mic", nil)
	if err == nil {
		t.Fatal("the handshake must fail when the host refuses")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("guest saw %v, want the host's 403", resp)
	}
}

func TestWebSocketClosesWhenTheHostSideEnds(t *testing.T) {
	up := websocket.Upgrader{}
	base := startTunnelledHost(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("bye"))
		conn.Close()
	}))
	guest, _, err := websocket.DefaultDialer.Dial(base+"/serial", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	_ = guest.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, data, err := guest.ReadMessage(); err != nil || string(data) != "bye" {
		t.Fatalf("last message: %q %v", data, err)
	}
	if _, _, err := guest.ReadMessage(); err == nil {
		t.Fatal("the guest connection stayed open after the host closed")
	}
}
