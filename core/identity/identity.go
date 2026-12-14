// Package identity manages the device Ed25519 keypair and the derived
// 9-digit Peer ID ("XXX XXX XXX") used for AnyDesk-style addressing.
package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Identity is the persisted device identity.
type Identity struct {
	PrivateKey ed25519.PrivateKey `json:"-"`
	PublicKey  ed25519.PublicKey  `json:"-"`
	PeerID     string             `json:"peerId"`
	Alias      string             `json:"alias"`
	// raw persisted form
	PrivateB64 string `json:"privateKey"` // #nosec G117 -- persisted with 0600 perms
	PublicB64  string `json:"publicKey"`
}

// DefaultPath returns the OS-appropriate identity file location.
func DefaultPath() string {
	home, _ := os.UserHomeDir()
	base := filepath.Join(home, ".config", "office-rdp")
	if _, err := os.Stat(filepath.Join(home, "Library", "Application Support")); err == nil {
		base = filepath.Join(home, "Library", "Application Support", "Office RDP") // keep the legacy path so identities survive the rename
	}
	return filepath.Join(base, "identity.json")
}

// LoadOrCreate loads an existing identity or creates a new one.
func LoadOrCreate(path, alias string) (*Identity, error) {
	if path == "" {
		path = DefaultPath()
	}
	// #nosec G304 -- path is the app's own identity file, not remote input.
	data, readErr := os.ReadFile(path)
	if readErr == nil {
		var id Identity
		if err := json.Unmarshal(data, &id); err == nil {
			if id.PrivateB64 != "" {
				priv, err := base64.StdEncoding.DecodeString(id.PrivateB64)
				if err == nil && len(priv) == ed25519.PrivateKeySize {
					id.PrivateKey = ed25519.PrivateKey(priv)
					// The public key is derived, never trusted from the
					// file: a mismatched pair would sign with one key and
					// advertise another.
					id.PublicKey = id.PrivateKey.Public().(ed25519.PublicKey)
					id.PublicB64 = base64.StdEncoding.EncodeToString(id.PublicKey)
					if id.PeerID == "" {
						id.PeerID = DerivePeerID(id.PublicKey)
					}
					if alias != "" {
						id.Alias = alias
					}
					return &id, nil
				}
			}
		}
	}
	// An identity file that exists but cannot be used is kept aside rather
	// than overwritten: a new key means a new peer ID, and the old file may
	// still be recoverable by hand.
	// A file that was missing a moment ago is not damaged: another copy of the
	// app may have just made it.
	if len(data) > 0 || (readErr != nil && !errors.Is(readErr, os.ErrNotExist)) {
		_ = os.Rename(path, fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix()))
	}
	// create new
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	id := &Identity{
		PrivateKey: priv,
		PublicKey:  pub,
		PrivateB64: base64.StdEncoding.EncodeToString(priv),
		PublicB64:  base64.StdEncoding.EncodeToString(pub),
		PeerID:     DerivePeerID(pub),
		Alias:      alias,
	}
	if alias == "" {
		hn, _ := os.Hostname()
		id.Alias = sanitizeAlias(hn)
	}
	err = id.save(path, true)
	if errors.Is(err, os.ErrExist) {
		// Another copy started at the same moment and was first: the device
		// must have one ID, so use that one.
		return LoadOrCreate(path, alias)
	}
	if err != nil {
		return nil, err
	}
	return id, nil
}

// DerivePeerID derives a 9-digit numeric ID from the public key fingerprint.
func DerivePeerID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	// take first 4 bytes as uint32, mod 1e9, zero-pad to 9 digits
	n := uint32(sum[0])<<24 | uint32(sum[1])<<16 | uint32(sum[2])<<8 | uint32(sum[3])
	v := n % 1_000_000_000
	return fmt.Sprintf("%09d", v)
}

// Formatted returns "XXX XXX XXX".
func (id *Identity) Formatted() string {
	s := id.PeerID
	if len(s) != 9 {
		return s
	}
	return s[0:3] + " " + s[3:6] + " " + s[6:9]
}

// Fingerprint returns hex SHA256 of public key (first 16 hex).
func (id *Identity) Fingerprint() string {
	sum := sha256.Sum256(id.PublicKey)
	return hex.EncodeToString(sum[:])[:16]
}

// Save persists identity to path with 0600 perms.
func (id *Identity) Save(path string) error {
	return id.save(path, false)
}

// save writes the file in one step. With onlyNew it reports os.ErrExist
// instead of replacing a file that is already there.
func (id *Identity) save(path string, onlyNew bool) error {
	if path == "" {
		path = DefaultPath()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(id, "", "  ") // #nosec G117 -- persisted with 0600 perms
	if err != nil {
		return err
	}
	// CreateTemp gives the file mode 0600 and a name of its own.
	f, err := os.CreateTemp(filepath.Dir(path), "identity-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if onlyNew {
		// A hard link never replaces a file. Where the file system has no
		// links, fall through to the rename.
		err := os.Link(tmp, path)
		if err == nil || errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return os.Rename(tmp, path)
}

func sanitizeAlias(hn string) string {
	hn = strings.TrimSpace(hn)
	hn = strings.ToLower(hn)
	// keep alphanumerics and hyphens
	var b strings.Builder
	for _, r := range hn {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.String() == "" {
		return "office-host"
	}
	return b.String()
}

// PublicKeyHex helper.
func PublicKeyHex(pub ed25519.PublicKey) string {
	return hex.EncodeToString(pub)
}
