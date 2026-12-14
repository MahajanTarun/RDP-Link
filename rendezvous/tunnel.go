package rendezvous

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// The tunnel is a reverse HTTP proxy: the host dials out to the rendezvous and
// keeps a WebSocket open, so it works behind NAT without port forwarding or a
// stable public IP. Guests talk to /t/<peerId>/... and the rendezvous forwards
// each request over the host's own connection.

const maxRelayBody = 32 << 20 // 32 MiB per request/response over the relay

const (
	// maxTunnelMessage bounds one WebSocket message from a host. A reply
	// carries at most maxRelayBody, base64-encoded inside JSON.
	maxTunnelMessage = 64 << 20
	// tunnelIdleTimeout drops a tunnel whose host stopped pinging, so a host
	// that lost its network without a FIN can reconnect straight away.
	tunnelIdleTimeout = 90 * time.Second
	// reliableStallTimeout is how long a byte-exact stream (a download or a
	// forwarded port) may hold the tunnel reader while its guest catches up.
	reliableStallTimeout = 15 * time.Second
	// maxPolicies bounds the policy table.
	maxPolicies = 10000
)

type tunnelRequest struct {
	ID      string            `json:"id"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   string            `json:"query"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	// Stream asks the host to forward the response incrementally (audio,
	// MJPEG camera, long downloads).
	Stream bool `json:"stream,omitempty"`
	// Cancel tells the host to abandon the request with this ID. It is sent
	// when the guest disconnects, so the host can stop capturing and close
	// the local stream instead of streaming into the void.
	Cancel bool `json:"cancel,omitempty"`
	// WS asks the host to open a WebSocket to its own agent at Path (guest
	// microphone, serial console, guest camera). The host answers "wsopen",
	// after which both sides exchange "wsdata" frames until "end"/Cancel.
	WS bool `json:"ws,omitempty"`
	// Type "wsdata" carries one guest-to-host WebSocket message in Data.
	Type   string `json:"type,omitempty"`
	Data   string `json:"data,omitempty"`
	Binary bool   `json:"binary,omitempty"`
}

