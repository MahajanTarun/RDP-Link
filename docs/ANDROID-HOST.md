# Android host hardening notes

## Foreground service behaviour
- The host runs as a foreground service with `mediaProjection` type.
- Notification is ongoing/auto-cancel disabled.
- `onDestroy` releases the virtual display, closes the image reader, stops projection and HTTP server.

## Battery & Doze notes
- Keep the screen on while hosting (recommended) because screen capture stops when the display is off.
- Do not rely on background work while device is locked.
- If OEM battery saver kills the host service, re-add the device to app battery whitelist.

## Input injection
- Taps, drags, scrolling, keys and text are sent through the accessibility
  service (`InputAccessibilityService`). The user must turn it on.
- If it is off, viewers can see the screen but cannot control it, and `/info`
  reports `"input": false`.

## Security
- Every endpoint that shows or changes anything requires the access password.
  Browsers log in with a single-use challenge (`/session/challenge`), so the
  password is not sent.
- Wrong passwords are throttled per visitor, and cross-origin requests are
  refused.
- The phone serves plain HTTP on the local network. Use a relay with HTTPS when
  the network is not trusted.
- A refused request closes its connection if part of its body was not read.
  Otherwise the leftover bytes would be taken for the next request on the
  relay's shared connection.
- Screen capture is released on the capture thread, so stopping cannot free a
  picture that is still being copied.
