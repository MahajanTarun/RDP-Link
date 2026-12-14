#!/usr/bin/env bash
# Optional Apple notarization helper for Remote Setu macOS artifacts.
# Usage:
#   packaging/mac-notarize.sh dist/macos/RDPLink-macos.dmg
#
# Required env:
#   APPLE_ID, APPLE_APP_SPECIFIC_PASSWORD, APPLE_TEAM_ID
set -euo pipefail
FILE="${1:-}"
[[ -n "$FILE" && -f "$FILE" ]] || { echo "usage: $0 <path/to/RDPLink-macos.dmg>"; exit 2; }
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
if [[ -z "${NOTARY_KEYCHAIN_PROFILE:-}" ]]; then
  : "${APPLE_ID:?APPLE_ID required (or set NOTARY_KEYCHAIN_PROFILE)}"
  : "${APPLE_APP_SPECIFIC_PASSWORD:?APPLE_APP_SPECIFIC_PASSWORD required}"
  : "${APPLE_TEAM_ID:?APPLE_TEAM_ID required}"
fi
notary_submit "$FILE"
xcrun stapler staple "$FILE"
echo "Notarized: $FILE"
