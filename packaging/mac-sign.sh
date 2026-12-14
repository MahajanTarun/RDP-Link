#!/usr/bin/env bash
# macOS packaging sign + (optional) notarize
# Usage:
#
#   APPLE_ID="..." APPLE_APP_SPECIFIC_PASSWORD="..." APPLE_TEAM_ID="..." packaging/mac-sign.sh
#
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DIST="$ROOT/dist/macos"
[[ -d "$DIST/Remote Setu.app" ]] || { echo "run packaging/build-macos.sh first" >&2; exit 1; }

# Re-sign with the same identity build-macos.sh uses. This used to force an
# ad-hoc signature, which replaced a Developer ID signature and reset every
# privacy grant.
# shellcheck source=/dev/null
source "$ROOT/packaging/macos/signing.sh"
IDENTITY="$(rdplink_sign_identity)"
SIGN_OPTS=(--force --deep --sign "$IDENTITY")
if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
  SIGN_OPTS+=(--options runtime --timestamp)
fi
[[ "$IDENTITY" == "-" ]] && rdplink_adhoc_warning
/usr/bin/codesign "${SIGN_OPTS[@]}" "$DIST/Remote Setu.app"

# Optional Apple notarization
# Prefer credentials stored in the Keychain
#   xcrun notarytool store-credentials <profile> --apple-id … --team-id …
# and named in NOTARY_KEYCHAIN_PROFILE: the app-specific password then never
# appears on a command line, where other local users can read it.
notary_submit() {
  if [[ -n "${NOTARY_KEYCHAIN_PROFILE:-}" ]]; then
    xcrun notarytool submit "$1" --keychain-profile "$NOTARY_KEYCHAIN_PROFILE" --wait
  else
    xcrun notarytool submit "$1" --apple-id "$APPLE_ID" \
      --password "$APPLE_APP_SPECIFIC_PASSWORD" --team-id "$APPLE_TEAM_ID" --wait
  fi
}
if [[ -n "${NOTARY_KEYCHAIN_PROFILE:-}" ]] || [[ -n "${APPLE_ID:-}" && -n "${APPLE_APP_SPECIFIC_PASSWORD:-}" && -n "${APPLE_TEAM_ID:-}" ]]; then
  ZIP="$DIST/RDPLink-macos-notarize.zip"
  (cd "$DIST" && zip -r "$ZIP" "Remote Setu.app" >/dev/null)
  echo "Submitting to Apple notary..."
  notary_submit "$ZIP"
  echo "Stapling..."
  xcrun stapler staple "$DIST/Remote Setu.app"
  echo "Notarized."
else
  echo "No APPLE_ID/APPLE_APP_SPECIFIC_PASSWORD/APPLE_TEAM_ID set — skipped notarization."
fi
