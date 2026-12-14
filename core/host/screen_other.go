//go:build !(cgo && darwin)

package host

// ScreenAllowed is true where the OS has no screen recording permission.
func ScreenAllowed() bool { return true }

// RequestScreen has nothing to ask for on these platforms.
func RequestScreen() bool { return true }
