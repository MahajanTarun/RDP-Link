package host

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- RFC 6238; authenticator apps expect SHA-1
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Two-factor login with the six-digit codes of an authenticator app (RFC 6238).
//
// The secret lives in a private file next to the host password. The file is
// read at every login, so turning it on or off needs no restart. To recover
// from a lost phone, turn it off at the computer itself.

const (
	codeStep = 30 // seconds
	// maxWrongCodes wrong codes are allowed in codeWindow, for everybody
	// together: whoever gets this far knows the password already.
	maxWrongCodes = 10
	codeWindow    = 10 * time.Minute
)

var (
	base32NoPad        = base32.StdEncoding.WithPadding(base32.NoPadding)
	errCodeNeeded      = errors.New("code needed")
	errCodeWrong       = errors.New("wrong code")
	errTooManyCodes    = errors.New("too many wrong codes")
	errTwoFactorBroken = errors.New("the two-factor file cannot be read")
)

type twoFactorFile struct {
	Secret string `json:"secret"`
}

// NewTwoFactorSecret returns a fresh secret and the link authenticator apps read.
func NewTwoFactorSecret(account string) (secret, link string, err error) {
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	secret = base32NoPad.EncodeToString(raw)
	return secret, TwoFactorLink(secret, account), nil
}

// TwoFactorLink is the otpauth:// link for a secret.
func TwoFactorLink(secret, account string) string {
	return "otpauth://totp/" + url.PathEscape("Remote Setu:"+account) +
		"?secret=" + secret + "&issuer=Remote%20Setu"
}

func codeAt(key []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step)) // #nosec G115 -- time since 1970
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	at := sum[len(sum)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[at:])&0x7fffffff)%1_000_000)
}

// matchCode returns the time step a code belongs to. One step either way is
// accepted, because phone and computer clocks differ a little.
func matchCode(secret, code string, now time.Time) (int64, bool) {
	key, err := base32NoPad.DecodeString(secret)
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if err != nil || len(key) < 10 || len(code) != 6 {
		return 0, false
	}
	var found int64
	ok := 0
	for step := now.Unix()/codeStep - 1; step <= now.Unix()/codeStep+1; step++ {
		if subtle.ConstantTimeCompare([]byte(codeAt(key, step)), []byte(code)) == 1 {
			found, ok = step, 1
		}
	}
	return found, ok == 1
}

// TwoFactorOn reports whether path holds a secret.
func TwoFactorOn(path string) bool {
	_, err := os.Stat(path)
	return path != "" && err == nil
}

// EnableTwoFactor stores a secret once a code proves that the phone has it.
func EnableTwoFactor(path, secret, code string) error {
	if _, ok := matchCode(secret, code, time.Now()); !ok {
		return errCodeWrong
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(twoFactorFile{Secret: secret}) // #nosec G117 -- persisted with 0600 perms
	if err != nil {
		return err
	}
	temp := path + ".tmp"
	if err := os.WriteFile(temp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

// DisableTwoFactor removes the secret.
func DisableTwoFactor(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// twoFactorSecret returns "" when two-factor login is off. A file that exists
// but cannot be used is an error, so a damaged file never opens the door.
func (a *Agent) twoFactorSecret() (string, error) {
	if a.TwoFactorFile == "" {
		return "", nil
	}
	data, err := os.ReadFile(a.TwoFactorFile)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	var file twoFactorFile
	if err != nil || json.Unmarshal(data, &file) != nil || len(file.Secret) < 16 {
		return "", errTwoFactorBroken
	}
	return file.Secret, nil
}

// checkCode is the second step of a login; the password was right already.
// Programs of this user can read the secret file and answer the login nonce
// with it (proof) instead of using up a code.
func (a *Agent) checkCode(code, nonce, proof string) error {
	secret, err := a.twoFactorSecret()
	if err != nil || secret == "" {
		return err
	}
	if nonce != "" && proof != "" &&
		subtle.ConstantTimeCompare([]byte(proof), []byte(loginProof(secret, nonce))) == 1 {
		return nil
	}
	if code == "" {
		return errCodeNeeded
	}
	now := time.Now()
	a.codeMu.Lock()
	defer a.codeMu.Unlock()
	if now.Sub(a.codeFirstWrong) > codeWindow {
		a.codeWrong = 0
	}
	if a.codeWrong >= maxWrongCodes {
		return errTooManyCodes
	}
	step, ok := matchCode(secret, code, now)
	if ok && step > a.codeLastStep { // a code works once
		a.codeLastStep = step
		return nil
	}
	if a.codeWrong == 0 {
		a.codeFirstWrong = now
	}
	a.codeWrong++
	return errCodeWrong
}
