#!/usr/bin/env bash
# Create a self-signed code-signing certificate, "Remote Setu Dev", in the login
# keychain. Run once per Mac. Local builds signed with it keep one identity
# across rebuilds, so macOS privacy grants survive.
#
# This is for development machines only. Releases need a Developer ID
# (set CODESIGN_IDENTITY); a self-signed app does not pass Gatekeeper on
# other Macs.
set -euo pipefail
NAME="${RDPLINK_DEV_IDENTITY:-Remote Setu Dev}"
KEYCHAIN="${KEYCHAIN:-$HOME/Library/Keychains/login.keychain-db}"
OPENSSL=/usr/bin/openssl        # system LibreSSL: its PKCS#12 output imports cleanly

if /usr/bin/security find-identity -p codesigning | grep -q "\"$NAME\""; then
  echo "Identity \"$NAME\" already exists; nothing to do."
  exit 0
fi

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
cat > "$WORK/cert.cnf" <<CNF
[req]
distinguished_name = dn
x509_extensions = ext
prompt = no
[dn]
CN = $NAME
[ext]
basicConstraints = critical,CA:false
keyUsage = critical,digitalSignature
extendedKeyUsage = critical,codeSigning
CNF

"$OPENSSL" req -x509 -newkey rsa:2048 -nodes -days 3650 \
  -config "$WORK/cert.cnf" -keyout "$WORK/key.pem" -out "$WORK/cert.pem" 2>/dev/null
# The password only protects the temporary file, which is deleted on exit.
PASS="$("$OPENSSL" rand -hex 16)"
"$OPENSSL" pkcs12 -export -name "$NAME" -inkey "$WORK/key.pem" \
  -in "$WORK/cert.pem" -out "$WORK/dev.p12" -passout "pass:$PASS"
/usr/bin/security import "$WORK/dev.p12" -k "$KEYCHAIN" -P "$PASS" \
  -T /usr/bin/codesign

echo "Created signing identity \"$NAME\"."
echo "The first build asks for keychain access: choose Always Allow."
