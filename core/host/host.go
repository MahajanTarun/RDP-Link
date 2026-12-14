// Package host implements the host agent: screen capture + HTTP stream + input.
package host

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MahajanTarun/Remote-Setu/core/clipboard"
	"github.com/MahajanTarun/Remote-Setu/core/input"
	"github.com/pion/mediadevices"
	_ "github.com/pion/mediadevices/pkg/driver/screen"
)

type Agent struct {
	PeerID   string
	Alias    string
	Password string
	// readOnly is read by request handlers and may be flipped at runtime by
	// a relay policy, so it is atomic. Use SetReadOnly / IsReadOnly.
	readOnly atomic.Bool
	// TestPattern streams a synthetic frame instead of capturing the screen.
	// It exists so the host stack can be validated in environments where GDI
	// or X11 capture is unavailable (CI, Wine, headless runners).
	TestPattern bool

	frameNew    chan struct{} // closed when a new picture is ready
	frameAt     time.Time     // when the current picture was captured
	lastWatched atomic.Int64  // when a viewer last asked for a picture
	// ForceLegacyCapture uses the synchronous CoreGraphics capture path on
	// macOS instead of ScreenCaptureKit. Useful when SCK blocks.
	ForceLegacyCapture bool
	// Display is the monitor index being captured. It can be changed while
	// the agent is running through POST /display.
	Display int
	// TLSCert and TLSKey turn on HTTPS when both are set. Plain HTTP is then
	// accepted from this machine only.
	TLSCert string
	TLSKey  string
	tlsPin  string // SHA-256 of the certificate in use, lower-case hex
	// TwoFactorFile holds the secret of two-factor login; see twofactor.go.
	TwoFactorFile  string
	codeMu         sync.Mutex
	codeLastStep   int64
	codeWrong      int
	codeFirstWrong time.Time
	// Device bridge configuration (all optional).
	//
	// The host's microphone/system audio and its camera are privacy
	// sensitive, so they are only served when the operator asked for them:
	// either with AllowAudio/AllowCamera or by naming a device explicitly.
	AllowAudio   bool
	AllowCamera  bool
	AudioInput   string
	CameraDevice string
	SerialPath   string
	Forwards     map[int]bool
	// VirtualCamera is a v4l2loopback device (Linux) fed by guest camera frames.
	VirtualCamera string
	// USBIP enables USB/IP export controls.
	USBIP bool
	LANIP string
	WANIP string
	// Bind limits the agent to one local address; empty means every interface.
	Bind string
	Port int

	mu        sync.Mutex
	raw       *image.RGBA
	pngCache  []byte
	pngSeq    uint64
	frameJPG  []byte
	frameSeq  uint64
	frameHash uint64
	vt        *mediadevices.VideoTrack

	// encodeMu lets one request encode a whole picture for all of them.
	encodeMu sync.Mutex
	// sent holds the pictures viewers have, to send only what changed.
	sentMu sync.Mutex
	sent   []sentFrame

	// Capture health: ScreenCaptureKit can block forever on some macOS
	// builds, so the HTTP loop uses a watchdog and then falls back to the
	// synchronous CoreGraphics path.
	captureMu     sync.Mutex
	captureLegacy bool
	captureBusy   bool

	clipMu   sync.Mutex
	clipText string
	// clipReadAt is when the operating system clipboard was last read.
	clipReadAt time.Time

	recordMu     sync.Mutex
	recording    bool
	recordCancel context.CancelFunc
	recordPath   string

	done     chan struct{}
	stopOnce sync.Once

	dispMu sync.RWMutex

	guestCamMu  sync.Mutex
	guestCamJPG []byte
	guestCamSeq uint64
	guestCamAt  time.Time

	failMu sync.Mutex
	fails  map[string]*failEntry

	// Sessions are short-lived tokens handed out by POST /session. They let
	// a browser authenticate without putting the access password into a URL.
	sessMu   sync.Mutex
	sessions map[string]time.Time

	// challenges are the single-use nonces of the challenge-response login.
	chalMu     sync.Mutex
	challenges map[string]pendingChallenge

	// mediaTokens are purpose-scoped, very short-lived tokens for players
	// (ffplay, native media elements) that can only be given a URL. They are
	// only valid for read-only media paths, so a leaked URL cannot drive
	// input, read the clipboard, or manage devices.
	mediaMu     sync.Mutex
	mediaTokens map[string]mediaGrant

	// relaySecret proves that a request was forwarded by this process'
	// relay client. Only those requests may set X-Forwarded-For.
	relaySecret string
}

type failEntry struct {
	count int
	first time.Time
}

