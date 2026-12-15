#!/usr/bin/env bash
# Build a double-click .pkg that installs Remote Setu and runs the postinstall
# automation (firewall + login service). Privacy permissions are handled by the
# in-app Setup assistant, because macOS forbids pre-granting them.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DIST="$ROOT/dist/macos"
APP="$DIST/Remote Setu.app"
PKG="$DIST/RDPLink-installer.pkg"
STAGE="${PKG_STAGE:-$HOME/.cache/rdplink-pkg}"

[[ -d "$APP" ]] || { echo "error: build the app first (packaging/build-macos.sh)" >&2; exit 1; }

rm -rf "$STAGE"
mkdir -p "$STAGE/Applications"
cp -R "$APP" "$STAGE/Applications/"

# Pin the bundle to /Applications. A relocatable bundle makes Installer update
# whatever other copy of the app it finds (for example in ~/Applications), and
# the postinstall script then configures nothing.
COMPONENTS="$STAGE.components.plist"
pkgbuild --analyze --root "$STAGE" "$COMPONENTS" >/dev/null
# Older pkgbuild versions write the key (as true); newer ones omit it.
/usr/libexec/PlistBuddy -c "Set :0:BundleIsRelocatable false" "$COMPONENTS" 2>/dev/null \
  || /usr/libexec/PlistBuddy -c "Add :0:BundleIsRelocatable bool false" "$COMPONENTS"

VERSION="$(/usr/libexec/PlistBuddy -c "Print :CFBundleShortVersionString" \
  "$APP/Contents/Info.plist" 2>/dev/null || echo 0.3.1)"

pkgbuild --root "$STAGE" \
  --component-plist "$COMPONENTS" \
  --identifier io.github.mahajantarun.rdplink \
  --version "$VERSION" \
  --scripts "$ROOT/packaging/macos/scripts" \
  --install-location / \
  "$PKG"
rm -f "$COMPONENTS"

# A package is signed with a "Developer ID Installer" certificate, which is a
# different one from the "Developer ID Application" certificate used for the app.
if [[ -n "${INSTALLER_IDENTITY:-}" ]]; then
  productsign --sign "$INSTALLER_IDENTITY" "$PKG" "$PKG.signed"
  mv "$PKG.signed" "$PKG"
elif [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
  echo "note: set INSTALLER_IDENTITY (Developer ID Installer) to sign the package; left unsigned." >&2
fi

echo "Built: $PKG"
