// Package relay keeps an outbound tunnel to the rendezvous server so guests can
// reach this host across NAT and changing public IPs.
package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	mrand "math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MahajanTarun/Remote-Setu/core/peerauth"
	"github.com/gorilla/websocket"
)

const maxBody = 32 << 20

// Client maintains the tunnel connection.
type Client struct {
	Rendezvous string
	PeerID     string
	// PrivateKey signs the tunnel handshake. The peer ID is derived from
	// this key, so the rendezvous can verify that the host owns the peer ID
	// it claims.
	PrivateKey ed25519.PrivateKey
	LocalPort  int
	// LocalTLS is set when the local host agent serves HTTPS.
	LocalTLS bool
	Insecure bool
	CAFile   string
	// Secret proves to the local host agent that a forwarded request really
	// came from this process. Only requests carrying it may set
	// X-Forwarded-For.
	Secret string
	// Done stops the reconnect loop when the channel is closed.
	Done <-chan struct{}
}

type request struct {
	ID      string            `json:"id"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   string            `json:"query"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	Stream  bool              `json:"stream,omitempty"`
	Cancel  bool              `json:"cancel,omitempty"`
	// WS opens a WebSocket to the local agent; Type "wsdata" then carries
	// guest messages for it (see rendezvous/tunnel.go).
	WS     bool   `json:"ws,omitempty"`
	Type   string `json:"type,omitempty"`
	Data   string `json:"data,omitempty"`
	Binary bool   `json:"binary,omitempty"`
}

