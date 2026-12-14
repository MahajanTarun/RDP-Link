package host

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// Challenge-response login.
//
// A guest proves it knows the access password without sending it: the host
// hands out a single-use nonce, and the guest answers with
// HMAC-SHA256(key = password, message = nonce). Somebody listening on the
// network sees a nonce and a proof that are useless for the next login, so the
// long-lived password never crosses a plain-HTTP LAN or a relay.
//
// This protects the password from a passive listener. It does not replace TLS:
// an active man-in-the-middle can still ride the session that follows.

const (
	// sessionHeader carries a session token for clients that have no cookie
	// jar (the desktop viewer and the CLI).
	sessionHeader = "X-Rdp-Session"
	challengeTTL  = time.Minute
	maxChallenges = 4096
	// maxChallengesPerClient bounds how many unanswered challenges one client
	// may hold, so a flood from one address only ever evicts its own nonces.
	maxChallengesPerClient = 8
)

// loginProof is the value a guest must send for a nonce.
func loginProof(password, nonce string) string {
	mac := hmac.New(sha256.New, []byte(password))
	mac.Write([]byte(nonce))
	return hex.EncodeToString(mac.Sum(nil))
}

// newChallenge issues a single-use nonce.
type pendingChallenge struct {
	expiry time.Time
	client string
}

func (a *Agent) newChallenge(client string) string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	nonce := hex.EncodeToString(buf)
	now := time.Now()
	a.chalMu.Lock()
	defer a.chalMu.Unlock()
	if a.challenges == nil {
		a.challenges = map[string]pendingChallenge{}
	}
	mine := 0
	mineOldestKey, mineOldest := "", now.Add(challengeTTL)
	for key, item := range a.challenges {
		if now.After(item.expiry) {
			delete(a.challenges, key)
			continue
		}
		if item.client == client {
			mine++
			if item.expiry.Before(mineOldest) {
				mineOldestKey, mineOldest = key, item.expiry
			}
		}
	}
	// A client that keeps asking only replaces its own oldest challenge, so
	// it cannot push another guest's pending login out of the table.
	if mine >= maxChallengesPerClient {
		delete(a.challenges, mineOldestKey)
	}
	// Bounded: an unauthenticated caller must not be able to grow the table.
	if len(a.challenges) >= maxChallenges {
		oldestKey, oldest := "", now.Add(challengeTTL)
		for key, item := range a.challenges {
			if item.expiry.Before(oldest) {
				oldestKey, oldest = key, item.expiry
			}
		}
		delete(a.challenges, oldestKey)
	}
	a.challenges[nonce] = pendingChallenge{expiry: now.Add(challengeTTL), client: client}
	return nonce
}

// takeChallenge consumes a nonce. It is valid exactly once.
func (a *Agent) takeChallenge(nonce string) bool {
	a.chalMu.Lock()
	defer a.chalMu.Unlock()
	item, ok := a.challenges[nonce]
	if !ok {
		return false
	}
	expiry := item.expiry
	delete(a.challenges, nonce)
	return time.Now().Before(expiry)
}

// proofKey checks a challenge answer in constant time. It returns the form of
// the password the guest used, or "" when the answer is wrong.
func (a *Agent) proofKey(nonce, proof string) string {
	if nonce == "" || proof == "" || !a.takeChallenge(nonce) {
		return ""
	}
	typed := canonicalPassword(a.Password)
	want := subtle.ConstantTimeCompare([]byte(proof), []byte(loginProof(a.Password, nonce)))
	alt := subtle.ConstantTimeCompare([]byte(proof), []byte(loginProof(typed, nonce)))
	switch {
	case want == 1:
		return a.Password
	case alt == 1:
		return typed
	}
	return ""
}

// hostProof lets a guest check who answered. Only the host knows the password,
// and the proof names the certificate it really uses, so a machine in between
// with another certificate is found out although both are self-signed.
func (a *Agent) hostProof(key, nonce string) string {
	link := a.tlsPin
	if link == "" {
		link = "plain"
	}
	return loginProof(key, "rdplink-host|"+nonce+"|"+link)
}

// handleChallenge serves GET /session/challenge.
func (a *Agent) handleChallenge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	if a.Password == "" {
		http.Error(w, "host password not configured", http.StatusForbidden)
		return
	}
	client := clientIP(r, a.relaySecret)
	if a.throttled(client) {
		a.tooManyAttempts(w)
		return
	}
	nonce := a.newChallenge(client)
	if nonce == "" {
		http.Error(w, "challenge failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"nonce":     nonce,
		"algorithm": "HMAC-SHA256",
		"expiresIn": int(challengeTTL / time.Second),
	})
}

// handleLogout serves POST /session/logout: it ends the caller's session and
// expires the cookie, so "Disconnect" in the viewer really signs the guest out.
func (a *Agent) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	for _, token := range []string{cookieSessionToken(r), r.Header.Get(sessionHeader)} {
		if token != "" {
			a.sessMu.Lock()
			delete(a.sessions, token)
			a.sessMu.Unlock()
		}
	}
	// #nosec G124 -- this cookie only clears the session; Secure follows the transport.
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName(r),
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	w.WriteHeader(http.StatusNoContent)
}
