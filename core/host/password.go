package host

import (
	"crypto/subtle"
	"strings"
)

const passwordAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// canonicalPassword lets people type a generated password (XXXX-XXXX-XXXX)
// without the dashes and in either case. Other passwords are left unchanged.
func canonicalPassword(p string) string {
	bare := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(p))
	if len(bare) != 12 {
		return p
	}
	for _, r := range bare {
		if !strings.ContainsRune(passwordAlphabet, r) {
			return p
		}
	}
	return bare[:4] + "-" + bare[4:8] + "-" + bare[8:]
}

func (a *Agent) passwordMatches(supplied string) bool {
	return subtle.ConstantTimeCompare([]byte(canonicalPassword(supplied)),
		[]byte(canonicalPassword(a.Password))) == 1
}
