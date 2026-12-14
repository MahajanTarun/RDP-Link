package identity

import (
	"path/filepath"
	"sync"
	"testing"
)

func TestCopiesStartedTogetherShareOneID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config", "identity.json")
	const copies = 16
	ids := make([]string, copies)
	var wg sync.WaitGroup
	for i := range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := LoadOrCreate(path, "desk")
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = id.PeerID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("different IDs: %v", ids)
		}
	}
}