type reply struct {
	Type    string            `json:"type,omitempty"`
	ID      string            `json:"id"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	Data    string            `json:"data,omitempty"`
	Error   string            `json:"error,omitempty"`
	Binary  bool              `json:"binary,omitempty"`
}

// Run connects and reconnects until the process exits or Done is closed.
func (c *Client) Run() {
	backoff := 3 * time.Second
	for {
		if c.stopped() {
			return
		}
		started := time.Now()
		err := c.connectOnce()
		// A tunnel that stayed up was healthy: start the backoff over, so a
		// brief outage hours later is not punished with the longest delay.
		if time.Since(started) > time.Minute {
			backoff = 3 * time.Second
		}
		if err != nil {
			if c.stopped() {
				return
			}
			log.Printf("relay: %v (retrying in %s)", err, backoff)
		}
		// Jitter keeps a fleet of hosts from reconnecting in the same instant
		// after a relay restart.
		// #nosec G404 -- timing jitter, not a secret.
		if !c.sleep(backoff + time.Duration(mrand.Int63n(int64(backoff/2)+1))) {
			return
		}
		if backoff *= 2; backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

// stopped reports whether the client was asked to stop.
func (c *Client) stopped() bool {
	if c.Done == nil {
		return false
	}
	select {
	case <-c.Done:
		return true
	default:
		return false
	}
}

// sleep waits for the given duration and returns false when the client was
// asked to stop in the meantime.
func (c *Client) sleep(d time.Duration) bool {
	if c.Done == nil {
		time.Sleep(d)
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-c.Done:
		return false
	case <-timer.C:
		return true
	}
}

// wsURL builds the tunnel URL and the signature that covers it.
func (c *Client) wsURL() (string, http.Header, error) {
	u, err := url.Parse(c.Rendezvous)
	if err != nil {
		return "", nil, err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/tunnel"
	q := u.Query()
	q.Set("peerId", c.PeerID)
	u.RawQuery = q.Encode()

	header := http.Header{}
	if len(c.PrivateKey) == ed25519.PrivateKeySize {
		timestamp := peerauth.Timestamp()
		nonce := peerauth.Nonce()
		uri := u.RequestURI()
		peerauth.Apply(header, c.PrivateKey, http.MethodGet, uri, timestamp, nonce, nil)
	}
	return u.String(), header, nil
}

func (c *Client) connectOnce() error {
	target, header, err := c.wsURL()
	if err != nil {
		return err
	}
	dialer := websocket.Dialer{HandshakeTimeout: 12 * time.Second}
	if strings.HasPrefix(target, "wss") {
		// #nosec G402 -- --relay-insecure is an explicit operator opt-in for
		// self-signed relays during testing.
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: c.Insecure}
		if c.CAFile != "" {
			pem, err := os.ReadFile(c.CAFile)
			if err != nil {
				return err
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return fmt.Errorf("relay: no certificates in %s", c.CAFile)
			}
			tlsConfig.RootCAs = pool
		}
		dialer.TLSClientConfig = tlsConfig
	}
	conn, resp, err := dialer.Dial(target, header)
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dial %s: %w (%s)", target, err, resp.Status)
		}
		return fmt.Errorf("dial %s: %w", target, err)
	}
	log.Printf("relay: tunnel connected to %s", c.Rendezvous)

	conn.SetReadLimit(64 << 20)
	_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(75 * time.Second))
	})
	var writeMu sync.Mutex
	// One viewer holds a frame poll plus a few short calls, so six slots ran
	// out with two or three guests. Requests beyond the limit get 429.
	sem := make(chan struct{}, maxTunnelRequests)
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				writeMu.Lock()
				_ = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
				writeMu.Unlock()
			case <-done:
				return
			}
		}
	}()
	defer close(done)
	stopReader := make(chan struct{})
	if c.Done != nil {
		go func() {
			select {
			case <-c.Done:
				_ = conn.Close()
			case <-stopReader:
			}
		}()
	}
	defer close(stopReader)

	// Streams that are still running, so the guest can cancel them.
	var streamMu sync.Mutex
	streams := map[string]context.CancelFunc{}
	defer func() {
		streamMu.Lock()
		for _, cancel := range streams {
			cancel()
		}
		streamMu.Unlock()
	}()
	// WebSockets to the local agent that guests opened through the relay.
	sockets := map[string]*localSocket{}

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			_ = conn.Close()
			return err
		}
		var req request
		if json.Unmarshal(data, &req) != nil || req.ID == "" {
			continue
		}
		if req.Type == "wsdata" {
			streamMu.Lock()
			socket := sockets[req.ID]
			streamMu.Unlock()
			if socket != nil {
				socket.write(req)
			}
			continue
		}
		if req.Cancel {
			streamMu.Lock()
			cancel := streams[req.ID]
			delete(streams, req.ID)
			streamMu.Unlock()
			if cancel != nil {
				cancel()
			}
			continue
		}
		send := func(rep reply) {
			out, _ := json.Marshal(rep)
			writeMu.Lock()
			_ = conn.WriteMessage(websocket.TextMessage, out)
			writeMu.Unlock()
		}
		// Never block the WebSocket reader waiting for a worker slot. If all
		// slots are occupied by long streams, blocking here would prevent the
		// reader from seeing their Cancel frames and could pin device captures.
		select {
		case sem <- struct{}{}:
		default:
			if req.WS {
				send(reply{ID: req.ID, Status: http.StatusTooManyRequests,
					Headers: map[string]string{"Content-Type": "text/plain"},
					Body:    base64.StdEncoding.EncodeToString([]byte("relay is busy"))})
			} else if req.Stream {
				send(reply{Type: "stream", ID: req.ID, Status: http.StatusTooManyRequests,
					Headers: map[string]string{"Content-Type": "text/plain"}})
				send(reply{Type: "end", ID: req.ID})
			} else {
				send(reply{ID: req.ID, Status: http.StatusTooManyRequests,
					Headers: map[string]string{"Content-Type": "text/plain"},
					Body:    base64.StdEncoding.EncodeToString([]byte("relay is busy"))})
			}
			continue
		}
		if req.WS {
			ctx, cancel := context.WithCancel(context.Background())
			streamMu.Lock()
			streams[req.ID] = cancel
			streamMu.Unlock()
			go func(req request) {
				defer func() { <-sem }()
				c.webSocket(ctx, req, send, func(socket *localSocket) {
					streamMu.Lock()
					if socket == nil {
						delete(sockets, req.ID)
					} else {
						sockets[req.ID] = socket
					}
					streamMu.Unlock()
				})
				streamMu.Lock()
				delete(streams, req.ID)
				streamMu.Unlock()
				cancel()
			}(req)
			continue
		}
		if req.Stream {
			// The cancel function is registered before the goroutine is
			// started. Otherwise a cancel frame that arrives while the
			// goroutine is still queued would be lost and the host would
			// keep the device open.
			ctx, cancel := context.WithCancel(context.Background())
			streamMu.Lock()
			streams[req.ID] = cancel
			streamMu.Unlock()
			go func(req request) {
				defer func() { <-sem }()
				c.stream(ctx, req, send)
				streamMu.Lock()
				delete(streams, req.ID)
				streamMu.Unlock()
				cancel()
			}(req)
			continue
		}
		go func(req request) {
			defer func() { <-sem }()
			send(c.execute(req))
		}(req)
	}
}

// applyHeaders copies the tunnelled request headers and marks the request as
// coming from this process.
func (c *Client) applyHeaders(dst http.Header, src map[string]string) {
	for k, v := range src {
		if strings.EqualFold(k, "x-rdp-relay-secret") {
			// Never trust a forwarded secret.
			continue
		}
		dst.Set(k, v)
	}
	if c.Secret != "" {
		dst.Set("X-Rdp-Relay-Secret", c.Secret)
	}
}

// stream forwards an incremental response (audio/MJPEG) as frames.
func (c *Client) stream(ctx context.Context, req request, send func(reply)) {
	target, err := c.localURL(req)
	if err != nil {
		send(reply{Type: "end", ID: req.ID, Error: err.Error()})
		return
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, target, nil)
	if err != nil {
		send(reply{Type: "end", ID: req.ID, Error: err.Error()})
		return
	}
	c.applyHeaders(httpReq.Header, req.Headers)
	client := c.localClient(0)
	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			// The guest left; the host already stopped the device.
			send(reply{Type: "end", ID: req.ID})
			return
		}
		send(reply{Type: "end", ID: req.ID, Error: err.Error()})
		return
	}
	defer resp.Body.Close()
	headers := map[string]string{}
	for _, k := range []string{"Content-Type", "ETag", "Cache-Control",
		"Content-Disposition", "Set-Cookie"} {
		if v := resp.Header.Get(k); v != "" {
			headers[k] = v
		}
	}
	send(reply{Type: "stream", ID: req.ID, Status: resp.StatusCode, Headers: headers})
	buf := make([]byte, 16<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			send(reply{Type: "chunk", ID: req.ID,
				Data: base64.StdEncoding.EncodeToString(buf[:n])})
		}
		if err != nil {
			break
		}
	}
	send(reply{Type: "end", ID: req.ID})
}

func (c *Client) execute(req request) reply {
	rep := reply{ID: req.ID}
	target, terr := c.localURL(req)
	if terr != nil {
		rep.Error = terr.Error()
		return rep
	}
	body, err := base64.StdEncoding.DecodeString(req.Body)
	if err != nil {
		rep.Error = "bad body"
		return rep
	}
	httpReq, err := http.NewRequest(req.Method, target, bytes.NewReader(body))
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	c.applyHeaders(httpReq.Header, req.Headers)
	client := c.localClient(25 * time.Second)
	resp, err := client.Do(httpReq)
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	if len(data) > maxBody {
		rep.Status = http.StatusRequestEntityTooLarge
		rep.Headers = map[string]string{"Content-Type": "text/plain"}
		rep.Body = base64.StdEncoding.EncodeToString([]byte("response exceeds 32 MiB relay limit"))
		return rep
	}
	headers := map[string]string{}
	for _, k := range []string{"Content-Type", "ETag", "Cache-Control",
		"Content-Disposition", "Set-Cookie"} {
		if v := resp.Header.Get(k); v != "" {
			headers[k] = v
		}
	}
	rep.Status = resp.StatusCode
	rep.Headers = headers
	rep.Body = base64.StdEncoding.EncodeToString(data)
	return rep
}

// localURL builds the loopback URL for a relayed request. The path comes from
// the relay, which is not trusted: it must be an absolute path, so it can never
// turn the loopback address into userinfo of some other host.
func (c *Client) localURL(req request) (string, error) {
	if !strings.HasPrefix(req.Path, "/") {
		return "", fmt.Errorf("relay: bad request path")
	}
	scheme := "http"
	if c.LocalTLS {
		scheme = "https"
	}
	u := url.URL{
		Scheme:   scheme,
		Host:     net.JoinHostPort("127.0.0.1", strconv.Itoa(c.LocalPort)),
		Path:     req.Path,
		RawQuery: req.Query,
	}
	return u.String(), nil
}

// localClient returns the HTTP client for the host agent in this process.
func (c *Client) localClient(timeout time.Duration) *http.Client {
	client := &http.Client{Timeout: timeout}
	if c.LocalTLS {
		// The request never leaves the loopback interface and goes to the
		// agent running in this very process, whose certificate is usually
		// self-signed and never names 127.0.0.1's caller.
		// #nosec G402 -- loopback connection to our own listener.
		client.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12},
		}
	}
	return client
}

// maxTunnelRequests is how many forwarded requests one host serves at once.
const maxTunnelRequests = 32

// localSocket is a guest's WebSocket to the agent in this process.
type localSocket struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

// write forwards one guest message. The agent is local, so a write that
// cannot finish quickly means it is gone: close instead of stalling the
// tunnel reader.
func (l *localSocket) write(req request) {
	data, err := base64.StdEncoding.DecodeString(req.Data)
	if err != nil {
		return
	}
	kind := websocket.TextMessage
	if req.Binary {
		kind = websocket.BinaryMessage
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if l.conn.WriteMessage(kind, data) != nil {
		_ = l.conn.Close()
	}
}

// webSocket opens the WebSocket a guest asked for on the local agent and
// relays the agent's messages back. attach registers the socket for guest
// messages; attach(nil) removes it.
func (c *Client) webSocket(ctx context.Context, req request, send func(reply), attach func(*localSocket)) {
	refuse := func(status int, text string) {
		send(reply{ID: req.ID, Status: status,
			Headers: map[string]string{"Content-Type": "text/plain"},
			Body:    base64.StdEncoding.EncodeToString([]byte(text))})
	}
	target, err := c.localURL(req)
	if err != nil {
		refuse(http.StatusBadGateway, err.Error())
		return
	}
	target = "ws" + strings.TrimPrefix(target, "http") // http→ws, https→wss
	header := http.Header{}
	c.applyHeaders(header, req.Headers)
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	if c.LocalTLS {
		// #nosec G402 -- loopback connection to our own listener.
		dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	}
	conn, resp, err := dialer.DialContext(ctx, target, header)
	if err != nil {
		// The agent said no (not signed in, feature off…): pass its answer on.
		if resp != nil {
			text, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			refuse(resp.StatusCode, string(text))
			return
		}
		refuse(http.StatusBadGateway, "the host could not open the connection")
		return
	}
	defer conn.Close()
	conn.SetReadLimit(1 << 20)
	attach(&localSocket{conn: conn})
	defer attach(nil)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done(): // the guest left or the tunnel dropped
			_ = conn.Close()
		case <-stop:
		}
	}()
	send(reply{Type: "wsopen", ID: req.ID})
	for {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if kind != websocket.TextMessage && kind != websocket.BinaryMessage {
			continue
		}
		send(reply{Type: "wsdata", ID: req.ID,
			Data:   base64.StdEncoding.EncodeToString(data),
			Binary: kind == websocket.BinaryMessage})
	}
	send(reply{Type: "end", ID: req.ID})
}
