package host

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func guess(a *Agent, pw string) int {
	r := httptest.NewRequest("GET", "/info", nil)
	r.RemoteAddr = "10.1.1.1:5000"
	if pw != "" {
		r.Header.Set("X-Office-Password", pw)
	}
	w := httptest.NewRecorder()
	if a.auth(w, r) {
		return http.StatusOK
	}
	return w.Code
}

func throttleAgent() *Agent {
	return &Agent{Password: "right", fails: map[string]*failEntry{}}
}

func TestCorrectPasswordIsRefusedAfterTooManyGuesses(t *testing.T) {
	a := throttleAgent()
	for i := 0; i < authMaxFails; i++ {
		if c := guess(a, "wrong"); c != http.StatusUnauthorized {
			t.Fatalf("guess %d: got %d", i, c)
		}
	}
	if c := guess(a, "right"); c != http.StatusTooManyRequests {
		t.Fatalf("header: got %d", c)
	}
	r := httptest.NewRequest("POST", "/session", strings.NewReader(`{"password":"right"}`))
	r.RemoteAddr = "10.1.1.1:5000"
	w := httptest.NewRecorder()
	a.handleSession(w, r)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("session: got %d", w.Code)
	}
}

func TestCorrectPasswordAndEmptyRequestsSpendNothing(t *testing.T) {
	a := throttleAgent()
	for i := 0; i < authMaxFails*2; i++ {
		if c := guess(a, "right"); c != http.StatusOK {
			t.Fatalf("got %d", c)
		}
		if c := guess(a, ""); c != http.StatusUnauthorized {
			t.Fatalf("got %d", c)
		}
	}
}

func TestParallelGuessesStayWithinTheLimit(t *testing.T) {
	a := throttleAgent()
	var tried int32
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if guess(a, "wrong") == http.StatusUnauthorized {
				atomic.AddInt32(&tried, 1)
			}
		}()
	}
	wg.Wait()
	if tried != authMaxFails {
		t.Fatalf("%d guesses were compared, want %d", tried, authMaxFails)
	}
}