const (
	maxInputBody  = 64 << 10
	maxUploadSize = 512 << 20
	maxUploadFile = 256 << 20
	authWindow    = time.Minute
	authMaxFails  = 20
	// maxFailEntries bounds the throttle table so a flood of failed logins
	// from spoofed addresses cannot grow it without limit.
	maxFailEntries = 4096
	// sessionTTL is how long a browser session stays valid.
	sessionTTL = 12 * time.Hour
	// maxSessions bounds the session table.
	maxSessions = 64
	// mediaTokenTTL is intentionally short: a media URL may end up in a
	// process list or a player's log, so it expires quickly.
	mediaTokenTTL = 2 * time.Minute
	// maxMediaTokens bounds the media token table.
	maxMediaTokens = 64
	// sessionCookie is the name of the browser session cookie.
	sessionCookie = "rdplink_sid"
	// secureCookie is its name on a direct HTTPS connection. Browsers do not
	// let a plain page replace a Secure cookie of the same name, so sharing
	// one name would block logins after encryption is turned off.
	secureCookie = "rdplink_ssid"
	// maxClipboardBody caps a clipboard write from a guest.
	maxClipboardBody = 1 << 20
	// clipboardCacheTTL is how long a clipboard read is reused.
	clipboardCacheTTL = 750 * time.Millisecond
)

func New(peerID, alias, password string, port int) *Agent {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		secret = []byte(fmt.Sprintf("%d", time.Now().UnixNano()))
	}
	a := &Agent{PeerID: peerID, Alias: alias, Password: password, Port: port,
		fails:       map[string]*failEntry{},
		sessions:    map[string]time.Time{},
		mediaTokens: map[string]mediaGrant{},
		relaySecret: hex.EncodeToString(secret),
		Forwards:    map[int]bool{}, done: make(chan struct{})}
	a.LANIP = lanIP()
	if LookupPublicIP {
		a.WANIP = wanIP()
	}
	return a
}

// SetReadOnly switches view-only mode on or off. It is safe to call while the
// agent is serving.
func (a *Agent) SetReadOnly(v bool) { a.readOnly.Store(v) }

// IsReadOnly reports whether the agent is in view-only mode.
func (a *Agent) IsReadOnly() bool { return a.readOnly.Load() }

// readOnlyBlocked lists every endpoint that changes host state or pushes data
// to the host. In view-only mode a guest may watch and listen, nothing else.
func readOnlyBlocked(r *http.Request) bool {
	p := r.URL.Path
	switch p {
	case "/input", "/upload", "/display", "/record/start", "/record/stop",
		"/quit", "/usb/bind", "/usb/unbind", "/serial", "/mic", "/camera/in",
		// A view-only guest may watch and listen, nothing else: the host
		// clipboard and the inbox are data, not picture.
		"/clipboard", "/files", "/download":
		return true
	}
	return strings.HasPrefix(p, "/port/")
}

// RelaySecret returns the per-process secret that marks relay-forwarded
// requests. It is handed to the in-process relay client.
func (a *Agent) RelaySecret() string { return a.relaySecret }

// Done is closed when the agent stops. Background workers use it to shut
// down together with the host.
func (a *Agent) Done() <-chan struct{} { return a.done }

// FramePNG returns the latest frame as PNG, encoding lazily on the first
// request for each captured frame.
// Stop shuts the host agent down gracefully.
func (a *Agent) Stop() {
	a.stopOnce.Do(func() { close(a.done) })
}

func (a *Agent) FramePNG() ([]byte, uint64) {
	a.mu.Lock()
	seq := a.frameSeq
	if a.pngSeq == seq && len(a.pngCache) > 0 {
		defer a.mu.Unlock()
		return a.pngCache, seq
	}
	raw := a.raw
	a.mu.Unlock()
	if raw == nil {
		return nil, seq
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, raw); err != nil {
		return nil, seq
	}
	a.mu.Lock()
	a.pngCache = buf.Bytes()
	a.pngSeq = seq
	a.mu.Unlock()
	return buf.Bytes(), seq
}

// SetDisplay switches the captured monitor. Out-of-range indexes are ignored.
func (a *Agent) SetDisplay(index int) bool {
	if index < 0 || index >= displayCount() {
		return false
	}
	a.dispMu.Lock()
	a.Display = index
	a.dispMu.Unlock()
	return true
}

// toDesktopCoordinates moves a pointer event from the picture the guest sees
// (the captured monitor, starting at 0,0) to the host's virtual desktop.
// Without it, input always landed on the primary monitor after the guest
// switched to another one.
func (a *Agent) toDesktopCoordinates(ev map[string]any) {
	index := a.CurrentDisplay()
	if index <= 0 || index >= displayCount() {
		return
	}
	shiftPointer(ev, index)
}

func shiftPointer(ev map[string]any, index int) {
	ox, oy := displayOrigin(index)
	if x, ok := ev["x"].(float64); ok {
		ev["x"] = x + float64(ox)
	}
	if y, ok := ev["y"].(float64); ok {
		ev["y"] = y + float64(oy)
	}
}

// CurrentDisplay returns the monitor index currently captured.
func (a *Agent) CurrentDisplay() int {
	a.dispMu.RLock()
	defer a.dispMu.RUnlock()
	return a.Display
}

