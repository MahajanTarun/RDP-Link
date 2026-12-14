package host

import (
	"net/http"
	"strconv"
	"time"
)

// maxFrameWait is how long /frame.jpg?wait=1 holds a request for a new picture.
const maxFrameWait = 800 * time.Millisecond

// announceFrameLocked wakes every request waiting for a picture. a.mu is held.
func (a *Agent) announceFrameLocked() {
	if a.frameNew != nil {
		close(a.frameNew)
	}
	a.frameNew = make(chan struct{})
}

// beingWatched reports whether a viewer asked for a picture recently.
func (a *Agent) beingWatched() bool {
	return time.Since(time.Unix(0, a.lastWatched.Load())) < 3*time.Second
}

// awaitFrame holds a request until the picture differs from the one the viewer
// already has, so a change is sent at once instead of at the next poll.
func (a *Agent) awaitFrame(r *http.Request) {
	a.awaitFrameAfter(r, r.Header.Get("If-None-Match"))
}

// awaitFrameAfter is awaitFrame for a viewer that has the picture tagged have.
func (a *Agent) awaitFrameAfter(r *http.Request, have string) {
	a.lastWatched.Store(time.Now().UnixNano())
	if have == "" || r.URL.Query().Get("wait") == "" {
		return
	}
	timer := time.NewTimer(maxFrameWait)
	defer timer.Stop()
	for {
		a.mu.Lock()
		changed := frameTag(a.frameHash) != have
		if a.frameNew == nil {
			a.frameNew = make(chan struct{})
		}
		next := a.frameNew
		a.mu.Unlock()
		if changed {
			return
		}
		select {
		case <-next:
		case <-timer.C:
			return
		case <-a.done:
			return
		case <-r.Context().Done():
			return
		}
	}
}

func frameTag(hash uint64) string { return "\"j" + strconv.FormatUint(hash, 10) + "\"" }

// frameAge is how old the current picture is, in milliseconds.
func (a *Agent) frameAge() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.frameAt.IsZero() {
		return "0"
	}
	return strconv.FormatInt(time.Since(a.frameAt).Milliseconds(), 10)
}
