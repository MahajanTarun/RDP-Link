package rendezvous

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// status sends one request to the relay handler and returns the status code.
// 502 means the request passed every check and only failed because no host is
// connected, which is what these tests use as "forwarded".
func status(s *Server, method, host, path string, headers map[string]string) (int, http.Header) {
	req := httptest.NewRequest(method, "http://"+host+path, nil)
	req.Host = host
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec.Code, rec.Header()
}

func TestPathModeRejectsRequestsFromAnotherTunnelledHost(t *testing.T) {
	s := NewServer()
	const victim = "/t/111111111/input"
	// The victim's own page.
	if code, _ := status(s, http.MethodPost, "relay.test", victim, map[string]string{
		"Origin": "http://relay.test", "Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors",
		"Referer": "http://relay.test/t/111111111/",
	}); code != http.StatusBadGateway {
		t.Fatalf("own page: status %d, want 502 (forwarded)", code)
	}
	// Another host's page on the same relay origin, with and without Referer.
	for name, referer := range map[string]string{
		"other host": "http://relay.test/t/222222222/", "suppressed": "",
		"prefix trick": "http://relay.test/t/1111111110/",
	} {
		headers := map[string]string{
			"Origin": "http://relay.test", "Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors"}
		if referer != "" {
			headers["Referer"] = referer
		}
		if code, _ := status(s, http.MethodPost, "relay.test", victim, headers); code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", name, code)
		}
	}
	// Native clients send no fetch metadata and keep working.
	if code, _ := status(s, http.MethodPost, "relay.test", victim, nil); code != http.StatusBadGateway {
		t.Fatalf("native client: status %d, want 502 (forwarded)", code)
	}
	// Tunnelled pages may not be framed.
	_, h := status(s, http.MethodGet, "relay.test", "/t/111111111/", nil)
	if h.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("X-Frame-Options %q", h.Get("X-Frame-Options"))
	}
}

func TestTunnelDomainGivesEachHostItsOwnOrigin(t *testing.T) {
	s := NewServer()
	if err := s.Configure(Options{PublicURL: "https://relay.test:8443", TunnelDomain: "Relay.Test."}); err != nil {
		t.Fatal(err)
	}
	// The path form redirects to the host's own origin.
	code, h := status(s, http.MethodGet, "relay.test:8443", "/t/111111111/frame.jpg?x=1", nil)
	if code != http.StatusTemporaryRedirect ||
		h.Get("Location") != "https://111111111.relay.test:8443/frame.jpg?x=1" {
		t.Fatalf("redirect: %d %q", code, h.Get("Location"))
	}
	// The subdomain reaches the tunnel.
	if code, _ = status(s, http.MethodGet, "111111111.relay.test:8443", "/frame.jpg", nil); code != http.StatusBadGateway {
		t.Fatalf("subdomain: status %d, want 502 (forwarded)", code)
	}
	// A sibling host's page is cross-origin and is refused.
	if code, _ = status(s, http.MethodPost, "111111111.relay.test:8443", "/input", map[string]string{
		"Origin": "https://222222222.relay.test:8443", "Sec-Fetch-Site": "same-site",
	}); code != http.StatusForbidden {
		t.Fatalf("sibling POST: status %d, want 403", code)
	}
	if code, _ = status(s, http.MethodGet, "111111111.relay.test:8443", "/frame.jpg", map[string]string{
		"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "no-cors",
	}); code != http.StatusForbidden {
		t.Fatalf("sibling GET: status %d, want 403", code)
	}
	// The relay's own API is still served on the base host.
	if code, _ = status(s, http.MethodGet, "relay.test:8443", "/health", nil); code != http.StatusOK {
		t.Fatalf("health: %d", code)
	}
	// A label that is not a peer ID is not a tunnel.
	if code, _ = status(s, http.MethodGet, "www.relay.test:8443", "/health", nil); code != http.StatusOK {
		t.Fatalf("non-peer subdomain: %d", code)
	}
}

func TestAllowedPeersLimitsRegistrationAndTunnels(t *testing.T) {
	friend, stranger := newTestPeer(t), newTestPeer(t)
	s := NewServer()
	if err := s.Configure(Options{AllowedPeers: []string{friend.id}}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s)
	defer ts.Close()
	body := []byte(`{"alias":"x"}`)
	for peer, want := range map[*testPeer]int{&friend: http.StatusOK, &stranger: http.StatusForbidden} {
		resp, err := http.DefaultClient.Do(peer.signed(t, http.MethodPost, ts.URL+"/register", body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("register: status %d, want %d", resp.StatusCode, want)
		}
	}
	resp, err := http.DefaultClient.Do(stranger.signed(t, http.MethodGet,
		ts.URL+"/tunnel?peerId="+stranger.id, nil))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("stranger tunnel: status %d, want 403", resp.StatusCode)
	}
}

func TestKeyPinsSurviveARestart(t *testing.T) {
	state := filepath.Join(t.TempDir(), "relay-state.json")
	owner := newTestPeer(t)

	first := NewServer()
	if err := first.Configure(Options{StateFile: state}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(first)
	resp, err := http.DefaultClient.Do(owner.signed(t, http.MethodPost, ts.URL+"/register", []byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	ts.Close()
	if err := first.savePins(); err != nil {
		t.Fatal(err)
	}

	second := NewServer()
	if err := second.Configure(Options{StateFile: state}); err != nil {
		t.Fatal(err)
	}
	second.mu.RLock()
	pinned, ok := second.peerKeys[owner.id]
	second.mu.RUnlock()
	if !ok || !pinned.Equal(owner.priv.Public()) {
		t.Fatal("the owner's key pin was lost across the restart")
	}
}

func TestActivePeerPinIsNeverEvicted(t *testing.T) {
	s := NewServer()
	now := time.Now()
	s.mu.Lock()
	s.peerKeys["111111111"], s.peerKeyUsed["111111111"] = nil, now.Add(-48*time.Hour)
	s.peers["111111111"] = &PeerInfo{PeerID: "111111111", LastSeen: now.Add(-time.Hour)}
	s.peerKeys["222222222"], s.peerKeyUsed["222222222"] = nil, now
	evicted := s.evictPeerKeyLocked()
	_, victimKept := s.peerKeys["111111111"]
	again := s.evictPeerKeyLocked()
	s.mu.Unlock()
	if !evicted || !victimKept {
		t.Fatal("the idle pin must go first and the active peer's pin must stay")
	}
	if again {
		t.Fatal("an active peer's pin was evicted when nothing else was left")
	}
}

func TestNewIdentitiesAreRateLimitedPerAddress(t *testing.T) {
	s := NewServer()
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 0; i < maxNewPinsPerMinute; i++ {
		if !s.newPinAllowedLocked("198.51.100.7", now) {
			t.Fatalf("identity %d refused too early", i)
		}
	}
	if s.newPinAllowedLocked("198.51.100.7", now) {
		t.Fatal("flood of new identities from one address was not limited")
	}
	if !s.newPinAllowedLocked("198.51.100.8", now) {
		t.Fatal("another address must not be affected")
	}
	if !s.newPinAllowedLocked("198.51.100.7", now.Add(2*time.Minute)) {
		t.Fatal("the limit must reset after the window")
	}
}