// FrameJPEG returns the current picture, encoded when it is first asked for,
// and a tag that changes only when the pixels do.
func (a *Agent) FrameJPEG() ([]byte, string, uint64) {
	a.mu.Lock()
	img, tag, data := a.raw, a.frameHash, a.frameJPG
	a.mu.Unlock()
	if len(data) == 0 && img != nil {
		data, _ = a.jpegOf(img, tag)
	}
	return data, "image/jpeg", tag
}

// auth enforces the access password, with the same throttling used by every
// endpoint (including the device bridge).
//
// Three credentials are accepted:
//
//   - X-Office-Password: the access password (desktop viewers, CLI tools);
//   - the rdplink_sid cookie: a session handed out by POST /session
//     (browsers, where media elements cannot set headers);
//   - ?token=: a purpose-scoped media token from POST /media-token, only on
//     read-only media paths. A full session token is never accepted in a URL.
//
// The access password is never accepted as a URL query parameter, so it does
// not end up in proxy logs, browser history or the process list.
func (a *Agent) auth(w http.ResponseWriter, r *http.Request) bool {
	// Every endpoint goes through here, so the origin check lives here and
	// not in a wrapper that the device bridge could bypass.
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return false
	}
	ip := clientIP(r, a.relaySecret)
	if a.Password == "" {
		http.Error(w, "host password not configured", http.StatusForbidden)
		return false
	}
	// A password guess spends an attempt before it is compared, so a correct
	// guess is refused too once the limit is reached. Sessions are random
	// 256-bit tokens that cannot be guessed, so they are never throttled and
	// a guest who is already signed in is not locked out by someone else.
	if supplied := r.Header.Get("X-Office-Password"); supplied != "" {
		if !a.beginAttempt(ip) {
			a.tooManyAttempts(w)
			return false
		}
		if a.passwordMatches(supplied) {
			a.refundAttempt(ip)
			return a.passwordIsEnough(w)
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	if token := cookieSessionToken(r); token != "" && a.validSession(token) {
		return true
	}
	// Native clients have no cookie jar and send the session in a header.
	if token := r.Header.Get(sessionHeader); token != "" && a.validSession(token) {
		return true
	}
	if token := r.URL.Query().Get("token"); token != "" &&
		mediaPathAllowed(r.URL.Path) && a.validMediaToken(token, mediaScope) {
		return true
	}
	// No password was offered, so nothing was guessed.
	http.Error(w, "unauthorized", http.StatusUnauthorized)
	return false
}

// passwordIsEnough refuses a correct password that came without a sign-in
// code. With two-factor login on, only POST /session can finish the login.
func (a *Agent) passwordIsEnough(w http.ResponseWriter) bool {
	if secret, err := a.twoFactorSecret(); secret == "" && err == nil {
		return true
	}
	needCode(w, "code needed")
	return false
}

// needCode tells the client to ask for a sign-in code.
func needCode(w http.ResponseWriter, message string) {
	w.Header().Set("X-Rdp-Need", "code")
	http.Error(w, message, http.StatusUnauthorized)
}

// tooManyAttempts writes a distinct 429 so clients can tell a temporary
// throttle from a wrong password and back off for the right amount of time.
func (a *Agent) tooManyAttempts(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(int(authWindow/time.Second)))
	http.Error(w, "too many attempts", http.StatusTooManyRequests)
}

// cookieSessionToken extracts a browser session token from the cookie only.
func cookieSessionToken(r *http.Request) string {
	if cookie, err := r.Cookie(cookieName(r)); err == nil {
		return cookie.Value
	}
	return ""
}

func cookieName(r *http.Request) string {
	if r.TLS != nil {
		return secureCookie
	}
	return sessionCookie
}

// mediaGrant is a short-lived credential limited to one purpose.
type mediaGrant struct {
	expiry time.Time
	scope  string
}

const mediaScope = "media"

// mediaPathAllowed lists the read-only endpoints that a URL token may reach.
// Everything else (input, clipboard, files, devices) requires a session
// cookie or the access password header.
func mediaPathAllowed(path string) bool {
	switch path {
	case "/frame.jpg", "/frame.png", "/stream.mjpg", "/audio", "/camera.mjpg":
		return true
	default:
		return false
	}
}

// newMediaToken issues a purpose-scoped token for header-less players.
func (a *Agent) newMediaToken(scope string) string {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	token := hex.EncodeToString(buf)
	now := time.Now()
	a.mediaMu.Lock()
	defer a.mediaMu.Unlock()
	for key, grant := range a.mediaTokens {
		if now.After(grant.expiry) {
			delete(a.mediaTokens, key)
		}
	}
	if len(a.mediaTokens) >= maxMediaTokens {
		oldestKey, oldest := "", now
		for key, grant := range a.mediaTokens {
			if grant.expiry.Before(oldest) {
				oldestKey, oldest = key, grant.expiry
			}
		}
		delete(a.mediaTokens, oldestKey)
	}
	a.mediaTokens[token] = mediaGrant{expiry: now.Add(mediaTokenTTL), scope: scope}
	return token
}

