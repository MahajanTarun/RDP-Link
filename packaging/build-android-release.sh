#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../android"
export ANDROID_SDK_ROOT="${ANDROID_SDK_ROOT:-$HOME/Library/Android/sdk}"
# Load the release keystore credentials stored by the developer (or CI).
# Exporting them matters: Gradle only sees exported environment variables.
if [[ -f "$HOME/.config/officerdp/android-signing.env" ]]; then
  set -a
  # shellcheck source=/dev/null
  source "$HOME/.config/officerdp/android-signing.env"
  set +a
fi
# A release must be signed with the real key. Without it Gradle would produce
# an unsigned (or, with the CI opt-in, debug-signed) build that users can never
# upgrade from.
if [[ -z "${OFFICERDP_KEYSTORE_PASSWORD:-}" ]]; then
  echo "error: OFFICERDP_KEYSTORE_PASSWORD is not set - refusing to cut an unsigned release." >&2
  echo "       Put the signing variables in ~/.config/officerdp/android-signing.env" >&2
  exit 1
fi
unset OFFICERDP_ALLOW_DEBUG_SIGNING
echo "==> bundleRelease"
gradle bundleRelease
echo "==> assembleRelease"
gradle assembleRelease
echo "Artifacts:"
ls -lh app/build/outputs/apk/release app/build/outputs/bundle/release
