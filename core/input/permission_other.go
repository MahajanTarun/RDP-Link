//go:build cgo && !darwin

package input

import (
	"os"
	"runtime"
)

// PermissionError reports why input cannot be injected. Linux and Windows do
// not gate injection behind a user-granted permission, but a Linux host
// without an X11 display has nothing to inject into.
func PermissionError() error {
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" {
		return ErrNoDisplay
	}
	return nil
}

func ensurePermission() error { return PermissionError() }