// validMediaToken reports whether a media token is active and in scope.
func (a *Agent) validMediaToken(token, scope string) bool {
	a.mediaMu.Lock()
	defer a.mediaMu.Unlock()
	grant, ok := a.mediaTokens[token]
	if !ok {
		return false
	}
	if time.Now().After(grant.expiry) || grant.scope != scope {
		delete(a.mediaTokens, token)
		return false
	}
	return true
}

// newSession issues a session token.
func (a *Agent) newSession() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	token := hex.EncodeToString(buf)
	now := time.Now()
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	for key, expiry := range a.sessions {
		if now.After(expiry) {
			delete(a.sessions, key)
		}
	}
	if len(a.sessions) >= maxSessions {
		// Drop the oldest session when the table is full.
		oldestKey, oldest := "", now
		for key, expiry := range a.sessions {
			if expiry.Before(oldest) {
				oldestKey, oldest = key, expiry
			}
		}
		delete(a.sessions, oldestKey)
	}
	a.sessions[token] = now.Add(sessionTTL)
	return token
}

// validSession reports whether a session token is still active.
func (a *Agent) validSession(token string) bool {
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	expiry, ok := a.sessions[token]
	if !ok {
		return false
	}
	if time.Now().After(expiry) {
		delete(a.sessions, token)
		return false
	}
	return true
}

