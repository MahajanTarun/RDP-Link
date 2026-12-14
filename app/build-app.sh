#!/bin/zsh
# Build "Remote Setu.app" from source (macOS).
# No Xcode required — PyInstaller ad-hoc signs the bundle.
#
#   ./build-app.sh             build + install to ~/Applications + launch
#   ./build-app.sh --no-open   build + install, don't launch
set -euo pipefail
ROOT="$(cd "$(dirname "$0")" && pwd)"
cd "$ROOT"

PY="${PYTHON:-}"
if [[ -z "$PY" ]]; then
  for candidate in python3 /Library/Frameworks/Python.framework/Versions/3.14/bin/python3 /opt/homebrew/bin/python3; do
    if command -v "$candidate" >/dev/null 2>&1 \
       && "$candidate" -c "import tkinter, PyInstaller" >/dev/null 2>&1; then
      PY="$candidate"
      break
    fi
  done
fi
PY="${PY:-python3}"
NO_OPEN=0
[[ "${1:-}" == "--no-open" ]] && NO_OPEN=1

echo "==> Checking Python + Tkinter"
"$PY" - <<'EOF'
import sys, tkinter
print(f"Python {sys.version.split()[0]}, Tk {tkinter.TkVersion}")
EOF

echo "==> Building app bundle with PyInstaller"
rm -rf build dist
"$PY" -m PyInstaller --noconfirm --clean "Remote Setu.spec"

APP="dist/Remote Setu.app"
if [[ ! -x "$APP/Contents/MacOS/Remote Setu" ]]; then
  echo "error: PyInstaller did not produce $APP" >&2
  exit 1
fi
chmod +x "$APP/Contents/MacOS/Remote Setu"

# PyInstaller signs ad-hoc, which gives every build a new identity: macOS
# then stops honouring camera/microphone/screen grants made to the previous
# build while System Settings still shows them on. Re-sign with a stable
# identity when one is available (packaging/macos/make-dev-cert.sh).
source "$ROOT/../packaging/macos/signing.sh"
IDENTITY="$(rdplink_sign_identity)"
if [[ "$IDENTITY" != "-" ]]; then
  echo "==> Signing with: $IDENTITY"
  /usr/bin/codesign --force --deep --sign "$IDENTITY" "$APP"
else
  rdplink_adhoc_warning
fi
echo "Built: $ROOT/$APP"

# --no-open only skips launching. CI sets RDPLINK_NO_INSTALL=1 to skip the copy.
if [[ "${RDPLINK_NO_INSTALL:-0}" != "1" ]]; then
  mkdir -p "$HOME/Applications"
  rm -rf "$HOME/Applications/Remote Setu.app"
  cp -R "$APP" "$HOME/Applications/"
  if [[ "$NO_OPEN" == "0" ]]; then
    open "$HOME/Applications/Remote Setu.app"
  fi
fi
