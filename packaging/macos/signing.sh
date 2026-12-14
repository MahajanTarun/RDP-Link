# Shared code-signing identity lookup for the macOS build scripts.
# Source this file; it works in bash and zsh.
#
# Order: $CODESIGN_IDENTITY (Developer ID, for releases), then a local
# "Remote Setu Dev" certificate (packaging/macos/make-dev-cert.sh), then ad-hoc.
#
# Why it matters: macOS stores each privacy grant (camera, microphone, screen
# recording, accessibility) together with the app's signing requirement. An
# ad-hoc signature has no stable requirement, only the hash of that one build,
# so every rebuild looks like a different app and the grants stop matching.

RDPLINK_DEV_IDENTITY="${RDPLINK_DEV_IDENTITY:-Remote Setu Dev}"

rdplink_sign_identity() {
  if [ -n "${CODESIGN_IDENTITY:-}" ]; then
    printf '%s\n' "$CODESIGN_IDENTITY"
    return 0
  fi
  # No -v: a self-signed certificate is listed as untrusted but still signs.
  if /usr/bin/security find-identity -p codesigning 2>/dev/null \
      | grep -q "\"$RDPLINK_DEV_IDENTITY\""; then
    printf '%s\n' "$RDPLINK_DEV_IDENTITY"
    return 0
  fi
  printf '%s\n' "-"
}

rdplink_adhoc_warning() {
  cat >&2 <<'MSG'
warning: signing ad-hoc. macOS will ask for camera, microphone and screen
         permissions again after every rebuild. Run
         packaging/macos/make-dev-cert.sh once to create a stable local
         signing identity, or set CODESIGN_IDENTITY.
MSG
}