type tunnelReply struct {
	Type    string            `json:"type,omitempty"` // "", "stream", "chunk", "end", "wsopen", "wsdata"
	Binary  bool              `json:"binary,omitempty"`
	ID      string            `json:"id"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	Data    string            `json:"data,omitempty"`
	Error   string            `json:"error,omitempty"`
}

type tunnel struct {
	peerID  string
	ws      *websocket.Conn
	writeMu sync.Mutex
	mu      sync.Mutex
	pending map[string]chan tunnelReply
	// reliable holds the streams that must not lose a chunk (downloads,
	// forwarded ports). The channel is closed when the guest handler ends.
	reliable map[string]chan struct{}
	closed   chan struct{}
	once     sync.Once
}

func (t *tunnel) close() {
	t.once.Do(func() { close(t.closed); _ = t.ws.Close() })
}

func (t *tunnel) readLoop(s *Server) {
	defer func() {
		s.mu.Lock()
		if s.tunnels[t.peerID] == t {
			delete(s.tunnels, t.peerID)
		}
		s.mu.Unlock()
		t.close()
	}()
	for {
		_, data, err := t.ws.ReadMessage()
		if err != nil {
			return
		}
		var reply tunnelReply
		if json.Unmarshal(data, &reply) != nil || reply.ID == "" {
			continue
		}
		_ = t.ws.SetReadDeadline(time.Now().Add(tunnelIdleTimeout))
		t.mu.Lock()
		ch := t.pending[reply.ID]
		gone := t.reliable[reply.ID]
		// Streamed replies keep the channel until the host sends "end".
		if reply.Type == "" || reply.Type == "end" {
			delete(t.pending, reply.ID)
		}
		t.mu.Unlock()
		if ch == nil {
			continue
		}
		if gone != nil {
			// A download must arrive complete: wait for the guest instead of
			// dropping a chunk, which would silently corrupt the file. The
			// wait is bounded and ends as soon as the guest goes away.
			stall := time.NewTimer(reliableStallTimeout)
			select {
			case ch <- reply:
			case <-gone:
			case <-t.closed:
			case <-stall.C:
				// Too slow to keep up: fail the transfer visibly.
				t.mu.Lock()
				delete(t.pending, reply.ID)
				t.mu.Unlock()
				close(ch)
			}
			stall.Stop()
			continue
		}
		// Never block the reader: a guest that vanished mid-stream would
		// otherwise stall the whole tunnel (and every other guest) once the
		// buffer filled up.
		select {
		case ch <- reply:
		default:
			// The consumer is gone or too slow. Live streams may drop a
			// frame; a missing "end" is recovered by the cancel frame.
		}
	}
}

func (t *tunnel) send(req tunnelRequest) error {
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	// A host whose connection stalled must not hang the guests that are
	// waiting on this lock; the failed write tears the tunnel down.
	_ = t.ws.SetWriteDeadline(time.Now().Add(tunnelWriteTimeout))
	if err := t.ws.WriteMessage(websocket.TextMessage, data); err != nil {
		go t.close()
		return err
	}
	return nil
}

// tunnelWriteTimeout bounds one write to a host.
const tunnelWriteTimeout = 15 * time.Second

var tunnelSeq uint64

// handleTunnel upgrades a host connection and registers it under its peer ID.
// The upgrade request must carry a valid Ed25519 signature for the peer ID,
// so nobody else can take over a host's tunnel.
func (s *Server) handleTunnel(w http.ResponseWriter, r *http.Request) {
	peerID := normalizeID(r.URL.Query().Get("peerId"))
	if peerID == "" {
		http.Error(w, "peerId required", http.StatusBadRequest)
		return
	}
	signed, ok := s.verifyPeer(r, nil)
	if !ok {
		http.Error(w, "signature required", http.StatusUnauthorized)
		return
	}
	if signed != peerID {
		http.Error(w, "peer id does not match the signature", http.StatusForbidden)
		return
	}
	if !s.peerAllowed(peerID) {
		http.Error(w, "this peer is not allowed to use the relay", http.StatusForbidden)
		return
	}

	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(maxTunnelMessage)
	_ = ws.SetReadDeadline(time.Now().Add(tunnelIdleTimeout))
	t := &tunnel{peerID: peerID, ws: ws, pending: map[string]chan tunnelReply{},
		reliable: map[string]chan struct{}{}, closed: make(chan struct{})}
	ws.SetPingHandler(func(data string) error {
		_ = ws.SetReadDeadline(time.Now().Add(tunnelIdleTimeout))
		t.writeMu.Lock()
		defer t.writeMu.Unlock()
		_ = ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(10*time.Second))
		return nil
	})
	// The signature proves the caller owns this peer ID, so a new tunnel
	// replaces a stale one. Refusing it would lock a host out until TCP
	// keepalive reaped a connection that died without a FIN.
	s.mu.Lock()
	old := s.tunnels[peerID]
	s.tunnels[peerID] = t
	s.mu.Unlock()
	if old != nil {
		old.close()
	}
	go t.readLoop(s)
}

func copyHeaders(src http.Header, allow map[string]bool) map[string]string {
	out := map[string]string{}
	for k, v := range src {
		if allow[strings.ToLower(k)] && len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out
}

var requestHeaders = map[string]bool{
	"content-type":        true,
	"x-office-password":   true,
	"x-rdp-session":       true,
	"if-none-match":       true,
	"accept":              true,
	"content-disposition": true,
	"x-forwarded-for":     true,
	// The session cookie lets a browser guest authenticate through the
	// relay without putting the password in a URL.
	"cookie": true,
}

var responseHeaders = map[string]bool{
	"content-type":        true,
	"etag":                true,
	"cache-control":       true,
	"content-disposition": true,
	"x-forwarded-for":     true,
	// The host's session cookie must reach the guest through the relay.
	"set-cookie": true,
}

// handleProxy forwards /t/<peerId>/<path> to the host over its tunnel.
//
// Path mode puts every tunnelled host on the relay's own origin. Browsers
// isolate by origin, not by path, so hosts that share a relay this way can
// script each other's pages. That is fine when every host belongs to the
// relay's operator (see --allowed-peers); for anything else run the relay
// with --tunnel-domain, which gives each host its own origin.
func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/t/")
	peerID, tail, hasTail := strings.Cut(rest, "/")
	peerID = normalizeID(peerID)
	if peerID == "" || strings.Trim(peerID, "0123456789") != "" {
		http.Error(w, "invalid peer id", http.StatusBadRequest)
		return
	}
	// With a tunnel domain the path form is only an entry point: send the
	// guest to the host's own origin.
	if s.tunnelDomain != "" {
		target := s.relayURL(r, peerID) + tail
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		// #nosec G710 -- built from a digits-only peer ID and the configured domain.
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		return
	}
	// The host sees the relay's loopback request, not the browser's Origin.
	// Enforce the browser boundary here before forwarding the request.
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			http.Error(w, "cross-origin request rejected", http.StatusForbidden)
			return
		}
	}
	// Redirect only the tunnel root (/t/<id>) so relative URLs resolve under
	// the prefix; sub-paths such as frame.jpg must not gain a slash. Build the
	// target from the validated peer ID rather than the raw request path.
	if !hasTail {
		target := "/t/" + peerID + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		// #nosec G710 -- target is rebuilt from a digits-only peer ID.
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}
	prefix := "/t/" + peerID
	// A page of one tunnelled host must not call another one. Browsers say
	// where a same-origin subresource request comes from; reject it unless
	// it comes from this host's own pages. (Best effort: see the note above.)
	if r.Header.Get("Sec-Fetch-Site") == "same-origin" {
		mode := r.Header.Get("Sec-Fetch-Mode")
		if mode != "navigate" && mode != "websocket" && !refererUnder(r, prefix+"/") {
			http.Error(w, "request from another tunnelled host rejected", http.StatusForbidden)
			return
		}
	}
	if tail == "" {
		tail = "/"
	} else {
		tail = "/" + tail
	}
	s.proxyTo(w, r, peerID, tail, prefix)
}

// refererUnder reports whether the request was made by a page below prefix.
func refererUnder(r *http.Request, prefix string) bool {
	u, err := url.Parse(r.Header.Get("Referer"))
	if err != nil || u.Path == "" {
		return false
	}
	return strings.HasPrefix(u.Path, prefix)
}

// subdomainPeer returns the peer ID when the request is addressed to a
// host's own origin, <peerId>.<tunnel-domain>.
func (s *Server) subdomainPeer(r *http.Request) string {
	if s.tunnelDomain == "" {
		return ""
	}
	host := strings.ToLower(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	label, ok := strings.CutSuffix(host, "."+s.tunnelDomain)
	if !ok || len(label) != 9 || strings.Trim(label, "0123456789") != "" {
		return ""
	}
	return label
}

// handleSubdomain serves a tunnelled host on its own origin.
func (s *Server) handleSubdomain(w http.ResponseWriter, r *http.Request, peerID string) {
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			http.Error(w, "cross-origin request rejected", http.StatusForbidden)
			return
		}
	}
	// Sibling subdomains are "same-site" to a browser, so SameSite cookies
	// would still be attached to a request from another host's page. Only
	// same-origin requests and direct navigations are accepted.
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		if r.Header.Get("Sec-Fetch-Mode") != "navigate" || r.Method != http.MethodGet {
			http.Error(w, "cross-origin request rejected", http.StatusForbidden)
			return
		}
	}
	tail := r.URL.Path
	if tail == "" {
		tail = "/"
	}
	s.proxyTo(w, r, peerID, tail, "")
}

// proxyTo forwards one guest request to a host. cookiePrefix is the path the
// host's cookies are confined to ("" when the host has its own origin).
func (s *Server) proxyTo(w http.ResponseWriter, r *http.Request, peerID, tail, cookiePrefix string) {
	// A tunnelled page must never be framed by another page.
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	s.mu.RLock()
	t := s.tunnels[peerID]
	s.mu.RUnlock()
	if t == nil {
		http.Error(w, "host is not connected to the relay", http.StatusBadGateway)
		return
	}

	if websocket.IsWebSocketUpgrade(r) {
		s.proxyWebSocket(w, r, t, tail)
		return
	}

	streaming := tail == "/audio" || tail == "/camera.mjpg" ||
		((tail == "/download" || strings.HasPrefix(tail, "/port/")) &&
			(r.Method == http.MethodGet || r.Method == http.MethodHead))

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRelayBody+1))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	if len(body) > maxRelayBody {
		http.Error(w, "request exceeds 32 MiB relay limit", http.StatusRequestEntityTooLarge)
		return
	}

	id := fmt.Sprintf("%d-%d", time.Now().UnixNano(), atomic.AddUint64(&tunnelSeq, 1))
	ch := make(chan tunnelReply, 32)
	// Audio and camera are live: a late frame is worthless and may be
	// dropped. Everything else that streams is a byte-exact transfer.
	reliable := streaming && tail != "/audio" && tail != "/camera.mjpg"
	gone := make(chan struct{})
	t.mu.Lock()
	t.pending[id] = ch
	if reliable {
		if t.reliable == nil {
			t.reliable = map[string]chan struct{}{}
		}
		t.reliable[id] = gone
	}
	t.mu.Unlock()
	// The pending entry is always removed, whatever happens below: a leaked
	// entry would keep the reply channel (and its buffer) alive forever.
	defer func() {
		close(gone)
		t.mu.Lock()
		delete(t.pending, id)
		delete(t.reliable, id)
		t.mu.Unlock()
	}()

	headers := copyHeaders(r.Header, requestHeaders)
	headers["X-Forwarded-For"] = clientIP(r)
	req := tunnelRequest{
		ID:      id,
		Method:  r.Method,
		Path:    tail,
		Query:   r.URL.RawQuery,
		Headers: headers,
		Body:    base64.StdEncoding.EncodeToString(body),
		Stream:  streaming,
	}
	if err := t.send(req); err != nil {
		http.Error(w, "relay send failed", http.StatusBadGateway)
		return
	}

	if streaming {
		s.proxyStream(w, r, t, id, cookiePrefix, ch)
		return
	}

	select {
	case reply := <-ch:
		if reply.Error != "" {
			http.Error(w, reply.Error, http.StatusBadGateway)
			return
		}
		for k, v := range reply.Headers {
			if !responseHeaders[strings.ToLower(k)] {
				continue
			}
			if strings.EqualFold(k, "Set-Cookie") {
				if cookiePrefix != "" {
					v = scopeSetCookie(v, cookiePrefix)
				}
				v = secureSetCookie(r, v)
			}
			w.Header().Set(k, v)
		}
		data, _ := base64.StdEncoding.DecodeString(reply.Body)
		w.WriteHeader(safeStatus(reply.Status))
		_, _ = w.Write(data)
	case <-time.After(30 * time.Second):
		http.Error(w, "relay timeout", http.StatusGatewayTimeout)
	case <-t.closed:
		http.Error(w, "host disconnected", http.StatusBadGateway)
	}
}

// proxyStream relays an incremental response (audio/MJPEG) to the guest.
//
// When the guest goes away the stream is cancelled: the host is told to stop
// capturing and the local request is aborted, so neither side keeps a camera
// or an audio device busy for a viewer that is no longer there.
func (s *Server) proxyStream(w http.ResponseWriter, r *http.Request, t *tunnel,
	id, cookiePrefix string, ch chan tunnelReply) {
	flusher, _ := w.(http.Flusher)
	started := false
	cancelled := false
	defer func() {
		if !cancelled {
			t.cancel(id)
		}
	}()
	for {
		select {
		case frame, ok := <-ch:
			if !ok {
				// The tunnel reader gave up on this stream (the guest could
				// not keep up). Abort the response so the guest sees a
				// broken transfer rather than a short file that looks whole.
				cancelled = true
				t.cancel(id)
				if !started {
					http.Error(w, "relay stream stalled", http.StatusGatewayTimeout)
					return
				}
				panic(http.ErrAbortHandler)
			}
			switch frame.Type {
			case "stream":
				for k, v := range frame.Headers {
					if !responseHeaders[strings.ToLower(k)] {
						continue
					}
					if strings.EqualFold(k, "Set-Cookie") {
						if cookiePrefix != "" {
							v = scopeSetCookie(v, cookiePrefix)
						}
						v = secureSetCookie(r, v)
					}
					w.Header().Set(k, v)
				}
				w.WriteHeader(safeStatus(frame.Status))
				started = true
				if flusher != nil {
					flusher.Flush()
				}
			case "chunk":
				data, _ := base64.StdEncoding.DecodeString(frame.Data)
				if _, err := w.Write(data); err != nil {
					cancelled = true
					t.cancel(id)
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			case "end":
				cancelled = true
				if frame.Error != "" && !started {
					// The host could not even start: say so instead of
					// answering 200 with an empty body.
					http.Error(w, frame.Error, http.StatusBadGateway)
				}
				return
			default:
				if frame.Error != "" && !started {
					http.Error(w, frame.Error, http.StatusBadGateway)
					cancelled = true
					t.cancel(id)
					return
				}
			}
		case <-r.Context().Done():
			cancelled = true
			t.cancel(id)
			return
		case <-t.closed:
			// The host went away mid-transfer. Break the response so the
			// guest sees a failed download, not a short file that looks whole.
			cancelled = true
			if !started {
				http.Error(w, "host disconnected", http.StatusBadGateway)
				return
			}
			panic(http.ErrAbortHandler)
		case <-time.After(2 * time.Minute):
			cancelled = true
			t.cancel(id)
			if !started {
				http.Error(w, "stream timeout", http.StatusGatewayTimeout)
			}
			return
		}
	}
}

// scopeSetCookie limits a cookie to the tunnelled host.
//
// The host sends its session cookie with Path=/. On the relay that would
// cover every other tunnelled host as well: a guest that connects to two
// devices on the same relay would send the first cookie to the second one
// and overwrite it when logging in.
//
// The value is rewritten textually instead of being parsed and rebuilt, so
// the host's own attributes (HttpOnly, SameSite, Secure, Expires) survive
// untouched. Set-Cookie attributes are separated by semicolons and an
// Expires date never contains one, so splitting on ";" is safe.
func scopeSetCookie(raw, prefix string) string {
	parts := strings.Split(raw, ";")
	kept := parts[:1] // name=value
	path := ""
	for _, part := range parts[1:] {
		trimmed := strings.TrimSpace(part)
		lower := strings.ToLower(trimmed)
		switch {
		case strings.HasPrefix(lower, "path="):
			// Browsers honour the last Path attribute, so every one of them
			// is taken out and exactly one is written back.
			path = strings.TrimSpace(trimmed[len("path="):])
		case lower == "path":
			path = ""
		case strings.HasPrefix(lower, "domain=") || lower == "domain":
			// A Domain attribute would widen the cookie to sibling hosts.
		default:
			kept = append(kept, part)
		}
	}
	if path != prefix && !strings.HasPrefix(path, prefix+"/") {
		path = prefix + "/"
	}
	return strings.Join(kept, ";") + "; Path=" + path
}

// secureSetCookie adds Secure when the guest reached the relay over HTTPS. The
// host only sees its own loopback hop, so it cannot know and leaves it out.
func secureSetCookie(r *http.Request, raw string) string {
	if r.TLS == nil && !strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return raw
	}
	for _, part := range strings.Split(raw, ";")[1:] {
		if strings.EqualFold(strings.TrimSpace(part), "secure") {
			return raw
		}
	}
	return raw + "; Secure"
}

// cancel asks the host to abandon a request.
func (t *tunnel) cancel(id string) {
	_ = t.send(tunnelRequest{ID: id, Cancel: true})
}

// relayURL builds the public URL a guest should open for a tunnelled host.
func (s *Server) relayURL(r *http.Request, peerID string) string {
	base := s.publicURL
	if base == "" {
		scheme := "http"
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	if s.tunnelDomain != "" {
		// Each host gets its own origin: <peerId>.<tunnel-domain>.
		if u, err := url.Parse(base); err == nil {
			host := peerID + "." + s.tunnelDomain
			if port := u.Port(); port != "" {
				host = net.JoinHostPort(host, port)
			}
			return u.Scheme + "://" + host + "/"
		}
	}
	return strings.TrimRight(base, "/") + "/t/" + url.PathEscape(peerID) + "/"
}

// safeStatus keeps a host-supplied status code inside the range net/http
// accepts; WriteHeader panics on anything else.
func safeStatus(code int) int {
	if code < 100 || code > 599 {
		return http.StatusBadGateway
	}
	return code
}

const (
	// maxWSMessage bounds one relayed WebSocket message in either direction.
	maxWSMessage = 1 << 20
	wsWriteWait  = 10 * time.Second
)

// proxyWebSocket carries a guest WebSocket (microphone, serial console,
// guest camera) to the host over its tunnel.
//
// The host opens the matching WebSocket to its own agent and reports
// "wsopen"; only then is the guest connection upgraded, so a refusal by the
// host (wrong session, feature switched off) reaches the guest as the plain
// HTTP status it is. Messages then flow as "wsdata" frames in both
// directions. A host that predates this simply answers with its ordinary
// HTTP reply, which is passed on unchanged.
func (s *Server) proxyWebSocket(w http.ResponseWriter, r *http.Request, t *tunnel, tail string) {
	id := fmt.Sprintf("%d-%d", time.Now().UnixNano(), atomic.AddUint64(&tunnelSeq, 1))
	ch := make(chan tunnelReply, 64)
	gone := make(chan struct{})
	t.mu.Lock()
	t.pending[id] = ch
	t.reliable[id] = gone // a serial console must not lose bytes
	t.mu.Unlock()
	defer func() {
		close(gone)
		t.mu.Lock()
		delete(t.pending, id)
		delete(t.reliable, id)
		t.mu.Unlock()
		t.cancel(id)
	}()

	headers := copyHeaders(r.Header, requestHeaders)
	headers["X-Forwarded-For"] = clientIP(r)
	if err := t.send(tunnelRequest{ID: id, Method: http.MethodGet, Path: tail,
		Query: r.URL.RawQuery, Headers: headers, WS: true}); err != nil {
		http.Error(w, "relay send failed", http.StatusBadGateway)
		return
	}

	select {
	case reply, ok := <-ch:
		if !ok {
			http.Error(w, "relay stream stalled", http.StatusGatewayTimeout)
			return
		}
		if reply.Type != "wsopen" {
			if reply.Error != "" {
				http.Error(w, reply.Error, http.StatusBadGateway)
				return
			}
			data, _ := base64.StdEncoding.DecodeString(reply.Body)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(safeStatus(reply.Status))
			_, _ = w.Write(data)
			return
		}
	case <-time.After(30 * time.Second):
		http.Error(w, "relay timeout", http.StatusGatewayTimeout)
		return
	case <-t.closed:
		http.Error(w, "host disconnected", http.StatusBadGateway)
		return
	case <-r.Context().Done():
		return
	}

	// Upgrade adds its own headers; the framing ones set for pages do not
	// belong on a 101 response.
	w.Header().Del("Content-Security-Policy")
	w.Header().Del("X-Frame-Options")
	guest, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer guest.Close()
	guest.SetReadLimit(maxWSMessage)

	// Guest to host.
	guestDone := make(chan struct{})
	go func() {
		defer close(guestDone)
		for {
			kind, data, err := guest.ReadMessage()
			if err != nil {
				return
			}
			if kind != websocket.TextMessage && kind != websocket.BinaryMessage {
				continue
			}
			if t.send(tunnelRequest{ID: id, Type: "wsdata",
				Data:   base64.StdEncoding.EncodeToString(data),
				Binary: kind == websocket.BinaryMessage}) != nil {
				return
			}
		}
	}()

	// Host to guest.
	for {
		select {
		case frame, ok := <-ch:
			if !ok {
				return
			}
			switch frame.Type {
			case "wsdata":
				data, err := base64.StdEncoding.DecodeString(frame.Data)
				if err != nil {
					continue
				}
				kind := websocket.TextMessage
				if frame.Binary {
					kind = websocket.BinaryMessage
				}
				_ = guest.SetWriteDeadline(time.Now().Add(wsWriteWait))
				if guest.WriteMessage(kind, data) != nil {
					return
				}
			case "end":
				_ = guest.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
					time.Now().Add(wsWriteWait))
				return
			}
		case <-guestDone:
			return
		case <-t.closed:
			return
		}
	}
}
