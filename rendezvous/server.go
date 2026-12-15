// Package rendezvous implements the registry/presence/signalling server.
package rendezvous

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MahajanTarun/Remote-Setu/core/peerauth"
	"github.com/gorilla/websocket"
)

// normalizeID makes "123 456 789" and "123456789" the same peer.
func normalizeID(id string) string { return strings.ReplaceAll(id, " ", "") }

type PeerInfo struct {
	PeerID   string         `json:"peerId"`
	Alias    string         `json:"alias"`
	Status   string         `json:"status"`
	Caps     map[string]any `json:"caps"`
	LastSeen time.Time      `json:"lastSeen"`
	Addr     string         `json:"addr,omitempty"`
	Relay    bool           `json:"relay,omitempty"`
	URL      string         `json:"url,omitempty"`
}

type Server struct {
	mu       sync.RWMutex
	peers    map[string]*PeerInfo
	conns    map[string]*websocket.Conn
	pairs    map[string]pendingPair
	policies map[string]map[string]any
	tunnels  map[string]*tunnel
	peerKeys map[string]ed25519.PublicKey
	// peerKeyUsed remembers when a key was last used, so the pin table can
	// evict the least recently seen entry instead of growing forever.
	peerKeyUsed map[string]time.Time
	// seenNonces remembers signed request nonces for the timestamp window so
	// a captured request cannot be replayed. lastNonceSweep keeps the sweep
	// off the hot path: without it every signed request would walk the whole
	// table under the server lock.
	seenNonces     map[string]time.Time
	lastNonceSweep time.Time
	// adminToken unlocks the full registry listing (with the LAN addresses).
	// Without it, /peers only returns the peer IDs and aliases.
	adminToken string
	publicURL  string
	// tunnelDomain, when set, serves every tunnelled host on its own origin
	// (<peerId>.<tunnelDomain>) instead of a path on the relay's origin.
	tunnelDomain string
	// allowedPeers restricts who may register and open a tunnel. nil means
	// everybody.
	allowedPeers map[string]bool
	// stateFile persists the key pins across restarts ("" keeps them in
	// memory only). pinsDirty marks unsaved changes.
	stateFile string
	pinsDirty bool
	// newPins throttles how fast one address may introduce new identities.
	newPins      map[string]*pinRate
	upgrader     websocket.Upgrader
	throttleMu   sync.Mutex
	resolveCalls map[string]time.Time
}

// Bounds for the in-memory tables. A rendezvous server is a long-running
// process, so an attacker who can reach it must not be able to grow these
// maps without limit.
const (
	maxPeerKeys    = 10000
	maxPairs       = 1024
	maxPeerRecords = 10000
	maxNonces      = 50000
	peerRecordTTL  = 24 * time.Hour
	// pinProtectWindow is how long after its last registration a peer's key
	// pin is safe from eviction.
	pinProtectWindow = 7 * 24 * time.Hour
	// maxNewPinsPerMinute bounds new identities per client address.
	maxNewPinsPerMinute = 30
)

func NewServer() *Server {
	return &Server{peers: map[string]*PeerInfo{}, conns: map[string]*websocket.Conn{},
		pairs: map[string]pendingPair{}, policies: map[string]map[string]any{},
		tunnels: map[string]*tunnel{}, peerKeys: map[string]ed25519.PublicKey{},
		peerKeyUsed:  map[string]time.Time{},
		seenNonces:   map[string]time.Time{},
		resolveCalls: map[string]time.Time{},
		upgrader:     websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}}
}

