package host

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func challenge(t *testing.T, base string) string {
	t.Helper()
	resp, err := http.Get(base + "/session/challenge")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Nonce string `json:"nonce"`
	}
	json.NewDecoder(resp.Body).Decode(&body)
	if body.Nonce == "" {
		t.Fatalf("no nonce (status %d)", resp.StatusCode)
	}
	return body.Nonce
}

func postSession(t *testing.T, base, payload string) (int, string) {
	t.Helper()
	resp, err := http.Post(base+"/session", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Token string `json:"token"`
	}
	json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body.Token
}

func TestChallengeLoginNeverSendsThePassword(t *testing.T) {
	startAgent(t, 18121)
	base := "http://127.0.0.1:18121"

	nonce := challenge(t, base)
	status, token := postSession(t, base,
		`{"nonce":"`+nonce+`","proof":"`+loginProof("secret", nonce)+`"}`)
	if status != http.StatusOK || token == "" {
		t.Fatalf("challenge login: status %d token %q", status, token)
	}

	// The session works from a header, for clients without a cookie jar.
	req, _ := http.NewRequest(http.MethodGet, base+"/info", nil)
	req.Header.Set(sessionHeader, token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("session header: status %d", resp.StatusCode)
	}

	// A nonce is single-use: replaying a captured login must fail.
	status, _ = postSession(t, base,
		`{"nonce":"`+nonce+`","proof":"`+loginProof("secret", nonce)+`"}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("replayed proof: status %d, want 401", status)
	}

	// A wrong proof and an unknown nonce are rejected.
	nonce = challenge(t, base)
	if status, _ = postSession(t, base,
		`{"nonce":"`+nonce+`","proof":"`+loginProof("wrong", nonce)+`"}`); status != http.StatusUnauthorized {
		t.Fatalf("wrong proof: status %d", status)
	}
	if status, _ = postSession(t, base,
		`{"nonce":"feedface","proof":"`+loginProof("secret", "feedface")+`"}`); status != http.StatusUnauthorized {
		t.Fatalf("invented nonce: status %d", status)
	}
}

func TestChallengeTableIsBounded(t *testing.T) {
	a := New("123", "host", "secret", 0)
	for i := 0; i < maxChallenges*3; i++ {
		a.newChallenge("test")
	}
	if n := len(a.challenges); n > maxChallenges {
		t.Fatalf("challenge table grew to %d", n)
	}
}

func TestHostCameraAndAudioAreOptIn(t *testing.T) {
	a := startAgent(t, 18122)
	for _, path := range []string{"/audio", "/camera.mjpg"} {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:18122"+path, nil)
		req.Header.Set("X-Office-Password", "secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s without opt-in: status %d, want 403", path, resp.StatusCode)
		}
	}
	caps := a.capabilities()
	if caps.Audio || caps.Camera {
		t.Fatalf("capabilities advertise audio=%v camera=%v without opt-in", caps.Audio, caps.Camera)
	}
	a.AllowCamera, a.AudioInput = true, "lavfi:anullsrc"
	if !a.cameraAllowed() || !a.audioAllowed() {
		t.Fatal("explicit flag or device must enable the bridge")
	}
}

func TestHostServesHTTPSWithSelfSignedCert(t *testing.T) {
	dir := t.TempDir()
	cert, key, err := SelfSignedCert(dir, []string{"192.0.2.10", "host.example"})
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := SelfSignedCert(dir, nil)
	if err != nil || again != cert {
		t.Fatalf("certificate was not reused: %v", err)
	}
	fp1, err := CertFingerprint(cert)
	if err != nil || len(fp1) != 95 {
		t.Fatalf("fingerprint %q: %v", fp1, err)
	}
	a := New("123", "host", "secret", 18123)
	a.TLSCert, a.TLSKey = cert, key
	go func() { _ = a.Serve() }()
	defer a.Stop()
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // test only
	var resp *http.Response
	for i := 0; i < 20; i++ {
		req, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1:18123/info", nil)
		req.Header.Set("X-Office-Password", "secret")
		if resp, err = client.Do(req); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.TLS == nil {
		t.Fatalf("https status %d tls=%v", resp.StatusCode, resp.TLS != nil)
	}
	// Programs on this machine may use plain HTTP on the same port. Other
	// machines may not; see TestPlainRequestFromAnotherMachineIsTurnedAway.
	plain, err := http.Get("http://127.0.0.1:18123/info")
	if err != nil {
		t.Fatal(err)
	}
	plain.Body.Close()
	if plain.StatusCode != http.StatusUnauthorized {
		t.Fatalf("plain HTTP without a password: %d", plain.StatusCode)
	}
}