// handleSession exchanges the access password for a session cookie.
func (a *Agent) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	ip := clientIP(r, a.relaySecret)
	if a.Password == "" {
		http.Error(w, "host password not configured", http.StatusForbidden)
		return
	}
	supplied := r.Header.Get("X-Office-Password")
	var body struct {
		Password string `json:"password"`
		// Nonce and Proof answer GET /session/challenge, so the password
		// itself does not have to be sent.
		Nonce string `json:"nonce"`
		Proof string `json:"proof"`
		// Code is the six-digit sign-in code; see twofactor.go.
		Code      string `json:"code"`
		CodeProof string `json:"codeProof"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	if supplied == "" {
		supplied = body.Password
	}
	if !a.beginAttempt(ip) {
		a.tooManyAttempts(w)
		return
	}
	authenticated := false
	key := ""
	if body.Nonce != "" {
		key = a.proofKey(body.Nonce, body.Proof)
		authenticated = key != ""
	} else {
		authenticated = a.passwordMatches(supplied)
	}
	if !authenticated {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch err := a.checkCode(body.Code, body.Nonce, body.CodeProof); {
	case err == nil:
	case errors.Is(err, errCodeNeeded):
		a.refundAttempt(ip)
		needCode(w, err.Error())
		return
	case errors.Is(err, errTooManyCodes):
		auditLog("too many wrong sign-in codes; last from " + ip)
		w.Header().Set("Retry-After", strconv.Itoa(int(codeWindow/time.Second)))
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	default:
		auditLog("sign-in code refused for " + ip + ": " + err.Error())
		needCode(w, err.Error())
		return
	}
	a.refundAttempt(ip)
	token := a.newSession()
	if token == "" {
		http.Error(w, "session failed", http.StatusInternalServerError)
		return
	}
	auditLog("login ok from " + ip)
	// The cookie is marked Secure whenever the connection is encrypted. On a
	// plain LAN connection it has to stay usable, so the flag follows the
	// transport instead of being hard-coded.
	// #nosec G124 -- Secure is set for every HTTPS request (see above).
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName(r),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(sessionTTL / time.Second),
	})
	w.Header().Set("Content-Type", "application/json")
	answer := map[string]any{
		"token":     token,
		"expiresIn": int(sessionTTL / time.Second),
	}
	if key != "" {
		answer["hostProof"] = a.hostProof(key, body.Nonce)
	}
	_ = json.NewEncoder(w).Encode(answer)
}

// handleMediaToken issues a short-lived, read-only token for players that
// cannot send an Authorization header (ffplay). It requires a real session
// cookie or the access password, so a media token can never mint another.
func (a *Agent) handleMediaToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	ip := clientIP(r, a.relaySecret)
	if a.Password == "" {
		http.Error(w, "host password not configured", http.StatusForbidden)
		return
	}
	authorized := false
	if supplied := r.Header.Get("X-Office-Password"); supplied != "" {
		if !a.beginAttempt(ip) {
			a.tooManyAttempts(w)
			return
		}
		authorized = a.passwordMatches(supplied)
		if authorized {
			a.refundAttempt(ip)
			if !a.passwordIsEnough(w) {
				return
			}
		}
	} else if token := cookieSessionToken(r); token != "" {
		authorized = a.validSession(token)
	}
	if !authorized {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	token := a.newMediaToken(mediaScope)
	if token == "" {
		http.Error(w, "token failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{
		"token":     token,
		"scope":     mediaScope,
		"expiresIn": int(mediaTokenTTL / time.Second),
	})
}

// sameOrigin reports whether a request comes from this host's own pages.
// Browsers send Origin on state-changing requests, so this blocks a web page
// on another site from driving the host with a stolen or guessed password.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // native clients do not send Origin
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}

func (a *Agent) Serve() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/session", a.handleSession)
	mux.HandleFunc("/session/challenge", a.handleChallenge)
	mux.HandleFunc("/session/logout", a.handleLogout)
	mux.HandleFunc("/media-token", a.handleMediaToken)
	// auth accepts the access password, a session cookie or a media token,
	// and rejects cross-origin requests. It lives on the Agent so that the
	// device bridge endpoints are covered as well.
	auth := a.auth
	mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"peerId": a.PeerID,
			"alias":  a.Alias,
			"lanIp":  a.LANIP,
			"wanIp":  a.WANIP,
			"port":   a.Port,
			"input":  input.PermissionError() == nil,
			"screen": ScreenAllowed(),
			// Key events this host understands beyond plain text: modifier
			// combinations ("mods") and F1-F12 ("fn").
			"keys": []string{"mods", "fn"},
		})
	})
	mux.HandleFunc("/displays", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		type display struct {
			Index   int  `json:"index"`
			Width   int  `json:"width"`
			Height  int  `json:"height"`
			Primary bool `json:"primary"`
		}
		count := displayCount()
		list := make([]display, 0, count)
		for i := 0; i < count; i++ {
			w, h := displaySize(i)
			list = append(list, display{Index: i, Width: w, Height: h, Primary: i == 0})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"count": count, "active": a.CurrentDisplay(), "displays": list,
		})
	})
	mux.HandleFunc("/display", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Index int `json:"index"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if !a.SetDisplay(body.Index) {
			http.Error(w, "no such display", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("/frame.png", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		a.lastWatched.Store(time.Now().UnixNano())
		f, seq := a.FramePNG()
		if len(f) == 0 {
			http.Error(w, "no frame", http.StatusServiceUnavailable)
			return
		}
		etag := fmt.Sprintf("\"p%d\"", seq)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(f)
	})
	mux.HandleFunc("/frame.jpg", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		a.awaitFrame(r)
		f, mime, seq := a.FrameJPEG()
		if len(f) == 0 {
			http.Error(w, "no frame", http.StatusServiceUnavailable)
			return
		}
		etag := frameTag(seq)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("X-Frame-Age", a.frameAge())
		w.Header().Set("Content-Type", mime)
		w.Write(f)
	})
	mux.HandleFunc("/frame.delta", a.handleFrameDelta)
	mux.HandleFunc("/input", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if !auth(w, r) {
			return
		}
		var ev map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxInputBody)).Decode(&ev); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		a.toDesktopCoordinates(ev)
		if err := input.Inject(ev); err != nil {
			if errors.Is(err, input.ErrPermissionDenied) {
				http.Error(w,
					"accessibility permission required: grant Remote Setu access in "+
						"System Settings → Privacy & Security → Accessibility",
					http.StatusForbidden)
				return
			}
			if errors.Is(err, input.ErrBadEvent) {
				http.Error(w, "unknown input event", http.StatusBadRequest)
				return
			}
			if errors.Is(err, input.ErrNoDisplay) {
				http.Error(w, "the host has no display to control", http.StatusServiceUnavailable)
				return
			}
			fmt.Printf("input inject: %v\n", err)
			http.Error(w, "input injection failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// clipboard sync
	mux.HandleFunc("/clipboard", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"text": a.GetClipboard()})
			return
		}
		if r.Method == http.MethodPost {
			var body struct {
				Text string `json:"text"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxClipboardBody)).Decode(&body); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			a.SetClipboard(body.Text)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "method", http.StatusMethodNotAllowed)
	})

	// file transfer
	mux.HandleFunc("/files", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		entries, _ := os.ReadDir(a.InboxDir())
		names := []string{}
		for _, e := range entries {
			if !e.IsDir() {
				names = append(names, e.Name())
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(names)
	})
	mux.HandleFunc("/download", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		path, ok := safeJoin(a.InboxDir(), r.URL.Query().Get("name"))
		if !ok {
			http.Error(w, "name required", http.StatusBadRequest)
			return
		}
		// safeJoin rejects separators and parent traversal.
		info, err := os.Lstat(path) // #nosec G304 G703
		if err != nil || !info.Mode().IsRegular() {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		// The file is a download, not a page: never let the browser render
		// it inline. mime.FormatMediaType quotes the name safely, even when
		// it contains a double quote.
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment",
			map[string]string{"filename": sanitizeName(r.URL.Query().Get("name"))}))
		if r.Header.Get("Range") == "" {
			auditLog(fmt.Sprintf("download %q by %s", filepath.Base(path), clientIP(r, a.relaySecret)))
		}
		http.ServeFile(w, r, path)
	})
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		// Guests may not fill the disk: the inbox (uploads and recordings)
		// has a total budget, and the person at the host empties it.
		if dirSize(a.InboxDir()) >= maxInboxBytes {
			http.Error(w, "the host's inbox is full; remove files on the host first",
				http.StatusInsufficientStorage)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxUploadSize)
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// The guest may name the file explicitly (?name=). Otherwise the
		// multipart filename is used.
		requested := sanitizeName(r.URL.Query().Get("name"))
		saved := 0
		var failure error
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				http.Error(w, "invalid multipart body", http.StatusBadRequest)
				return
			}
			name := sanitizeName(part.FileName())
			if requested != "" {
				name = requested
			}
			path, ok := safeJoin(a.InboxDir(), name)
			if !ok || strings.HasPrefix(name, ".") {
				_ = part.Close()
				continue
			}
			// #nosec G304 G703 -- safeJoin rejects separators and parent traversal.
			f, err := os.Create(path)
			if err != nil {
				failure = err
				_ = part.Close()
				continue
			}
			written, copyErr := io.Copy(f, io.LimitReader(part, maxUploadFile))
			closeErr := f.Close()
			_ = part.Close()
			if copyErr != nil {
				failure = copyErr
				_ = os.Remove(path)
				continue
			}
			if closeErr != nil {
				failure = closeErr
				_ = os.Remove(path)
				continue
			}
			if written >= maxUploadFile {
				_ = os.Remove(path)
				http.Error(w, "file exceeds the upload limit", http.StatusRequestEntityTooLarge)
				return
			}
			saved++
			auditLog(fmt.Sprintf("upload %q (%d bytes) by %s", name, written, clientIP(r, a.relaySecret)))
		}
		if failure != nil {
			http.Error(w, "upload failed: "+failure.Error(), http.StatusInternalServerError)
			return
		}
		if saved == 0 {
			http.Error(w, "no file part in the upload", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// session recording (consent-gated by host running the agent)
	mux.HandleFunc("/record/start", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		name := r.URL.Query().Get("name")
		if err := a.StartRecording(name); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/record/stop", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		a.StopRecording()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/record/status", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		rec, path := a.RecordingStatus()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"recording": rec, "path": path})
	})

	mux.HandleFunc("/capabilities", a.handleCapabilities)
	mux.HandleFunc("/audio", a.handleAudio)
	mux.HandleFunc("/mic", a.handleMicWS)
	mux.HandleFunc("/camera.mjpg", a.handleCamera)
	mux.HandleFunc("/camera/in", a.handleGuestCameraWS)
	mux.HandleFunc("/usb/list", a.handleUSBList)
	mux.HandleFunc("/usb/bind", a.handleUSBBind)
	mux.HandleFunc("/usb/unbind", a.handleUSBUnbind)
	mux.HandleFunc("/serial", a.handleSerialWS)
	mux.HandleFunc("/port/", a.handlePortProxy)

	mux.HandleFunc("/logo.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(logoPNG)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(viewerHTML))
	})
	mux.HandleFunc("/ui", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ui" && r.URL.Path != "/ui/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(uiHTML))
	})
	mux.HandleFunc("/quit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if !auth(w, r) {
			return
		}
		auditLog("quit requested by " + clientIP(r, a.relaySecret))
		w.WriteHeader(http.StatusNoContent)
		go a.Stop()
	})
	listeners, err := a.listen()
	if err != nil {
		return err
	}
	// View-only mode is enforced once, in front of every handler, so a new
	// endpoint cannot forget the check. Authentication still runs first so an
	// unauthenticated caller learns nothing about the mode.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w, r)
		if a.tlsPin != "" && !requireTLS(w, r) {
			return
		}
		// A client that sends its headers and then stalls must not hold a
		// connection for ever. Streams and WebSockets manage their own
		// lifetime and are left alone.
		if limit := bodyReadLimit(r.URL.Path); limit > 0 {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(limit))
		}
		if a.IsReadOnly() && readOnlyBlocked(r) {
			if !a.auth(w, r) {
				return
			}
			http.Error(w, "read-only", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	if a.TLSCert != "" && a.TLSKey != "" {
		cert, err := tls.LoadX509KeyPair(a.TLSCert, a.TLSKey)
		if err != nil {
			for _, ln := range listeners {
				_ = ln.Close()
			}
			return fmt.Errorf("tls: %w", err)
		}
		cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		sum := sha256.Sum256(cert.Certificate[0])
		a.tlsPin = hex.EncodeToString(sum[:])
		for i, ln := range listeners {
			listeners[i] = newSniffListener(ln, cfg)
		}
	}
	errCh := make(chan error, len(listeners))
	for _, ln := range listeners {
		go func(l net.Listener) { errCh <- server.Serve(l) }(ln)
	}
	select {
	case err := <-errCh:
		if err == http.ErrServerClosed {
			return nil
		}
		return err
	case <-a.done:
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			// Long-lived streams and hijacked WebSockets never go idle, so a
			// graceful shutdown times out with them open. Stopping the agent
			// is not an error: drop what is left.
			_ = server.Close()
		}
		return nil
	}
}

//go:embed viewer.html
var viewerHTML string

//go:embed ui.html
var uiHTML string

//go:embed logo.png
var logoPNG []byte

func lanIP() string {
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil {
				return ipnet.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

// listen opens the agent's sockets: every interface by default, or only the
// address given with --bind (for example 127.0.0.1 when guests come in
// through the relay or an SSH tunnel, or one LAN address on a multi-homed
// machine).
func (a *Agent) listen() ([]net.Listener, error) {
	port := strconv.Itoa(a.Port)
	if a.Bind != "" {
		ip := net.ParseIP(a.Bind)
		if ip == nil {
			return nil, fmt.Errorf("--bind needs an IP address, got %q", a.Bind)
		}
		network := "tcp4"
		if ip.To4() == nil {
			network = "tcp6"
		}
		ln, err := net.Listen(network, net.JoinHostPort(ip.String(), port))
		if err != nil {
			return nil, err
		}
		return []net.Listener{ln}, nil
	}
	// #nosec G102 -- the host is intentionally reachable on the local network.
	ln4, err := net.Listen("tcp4", "0.0.0.0:"+port)
	if err != nil {
		return nil, err
	}
	listeners := []net.Listener{ln4}
	// Listen on IPv6 separately. A single ":port" listener asks for a
	// dual-stack socket, and macOS 26 completes the TCP handshake for LAN
	// IPv4 clients on that socket without ever delivering them to accept().
	// Two explicit sockets (tcp4 + tcp6 with IPV6_V6ONLY) work everywhere.
	// #nosec G102 -- the host is intentionally reachable on the local network.
	if ln6, err := net.Listen("tcp6", "[::]:"+port); err == nil {
		listeners = append(listeners, ln6)
	}
	return listeners, nil
}

// maxInboxBytes is the total size the inbox may reach before uploads are
// refused.
const maxInboxBytes = 8 << 30

// dirSize adds up the regular files below dir.
func dirSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// WaylandSession reports whether this Linux desktop runs Wayland, where the
// X11 screen capture and input injection the agent uses do not work.
func WaylandSession() bool {
	return runtime.GOOS == "linux" &&
		(strings.EqualFold(os.Getenv("XDG_SESSION_TYPE"), "wayland") ||
			(os.Getenv("WAYLAND_DISPLAY") != "" && os.Getenv("DISPLAY") == ""))
}

// LookupPublicIP controls whether a new agent asks a public service
// (api.ipify.org) for this machine's internet address. It is only used to
// show a WAN address and to name it in the self-signed certificate; set it
// to false (office-rdp --no-public-ip) to make no outside request at all.
var LookupPublicIP = true

func wanIP() string {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("https://api.ipify.org")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	buf, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	// The answer ends up in /info, the console and a certificate: accept an
	// address and nothing else.
	ip := net.ParseIP(strings.TrimSpace(string(buf)))
	if ip == nil {
		return ""
	}
	return ip.String()
}

// GetClipboard returns the host clipboard.
//
// The operating system clipboard is read on demand and cached for a moment.
// A background poll every 500 ms would spawn a helper process twice a second
// on every platform (powershell.exe on Windows) even when no guest is
// connected.
func (a *Agent) GetClipboard() string {
	a.clipMu.Lock()
	if !a.clipReadAt.IsZero() && time.Since(a.clipReadAt) < clipboardCacheTTL {
		text := a.clipText
		a.clipMu.Unlock()
		return text
	}
	a.clipMu.Unlock()

	text := clipboard.Read()
	a.clipMu.Lock()
	a.clipText = text
	a.clipReadAt = time.Now()
	a.clipMu.Unlock()
	return text
}

// SetClipboard writes text to the host clipboard and to the cache.
func (a *Agent) SetClipboard(text string) {
	a.clipMu.Lock()
	a.clipText = text
	a.clipReadAt = time.Now()
	a.clipMu.Unlock()
	clipboard.Write(text)
}

func (a *Agent) InboxDir() string {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".config", "office-rdp", "inbox")
	os.MkdirAll(dir, 0o700)
	return dir
}

// safeJoin resolves name inside base and rejects traversal.
func safeJoin(base, name string) (string, bool) {
	name = sanitizeName(name)
	if name == "" {
		return "", false
	}
	path := filepath.Join(base, name)
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return path, true
}

func sanitizeName(name string) string {
	name = filepath.Base(name)
	if name == "." || name == "/" || name == "" {
		return ""
	}
	return name
}

func (a *Agent) StartRecording(name string) error {
	a.recordMu.Lock()
	defer a.recordMu.Unlock()
	if a.recording {
		return nil
	}
	if a.vt == nil {
		return fmt.Errorf("no capture track")
	}
	if name == "" {
		name = fmt.Sprintf("recording-%d.h264", time.Now().Unix())
	}
	name = sanitizeName(name)
	if name == "" {
		return fmt.Errorf("invalid name")
	}
	dir := filepath.Join(a.InboxDir(), "recordings")
	os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, name)
	ctx, cancel := context.WithCancel(context.Background())
	a.recordCancel = cancel
	a.recording = true
	a.recordPath = path
	go func() {
		reader, err := a.vt.NewEncodedIOReader("video/h264")
		if err != nil {
			auditLog("record error: " + err.Error())
			a.StopRecording()
			return
		}
		defer reader.Close()
		f, err := os.Create(path) // #nosec G304 G703 -- path is sanitized in StartRecording
		if err != nil {
			auditLog("record file error: " + err.Error())
			a.StopRecording()
			return
		}
		defer f.Close()
		buf := make([]byte, 64*1024)
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			n, err := reader.Read(buf)
			if n > 0 {
				f.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	auditLog("recording started " + path)
	return nil
}

func (a *Agent) StopRecording() {
	a.recordMu.Lock()
	defer a.recordMu.Unlock()
	if !a.recording {
		return
	}
	if a.recordCancel != nil {
		a.recordCancel()
	}
	a.recording = false
	auditLog("recording stopped " + a.recordPath)
}

func (a *Agent) RecordingStatus() (bool, string) {
	a.recordMu.Lock()
	defer a.recordMu.Unlock()
	return a.recording, a.recordPath
}

// clientIP returns the address used for throttling. X-Forwarded-For is only
// believed when the request carries this process' relay secret, because any
// local process (or a guest tunnelled in through adb/ssh port forwarding)
// could otherwise spoof an address and bypass the limiter.
func clientIP(r *http.Request, relaySecret string) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if relaySecret == "" {
		return throttleKey(host)
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Rdp-Relay-Secret")),
		[]byte(relaySecret)) != 1 {
		return throttleKey(host)
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first := strings.Split(xff, ",")[0]; strings.TrimSpace(first) != "" {
			return throttleKey(strings.TrimSpace(first))
		}
	}
	return throttleKey(host)
}

// throttleKey maps an address to the bucket its password guesses are counted
// in. One machine owns a whole IPv6 /64 and both loopback addresses, so those
// share a bucket; otherwise a single client could rotate through addresses
// and never reach the limit.
func throttleKey(addr string) string {
	if i := strings.IndexByte(addr, '%'); i >= 0 {
		addr = addr[:i] // drop an IPv6 zone
	}
	ip := net.ParseIP(addr)
	if ip == nil {
		return addr
	}
	if ip.IsLoopback() {
		return "loopback"
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// bodyReadLimit is how long a request may take to deliver its body. Zero
// means no limit: long-lived streams, WebSockets and forwarded ports.
func bodyReadLimit(path string) time.Duration {
	switch path {
	case "/mic", "/serial", "/camera/in", "/audio", "/camera.mjpg":
		return 0
	case "/upload":
		return 30 * time.Minute
	}
	if strings.HasPrefix(path, "/port/") {
		return 0
	}
	return 30 * time.Second
}

// setSecurityHeaders hardens every response. The pages are self-contained
// (inline script and style, same-origin API), so the policy can be strict.
func setSecurityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	if strings.HasPrefix(r.URL.Path, "/port/") {
		return // the forwarded application gets its own sandbox policy
	}
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'self'; "+
		"script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; "+
		"img-src 'self' data: blob:; media-src 'self' blob:; "+
		"connect-src 'self' ws: wss:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
}

func (a *Agent) throttled(ip string) bool {
	a.failMu.Lock()
	defer a.failMu.Unlock()
	entry, ok := a.fails[ip]
	if !ok {
		return false
	}
	if time.Since(entry.first) > authWindow {
		delete(a.fails, ip)
		return false
	}
	return entry.count >= authMaxFails
}

// beginAttempt spends one password attempt. Checking and counting happen
// under one lock, so parallel guesses cannot slip past the limit.
func (a *Agent) beginAttempt(ip string) bool {
	a.failMu.Lock()
	defer a.failMu.Unlock()
	if entry, ok := a.fails[ip]; ok && time.Since(entry.first) <= authWindow &&
		entry.count >= authMaxFails {
		return false
	}
	a.noteFailureLocked(ip)
	return true
}

// refundAttempt returns the attempt a correct password spent. Earlier wrong
// guesses stay counted.
func (a *Agent) refundAttempt(ip string) {
	a.failMu.Lock()
	defer a.failMu.Unlock()
	if entry, ok := a.fails[ip]; ok {
		if entry.count--; entry.count <= 0 {
			delete(a.fails, ip)
		}
	}
}

func (a *Agent) noteFailure(ip string) {
	a.failMu.Lock()
	defer a.failMu.Unlock()
	a.noteFailureLocked(ip)
}

func (a *Agent) noteFailureLocked(ip string) {
	entry, ok := a.fails[ip]
	if !ok || time.Since(entry.first) > authWindow {
		if len(a.fails) >= maxFailEntries {
			// Keep the table bounded: drop the oldest entries instead of
			// growing without limit.
			now := time.Now()
			for key, item := range a.fails {
				if now.Sub(item.first) > authWindow {
					delete(a.fails, key)
				}
			}
			if len(a.fails) >= maxFailEntries {
				for key := range a.fails {
					delete(a.fails, key)
					break
				}
			}
		}
		a.fails[ip] = &failEntry{count: 1, first: time.Now()}
		return
	}
	entry.count++
	if entry.count == authMaxFails {
		go auditLog("password attempts from " + ip + " reached the limit; throttled")
	}
}
