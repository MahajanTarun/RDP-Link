#!/usr/bin/env bash
# Copy the finished packages into releases/ and refresh every checksum.
# Run after the packaging scripts; see docs/RELEASING.md.
set -euo pipefail
cd "$(dirname "$0")/.."
apk=android/app/build/outputs
for f in dist/macos/RDPLink-macos.dmg dist/macos/RDPLink-installer.pkg \
         dist/windows/RDPLink-setup.exe dist/linux/rdplink-linux.tar.gz \
         dist/linux/rdplink-linux-amd64.deb dist/linux/rdplink-linux-arm64.deb \
         LICENSE THIRD_PARTY_NOTICES.md; do
  cp "$f" releases/
done
cp "$apk/apk/release/app-release.apk" releases/RDPLink-android-release.apk
cp "$apk/bundle/release/app-release.aab" releases/RDPLink-android-release.aab
cd releases
shasum -a 256 LICENSE RDPLink-* THIRD_PARTY_NOTICES.md rdplink-* > SHA256SUMS
cd ..
python3 - <<'PY'
import re
sums = open('releases/SHA256SUMS').read()
s = open('README.md').read()
s, n = re.subn(r'(```text\n)(?:[0-9a-f]{64}  .*\n)+(```)', lambda m: m[1] + sums + m[2], s)
assert n == 1, 'checksum block not found in README.md'
open('README.md', 'w').write(s)
PY
ls -lh releases | awk 'NR>1{print $5, $9}'
