package input

import "errors"

// ErrPermissionDenied is returned when the operating system has not granted
// the permission needed to inject input (macOS Accessibility, for example).
var ErrPermissionDenied = errors.New("accessibility permission required")

// ErrNoDisplay is returned when there is no display server to inject input
// into (a Linux host started without an X11 session, for example).
var ErrNoDisplay = errors.New("no X11 display available (DISPLAY is not set)")

// ErrBadEvent is returned for an input event the host does not understand.
// It is the guest's mistake, not a host failure.
var ErrBadEvent = errors.New("unknown input event")