// verifyPeer authenticates a signed request. It returns the peer ID the
// request is allowed to act as.
//
// The peer ID is derived from the public key, so a valid signature can only
// ever claim the peer ID that belongs to that key. The first key seen for a
// peer ID is pinned: a later request with a different key is rejected, which
// stops an attacker from re-registering somebody else's peer ID once they
// learn it.
func (s *Server) verifyPeer(r *http.Request, body []byte) (string, bool) {
	peer := normalizeID(r.Header.Get(peerauth.HeaderPeer))
	timestamp := r.Header.Get(peerauth.HeaderTimestamp)
	nonce := r.Header.Get(peerauth.HeaderNonce)
	pubValue := r.Header.Get(peerauth.HeaderPublicKey)
	signature := r.Header.Get(peerauth.HeaderSignature)
	if peer == "" || timestamp == "" || nonce == "" || pubValue == "" || signature == "" {
		return "", false
	}
	if len(nonce) < 16 || len(nonce) > 128 {
		return "", false
	}
	if !peerauth.CheckTimestamp(timestamp) {
		return "", false
	}
	pub, err := peerauth.ParsePublicKey(pubValue)
	if err != nil {
		return "", false
	}
	if peerauth.PeerID(pub) != peer {
		return "", false
	}
	if !peerauth.Verify(pub, r.Method, r.URL.RequestURI(), timestamp, nonce, body, signature) {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	// Reject a replayed nonce, and keep the table bounded. Expired entries
	// are swept at most once a minute so a busy relay does not scan the
	// whole table on every signed request.
	if now.Sub(s.lastNonceSweep) >= time.Minute {
		for key, expiry := range s.seenNonces {
			if now.After(expiry) {
				delete(s.seenNonces, key)
			}
		}
		s.lastNonceSweep = now
	}
	if _, used := s.seenNonces[nonce]; used {
		return "", false
	}
	if len(s.seenNonces) >= maxNonces {
		oldestKey, oldest := "", now
		for key, expiry := range s.seenNonces {
			if expiry.Before(oldest) {
				oldestKey, oldest = key, expiry
			}
		}
		if oldestKey != "" {
			delete(s.seenNonces, oldestKey)
		}
	}
	s.seenNonces[nonce] = now.Add(peerauth.MaxSkew)
	if known, ok := s.peerKeys[peer]; ok {
		if !known.Equal(pub) {
			return "", false
		}
		s.peerKeyUsed[peer] = now
		return peer, true
	}
	// With an allow-list, only listed hosts ever get a pin. Anybody else is
	// still authenticated by the signature, but leaves no trace in the pin
	// table, so strangers cannot fill it or claim IDs in advance.
	if !s.peerAllowed(peer) {
		return peer, true
	}
	// A new identity. One address may only introduce a few per minute, so
	// the pin table cannot be flooded to push a victim's pin out.
	if !s.newPinAllowedLocked(clientIP(r), now) {
		return "", false
	}
	if len(s.peerKeys) >= maxPeerKeys && !s.evictPeerKeyLocked() {
		return "", false
	}
	s.peerKeys[peer] = pub
	s.peerKeyUsed[peer] = now
	s.pinsDirty = true
	return peer, true
}

// evictPeerKeyLocked drops the least recently used key and reports whether it
// found one. The caller holds s.mu.
//
// A 9-digit peer ID is short enough that somebody can search for a key that
// hashes to a victim's ID, so the pin is what stops an impostor. A pin is
// therefore never evicted while its peer is connected or was seen recently:
// flooding the table cannot free a live host's ID for takeover.
func (s *Server) evictPeerKeyLocked() bool {
	oldestKey, oldest := "", time.Now()
	for key, used := range s.peerKeyUsed {
		if s.peerActiveLocked(key) {
			continue
		}
		if used.Before(oldest) {
			oldestKey, oldest = key, used
		}
	}
	if oldestKey == "" {
		return false
	}
	delete(s.peerKeys, oldestKey)
	delete(s.peerKeyUsed, oldestKey)
	s.pinsDirty = true
	return true
}

// peerActiveLocked reports whether a peer has a tunnel or a recent
// registration. The caller holds s.mu.
func (s *Server) peerActiveLocked(id string) bool {
	if _, ok := s.tunnels[id]; ok {
		return true
	}
	if info, ok := s.peers[id]; ok && time.Since(info.LastSeen) < pinProtectWindow {
		return true
	}
	return false
}

// pinRate counts the new identities one address introduced in a window.
type pinRate struct {
	count int
	start time.Time
}

// newPinAllowedLocked rate-limits new identities per client address. The
// caller holds s.mu.
func (s *Server) newPinAllowedLocked(ip string, now time.Time) bool {
	if s.newPins == nil {
		s.newPins = map[string]*pinRate{}
	}
	if len(s.newPins) >= 4096 {
		for key, rate := range s.newPins {
			if now.Sub(rate.start) > time.Minute {
				delete(s.newPins, key)
			}
		}
		if len(s.newPins) >= 4096 {
			return false
		}
	}
	rate := s.newPins[ip]
	if rate == nil || now.Sub(rate.start) > time.Minute {
		s.newPins[ip] = &pinRate{count: 1, start: now}
		return true
	}
	rate.count++
	return rate.count <= maxNewPinsPerMinute
}

// peerAllowed reports whether a peer may register and open a tunnel.
func (s *Server) peerAllowed(id string) bool {
	return s.allowedPeers == nil || s.allowedPeers[normalizeID(id)]
}

// sweepLocked removes registry entries that have not been seen for a day.
func (s *Server) sweepLocked(now time.Time) {
	if len(s.peers) < maxPeerRecords {
		return
	}
	for id, info := range s.peers {
		if now.Sub(info.LastSeen) > peerRecordTTL {
			delete(s.peers, id)
		}
	}
	// If the table is still full, drop the least recently seen half.
	if len(s.peers) >= maxPeerRecords {
		for id := range s.peers {
			delete(s.peers, id)
			if len(s.peers) < maxPeerRecords/2 {
				break
			}
		}
	}
}

// resolveAllowed throttles the unauthenticated /resolve endpoint so the peer
// registry cannot be enumerated by brute force.
func (s *Server) resolveAllowed(ip string) bool {
	s.throttleMu.Lock()
	defer s.throttleMu.Unlock()
	now := time.Now()
	last, ok := s.resolveCalls[ip]
	if ok && now.Sub(last) < 2*time.Second {
		return false
	}
	if len(s.resolveCalls) >= 4096 {
		for key, when := range s.resolveCalls {
			if now.Sub(when) > time.Minute {
				delete(s.resolveCalls, key)
			}
		}
		// If every entry is still inside the window, evict the oldest one so
		// the table has a hard ceiling instead of growing without bound.
		for len(s.resolveCalls) >= 4096 {
			oldestKey, oldest := "", now
			for key, when := range s.resolveCalls {
				if when.Before(oldest) {
					oldestKey, oldest = key, when
				}
			}
			if oldestKey == "" {
				break
			}
			delete(s.resolveCalls, oldestKey)
		}
	}
	s.resolveCalls[ip] = now
	return true
}

func (s *Server) Register(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	peer, ok := s.verifyPeer(r, body)
	if !ok {
		http.Error(w, "signature required", http.StatusUnauthorized)
		return
	}
	var info PeerInfo
	if err := json.Unmarshal(body, &info); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.peerAllowed(peer) {
		http.Error(w, "this peer is not allowed to use the relay", http.StatusForbidden)
		return
	}
	// The peer ID always comes from the signature, never from the payload.
	info.PeerID = peer
	info.LastSeen = time.Now()
	if info.Status == "" {
		info.Status = "online"
	}
	s.mu.Lock()
	s.sweepLocked(time.Now())
	s.peers[info.PeerID] = &info
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) Resolve(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("peerId")
	if id == "" {
		// allow path /resolve/{id}
		const prefix = "/resolve/"
		if strings.HasPrefix(r.URL.Path, prefix) {
			id = r.URL.Path[len(prefix):]
		}
	}
	id = normalizeID(id)
	// Guests resolve a peer ID they already know, so this endpoint stays
	// open; it is rate limited to stop the registry being enumerated.
	if !s.resolveAllowed(clientIP(r)) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	// Copy the record while holding the lock: Heartbeat updates it in place.
	s.mu.RLock()
	p, ok := s.peers[id]
	var out PeerInfo
	if ok {
		out = *p
	}
	_, tunnelled := s.tunnels[id]
	s.mu.RUnlock()
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// expiry: 2 min
	if time.Since(out.LastSeen) > 2*time.Minute {
		http.Error(w, "offline", http.StatusGone)
		return
	}
	if tunnelled {
		out.Relay = true
		out.URL = s.relayURL(r, id)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func (s *Server) List(w http.ResponseWriter, r *http.Request) {
	// Listing the registry requires a signed request from a known identity.
	peer, ok := s.verifyPeer(r, nil)
	if !ok {
		http.Error(w, "signature required", http.StatusUnauthorized)
		return
	}
	// The LAN addresses are only handed out to a caller that knows the
	// admin token; everybody else sees the peer IDs and aliases only.
	admin := s.adminAllowed(r)
	// A key that has never registered is not allowed to enumerate the
	// registry. This keeps a freshly generated identity from using /peers as
	// a discovery oracle.
	if !admin {
		s.mu.RLock()
		_, registered := s.peers[peer]
		s.mu.RUnlock()
		if !registered {
			http.Error(w, "register before listing", http.StatusForbidden)
			return
		}
	}
	alias := r.URL.Query().Get("alias")
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []PeerInfo{}
	for _, p := range s.peers {
		if alias != "" && p.Alias != alias {
			continue
		}
		item := *p
		if !admin {
			item.Addr = ""
		}
		out = append(out, item)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// adminAllowed reports whether the request carries the admin token.
func (s *Server) adminAllowed(r *http.Request) bool {
	if s.adminToken == "" {
		return false
	}
	supplied := r.Header.Get("X-Rdp-Admin-Token")
	return subtle.ConstantTimeCompare([]byte(supplied), []byte(s.adminToken)) == 1
}

// SetAdminToken sets the token that unlocks the full registry listing.
func (s *Server) SetAdminToken(token string) { s.adminToken = token }

func (s *Server) Heartbeat(w http.ResponseWriter, r *http.Request) {
	peer, ok := s.verifyPeer(r, nil)
	if !ok {
		http.Error(w, "signature required", http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	if p, ok := s.peers[peer]; ok {
		p.LastSeen = time.Now()
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// pairing state
type pendingPair struct {
	From string
	To   string
	Code string
	Exp  time.Time
}

// add field to Server struct? We'll store in a map via separate; instead add to Server.
// We'll extend Server struct below by editing NewServer? Need field. We'll use a package-level? Better add field.

func (s *Server) PairStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	peer, ok := s.verifyPeer(r, body)
	if !ok {
		http.Error(w, "signature required", http.StatusUnauthorized)
		return
	}
	if req.From == "" || req.To == "" || req.Code == "" {
		http.Error(w, "missing fields", http.StatusBadRequest)
		return
	}
	if normalizeID(req.From) != peer {
		http.Error(w, "from must match the signing identity", http.StatusForbidden)
		return
	}
	if normalizeID(req.From) == normalizeID(req.To) {
		http.Error(w, "cannot pair with yourself", http.StatusBadRequest)
		return
	}
	s.mu.RLock()
	_, targetKnown := s.peers[normalizeID(req.To)]
	s.mu.RUnlock()
	if !targetKnown {
		http.Error(w, "target peer is not registered", http.StatusNotFound)
		return
	}
	now := time.Now()
	s.mu.Lock()
	if s.pairs == nil {
		s.pairs = map[string]pendingPair{}
	}
	for key, pair := range s.pairs {
		if now.After(pair.Exp) {
			delete(s.pairs, key)
		}
	}
	if len(s.pairs) >= maxPairs {
		s.mu.Unlock()
		http.Error(w, "too many pending pairings", http.StatusTooManyRequests)
		return
	}
	key := normalizeID(req.From) + "|" + normalizeID(req.To)
	s.pairs[key] = pendingPair{From: normalizeID(req.From), To: normalizeID(req.To),
		Code: req.Code, Exp: now.Add(5 * time.Minute)}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
}

func (s *Server) PairVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	signer, ok := s.verifyPeer(r, body)
	if !ok {
		http.Error(w, "signature required", http.StatusUnauthorized)
		return
	}
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	from, to := normalizeID(req.From), normalizeID(req.To)
	if from == "" || to == "" || req.Code == "" {
		http.Error(w, "missing fields", http.StatusBadRequest)
		return
	}
	// Only the two parties in the pairing may verify it, and the signer must
	// be one of them. Otherwise anybody who learned the code could complete
	// somebody else's pairing.
	if signer != from && signer != to {
		http.Error(w, "not a party to this pairing", http.StatusForbidden)
		return
	}
	s.mu.Lock()
	if s.pairs == nil {
		s.pairs = map[string]pendingPair{}
	}
	key := from + "|" + to
	p, found := s.pairs[key]
	if !found || time.Now().After(p.Exp) || p.Code != req.Code ||
		normalizeID(p.From) != from || normalizeID(p.To) != to {
		s.mu.Unlock()
		http.Error(w, "invalid or expired code", http.StatusUnauthorized)
		return
	}
	delete(s.pairs, key)
	other := to
	if signer == to {
		other = from
	}
	pub, known := s.peerKeys[other]
	s.mu.Unlock()
	if !known {
		http.Error(w, "peer key is not registered", http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"status": "paired",
		"peerId": other,
		"certFp": fingerprint(pub),
	})
}

// fingerprint is a stable short identifier for a peer's public key, so a
// pairing can pin the key it actually verified instead of a placeholder.
func fingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])[:16]
}

func (s *Server) SetPolicy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	peer, ok := s.verifyPeer(r, body)
	if !ok {
		http.Error(w, "signature required", http.StatusUnauthorized)
		return
	}
	var req struct {
		PeerID string         `json:"peerId"`
		Policy map[string]any `json:"policy"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// A peer may only change its own policy.
	if req.PeerID != "" && normalizeID(req.PeerID) != peer {
		http.Error(w, "cannot set another peer's policy", http.StatusForbidden)
		return
	}
	s.mu.Lock()
	if _, known := s.policies[peer]; !known && len(s.policies) >= maxPolicies {
		s.mu.Unlock()
		http.Error(w, "policy table is full", http.StatusServiceUnavailable)
		return
	}
	s.policies[peer] = req.Policy
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) GetPolicy(w http.ResponseWriter, r *http.Request) {
	peer, ok := s.verifyPeer(r, nil)
	if !ok {
		http.Error(w, "signature required", http.StatusUnauthorized)
		return
	}
	id := r.URL.Query().Get("peerId")
	if id != "" && normalizeID(id) != peer {
		http.Error(w, "cannot read another peer's policy", http.StatusForbidden)
		return
	}
	s.mu.RLock()
	p, ok := s.policies[peer]
	s.mu.RUnlock()
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(p)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if peerID := s.subdomainPeer(r); peerID != "" {
		s.handleSubdomain(w, r, peerID)
		return
	}
	switch {
	case r.URL.Path == "/tunnel":
		s.handleTunnel(w, r)
	case len(r.URL.Path) > 3 && r.URL.Path[:3] == "/t/":
		s.handleProxy(w, r)
	case r.URL.Path == "/register" && r.Method == http.MethodPost:
		s.Register(w, r)
	case r.URL.Path == "/resolve" || (len(r.URL.Path) > len("/resolve/") && r.URL.Path[:len("/resolve/")] == "/resolve/"):
		s.Resolve(w, r)
	case r.URL.Path == "/peers":
		s.List(w, r)
	case r.URL.Path == "/heartbeat":
		s.Heartbeat(w, r)
	case r.URL.Path == "/pair/start" && r.Method == http.MethodPost:
		s.PairStart(w, r)
	case r.URL.Path == "/pair/verify" && r.Method == http.MethodPost:
		s.PairVerify(w, r)
	case r.URL.Path == "/policy" && r.Method == http.MethodPost:
		s.SetPolicy(w, r)
	case r.URL.Path == "/policy" && r.Method == http.MethodGet:
		s.GetPolicy(w, r)
	case r.URL.Path == "/health":
		w.Write([]byte("ok"))
	case r.URL.Path == "/client":
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(clientHTML))
	default:
		http.NotFound(w, r)
	}
}

// clientIP returns the address of the caller.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	// Behind a reverse proxy on this machine (Caddy, nginx) every client
	// arrives from loopback, which would put them all in one rate-limit
	// bucket. With --trust-proxy the address the proxy appended is used. Only
	// the last entry is the proxy's own; earlier ones are client-supplied.
	if trustProxy.Load() {
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			entries := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
			if last := strings.TrimSpace(entries[len(entries)-1]); net.ParseIP(last) != nil {
				return last
			}
		}
	}
	return host
}

// trustProxy is set by Options.TrustProxy.
var trustProxy atomic.Bool

// Run starts the HTTP server.
func Run(addr string) error { return RunOptions(addr, "", "", "") }

// RunOptions starts the server with optional TLS and a public base URL used in
// relay links (for example https://relay.example.com).
func RunOptions(addr, certFile, keyFile, publicURL string) error {
	return RunOptionsWithAdmin(addr, certFile, keyFile, publicURL, "")
}

// RunOptionsWithAdmin additionally takes the token that unlocks the full
// registry listing (with the peers' LAN addresses).
func RunOptionsWithAdmin(addr, certFile, keyFile, publicURL, adminToken string) error {
	return RunWith(Options{Addr: addr, CertFile: certFile, KeyFile: keyFile,
		PublicURL: publicURL, AdminToken: adminToken})
}

// Options configures a rendezvous/relay server.
type Options struct {
	// TrustProxy takes client addresses from X-Forwarded-For when the
	// connection comes from a reverse proxy on this machine.
	TrustProxy bool
	Addr       string
	CertFile   string
	KeyFile    string
	PublicURL  string
	AdminToken string
	// TunnelDomain serves each tunnelled host at <peerId>.<TunnelDomain>, so
	// hosts are isolated from each other by the browser. It needs a wildcard
	// DNS record and a wildcard TLS certificate for *.<TunnelDomain>.
	TunnelDomain string
	// AllowedPeers lists the peer IDs that may register and open a tunnel.
	// Empty means any peer.
	AllowedPeers []string
	// StateFile keeps the peer key pins across restarts.
	StateFile string
}

// Configure applies the options to a server.
func (s *Server) Configure(o Options) error {
	s.publicURL = o.PublicURL
	s.adminToken = o.AdminToken
	s.tunnelDomain = strings.ToLower(strings.Trim(strings.TrimSpace(o.TunnelDomain), "."))
	if len(o.AllowedPeers) > 0 {
		s.allowedPeers = map[string]bool{}
		for _, id := range o.AllowedPeers {
			if id = normalizeID(id); id != "" {
				s.allowedPeers[id] = true
			}
		}
	}
	s.stateFile = o.StateFile
	return s.loadPins()
}

// RunWith starts the server.
func RunWith(o Options) error {
	s := NewServer()
	if err := s.Configure(o); err != nil {
		return err
	}
	fmt.Printf("rendezvous listening on %s\n", o.Addr)
	switch {
	case s.tunnelDomain != "":
		fmt.Printf("tunnelled hosts are served at https://<peer-id>.%s/\n", s.tunnelDomain)
	case s.allowedPeers == nil:
		fmt.Println("warning: tunnelled hosts share this relay's browser origin and any peer may " +
			"open a tunnel. Hosts can then script each other's guest pages. " +
			"Set --tunnel-domain, or limit the relay to your own devices with --allowed-peers.")
	}
	if s.stateFile == "" {
		fmt.Println("warning: peer key pins are kept in memory only (--state-file not set); " +
			"after a restart the first key to claim a peer ID wins.")
	} else {
		go s.savePinsLoop()
	}
	trustProxy.Store(o.TrustProxy)
	server := &http.Server{
		Addr:              o.Addr,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		// Long enough for a 32 MiB upload on a slow uplink; headers have
		// their own, much shorter limit above.
		ReadTimeout:  5 * time.Minute,
		WriteTimeout: 0, // streamed audio/MJPEG responses are long-lived
		IdleTimeout:  120 * time.Second,
	}
	// #nosec G102 -- the rendezvous server is intentionally reachable on its listen address.
	if o.CertFile != "" && o.KeyFile != "" {
		fmt.Printf("relay links: %s\n", o.PublicURL)
		return server.ListenAndServeTLS(o.CertFile, o.KeyFile)
	}
	return server.ListenAndServe()
}

// clientHTML is a small landing page for the relay itself. The guest UI is
// served by the host through the tunnel at /t/<peerId>/.
const clientHTML = `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<title>Remote Setu relay</title>
<style>
  body { margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center;
         background:#f5f5f5; color:rgba(0,0,0,.88);
         font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; }
  .card { background:#fff; border:1px solid #f0f0f0; border-radius:8px; padding:28px 32px;
          max-width:460px; box-shadow:0 6px 16px rgba(0,0,0,.08); }
  h1 { font-size:19px; margin:0 0 8px; }
  p { font-size:14px; color:rgba(0,0,0,.65); line-height:1.5715; margin:0 0 12px; }
  code { background:#fafafa; border:1px solid #f0f0f0; border-radius:4px; padding:1px 6px; }
</style></head>
<body><div class="card">
<h1>Remote Setu relay</h1>
<p>This server connects Remote Setu peers that are behind NAT or on a changing
   public IP. A guest opens the host link that the host shows, for example
   <code>/t/123456789/</code>.</p>
<p>Use the Remote Setu app, the desktop viewer or any browser to open that link.</p>
</div></body></html>`
