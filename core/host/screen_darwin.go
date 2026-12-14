//go:build cgo && darwin

package host

/*
#cgo LDFLAGS: -framework CoreGraphics
#include <CoreGraphics/CoreGraphics.h>
*/
import "C"

// ScreenAllowed reports whether macOS lets this process record the screen.
// Without it macOS returns a blank desktop instead of an error.
func ScreenAllowed() bool { return bool(C.CGPreflightScreenCaptureAccess()) }

// RequestScreen asks macOS to show its Screen Recording prompt.
func RequestScreen() bool { return bool(C.CGRequestScreenCaptureAccess()) }
