# Android host hardening notes

## Foreground service behaviour
- The host runs as a foreground service with `mediaProjection` type.
- Notification is ongoing/auto-cancel disabled.
- `onDestroy` releases the virtual display, closes the image reader, stops projection and HTTP server.

## Battery & Doze notes
- Keep the screen on while hosting (recommended) because screen capture stops when the display is off.
- Recent Android versions end screen sharing when the phone locks (seen on Android 16, Galaxy S23 FE). The user has to start it again after unlocking, so set a long screen timeout.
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
- Connections from other devices are encrypted with a certificate made in the
  phone's key store. Plain requests are redirected or refused. The host proof in
  [`SECURITY.md`](SECURITY.md) works here too.
- There are no sign-in codes on the phone yet.
- A refused request closes its connection if part of its body was not read.
  Otherwise the leftover bytes would be taken for the next request on the
  relay's shared connection.
- Screen capture is released on the capture thread, so stopping cannot free a
  picture that is still being copied.
