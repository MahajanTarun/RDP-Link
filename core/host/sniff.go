package host

import (
	"bufio"
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// One port serves both HTTPS and plain HTTP. The first byte of a connection
// tells them apart. Plain HTTP is for programs on this machine (the relay
// client, the launcher, an SSH tunnel); anybody else is sent to HTTPS.

const (
	tlsHandshakeByte = 0x16
	sniffTimeout     = 10 * time.Second
	// maxSniffing bounds connections that were opened but have said nothing.
	maxSniffing = 256
)

type sniffListener struct {
	net.Listener
	config *tls.Config
	ready  chan net.Conn
	slots  chan struct{}
	once   sync.Once
	closed chan struct{}
	err    error
}

func newSniffListener(inner net.Listener, config *tls.Config) *sniffListener {
	l := &sniffListener{
		Listener: inner, config: config,
		ready:  make(chan net.Conn),
		slots:  make(chan struct{}, maxSniffing),
		closed: make(chan struct{}),
	}
	go l.run()
	return l
}

func (l *sniffListener) run() {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			l.stop(err)
			return
		}
		select {
		case l.slots <- struct{}{}:
			go l.sniff(conn)
		default:
			_ = conn.Close()
		}
	}
}

func (l *sniffListener) stop(err error) {
	l.once.Do(func() { l.err = err; close(l.closed) })
}

func (l *sniffListener) sniff(conn net.Conn) {
	defer func() { <-l.slots }()
	_ = conn.SetReadDeadline(time.Now().Add(sniffTimeout))
	peeked := &peekedConn{Conn: conn, r: bufio.NewReaderSize(conn, 4096)}
	first, err := peeked.r.Peek(1)
	if err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	var out net.Conn = peeked
	if first[0] == tlsHandshakeByte {
		out = tls.Server(peeked, l.config)
	}
	select {
	case l.ready <- out:
	case <-l.closed:
		_ = conn.Close()
	}
}

func (l *sniffListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ready:
		return conn, nil
	case <-l.closed:
		return nil, l.err
	}
}

func (l *sniffListener) Close() error {
	err := l.Listener.Close()
	l.stop(net.ErrClosed)
	return err
}

type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func fromThisMachine(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requireTLS answers a plain request from another machine: a page is sent to
// its HTTPS address, and programs are told to switch with status 426.
func requireTLS(w http.ResponseWriter, r *http.Request) bool {
	if r.TLS != nil || fromThisMachine(r) {
		return true
	}
	w.Header().Set("Cache-Control", "no-store")
	page := r.Method == http.MethodGet &&
		strings.Contains(r.Header.Get("Accept"), "text/html")
	if page && r.Host != "" {
		// #nosec G710 -- the same host and path, on HTTPS
		http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusTemporaryRedirect)
		return false
	}
	w.Header().Set("Upgrade", "TLS/1.2, HTTP/1.1")
	w.Header().Set("Connection", "Upgrade")
	http.Error(w, "this host only accepts encrypted connections; use https://", http.StatusUpgradeRequired)
	return false
}
