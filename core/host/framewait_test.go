package host

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestWaitingRequestGetsTheNextFrameAtOnce(t *testing.T) {
	a := New("123", "host", "secret", 0)
	a.frameJPG, a.frameHash = []byte("one"), 1
	r := httptest.NewRequest("GET", "/frame.jpg?wait=1", nil)
	r.Header.Set("If-None-Match", frameTag(1))
	go func() {
		time.Sleep(60 * time.Millisecond)
		a.mu.Lock()
		a.frameJPG, a.frameHash = []byte("two"), 2
		a.announceFrameLocked()
		a.mu.Unlock()
	}()
	start := time.Now()
	a.awaitFrame(r)
	if took := time.Since(start); took < 40*time.Millisecond || took > 400*time.Millisecond {
		t.Fatalf("waited %v", took)
	}
	// Without wait, or with an old picture, the answer is immediate.
	start = time.Now()
	a.awaitFrame(r)
	a.awaitFrame(httptest.NewRequest("GET", "/frame.jpg", nil))
	if time.Since(start) > 40*time.Millisecond {
		t.Fatal("an answer that was ready was delayed")
	}
	// An unchanged picture is answered after the limit.
	r.Header.Set("If-None-Match", frameTag(2))
	start = time.Now()
	a.awaitFrame(r)
	if time.Since(start) < maxFrameWait/2 {
		t.Fatal("did not wait")
	}
}
