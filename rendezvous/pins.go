package rendezvous

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Key pins on disk.
//
// A peer ID is the hash of a public key, shortened to nine digits so that a
// person can type it. Nine digits can be searched, so the relay remembers the
// first key it saw for each ID and refuses any other. Kept in memory only,
// that memory is lost on restart and the first caller to claim an ID wins.
// The state file closes that window.

type pinRecord struct {
	Key  string `json:"key"`
	Used int64  `json:"used"`
}

type pinState struct {
	Version int                  `json:"version"`
	Pins    map[string]pinRecord `json:"pins"`
}

// loadPins reads the state file, if one is configured and exists.
func (s *Server) loadPins() error {
	if s.stateFile == "" {
		return nil
	}
	data, err := os.ReadFile(s.stateFile) // #nosec G304 -- operator-supplied state file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("state file: %w", err)
	}
	var state pinState
	if err := json.Unmarshal(data, &state); err != nil {
		// Starting with an empty table would silently drop every pin.
		return fmt.Errorf("state file %s is damaged: %w", s.stateFile, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, rec := range state.Pins {
		key, err := base64.StdEncoding.DecodeString(rec.Key)
		if err != nil || len(key) != ed25519.PublicKeySize {
			continue
		}
		s.peerKeys[id] = ed25519.PublicKey(key)
		s.peerKeyUsed[id] = time.Unix(rec.Used, 0)
	}
	return nil
}

// savePins writes the pins atomically when they changed.
func (s *Server) savePins() error {
	if s.stateFile == "" {
		return nil
	}
	s.mu.Lock()
	if !s.pinsDirty {
		s.mu.Unlock()
		return nil
	}
	state := pinState{Version: 1, Pins: make(map[string]pinRecord, len(s.peerKeys))}
	for id, key := range s.peerKeys {
		state.Pins[id] = pinRecord{
			Key:  base64.StdEncoding.EncodeToString(key),
			Used: s.peerKeyUsed[id].Unix(),
		}
	}
	s.pinsDirty = false
	s.mu.Unlock()

	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.stateFile), 0o700); err != nil {
		return err
	}
	tmp := s.stateFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil { // #nosec G306
		return err
	}
	return os.Rename(tmp, s.stateFile)
}

// savePinsLoop persists changes shortly after they happen.
func (s *Server) savePinsLoop() {
	for range time.Tick(5 * time.Second) {
		if err := s.savePins(); err != nil {
			fmt.Println("state file:", err)
			s.mu.Lock()
			s.pinsDirty = true
			s.mu.Unlock()
		}
	}
}
