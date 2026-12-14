#!/usr/bin/env bash
# Build Linux artifacts for both arm64 and amd64.
#
# On Apple Silicon, amd64 must be built in an x86-capable environment. A
# Colima profile with Rosetta binfmt works well:
#
#   colima start -p x86 --arch aarch64 --vm-type vz --vz-rosetta
#
# The script picks it up automatically when it exists. Plain qemu emulation is
# known to crash the Go toolchain, so it is not used.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# Build caches and temp files live in .build/ (SSD, git-ignored).
# shellcheck source=/dev/null
source "$ROOT/packaging/env.sh"
DIST="$ROOT/dist/linux"
mkdir -p "$DIST/bin"

# Optional per-arch Docker contexts (Colima profiles).
CTX_ARM64="${CTX_ARM64:-}"
CTX_AMD64="${CTX_AMD64:-colima-x86}"

# Starting the x86 Colima profile switches the current Docker context, which
# would otherwise run the arm64 build under emulation. Prefer the native
# Colima profile when it exists.
if [[ -z "$CTX_ARM64" ]] && docker context inspect colima >/dev/null 2>&1; then
  CTX_ARM64=colima
fi

docker_for() {
  local arch="$1"; shift
  local ctx=""
  case "$arch" in
    arm64) ctx="$CTX_ARM64" ;;
    amd64) ctx="$CTX_AMD64" ;;
  esac
  if [[ -n "$ctx" ]] && docker context inspect "$ctx" >/dev/null 2>&1; then
    docker --context "$ctx" "$@"
  else
    docker "$@"
  fi
}

build_arch() {
  local arch="$1" platform="$2" suffix="$3"
  local image="officerdp-linux-builder-${arch}"
  echo "==> Building ${arch} (${platform})"
  docker_for "$arch" build --platform "$platform" \
    --build-arg "DEBIAN_MIRROR=${DEBIAN_MIRROR:-}" \
    -f "$ROOT/packaging/Dockerfile.linux" -t "$image" "$ROOT" >/dev/null
  local cid
  cid=$(docker_for "$arch" create --platform "$platform" "$image")
  docker_for "$arch" cp "$cid:/src/dist/office-rdp-linux" "$DIST/bin/office-rdp-linux-${suffix}"
  docker_for "$arch" cp "$cid:/src/dist/office-rdp-rendezvous-linux" "$DIST/bin/office-rdp-rendezvous-linux-${suffix}"
  docker_for "$arch" cp "$cid:/src/app/dist/rdp-link" "$DIST/bin/rdp-link-${suffix}"
  docker_for "$arch" rm "$cid" >/dev/null
}

build_arch arm64 linux/arm64 arm64
build_arch amd64 linux/amd64 amd64

# Native aliases for the host architecture.
# The tarball serves both architectures, so the un-suffixed names are small
# launchers that pick the binary matching the machine they run on. (Copying
# the build machine's architecture here shipped ARM64 binaries to x86_64.)
write_launcher() {
  local out="$1" dir="$2" stem="$3"
  cat > "$out" <<LAUNCHER
#!/bin/sh
here="\$(cd "\$(dirname "\$0")" && pwd)"
case "\$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "Remote Setu: unsupported architecture \$(uname -m)" >&2; exit 1 ;;
esac
exec "\$here/${dir}${stem}-\$arch" "\$@"
LAUNCHER
  chmod +x "$out"
}
chmod +x "$DIST/bin/"*
write_launcher "$DIST/bin/office-rdp-linux" "" office-rdp-linux
write_launcher "$DIST/bin/office-rdp-rendezvous-linux" "" office-rdp-rendezvous-linux
write_launcher "$DIST/rdp-link" "bin/" rdp-link

echo "==> Package tarball"
cp "$ROOT/LICENSE" "$DIST/LICENSE"
cp "$ROOT/THIRD_PARTY_NOTICES.md" "$DIST/THIRD_PARTY_NOTICES.md"
cd "$DIST"
# COPYFILE_DISABLE keeps macOS from adding ._* AppleDouble files.
find . -name '._*' -delete
# --no-xattrs and --no-mac-metadata keep macOS attributes (provenance,
# quarantine) out of the archive; GNU tar on Linux warns about each one.
TAR_FLAGS=()
if tar --version 2>/dev/null | grep -q bsdtar; then
  TAR_FLAGS=(--no-xattrs --no-mac-metadata)
fi
COPYFILE_DISABLE=1 tar ${TAR_FLAGS[@]+"${TAR_FLAGS[@]}"} -czf "$DIST/rdplink-linux.tar.gz" rdp-link bin LICENSE THIRD_PARTY_NOTICES.md
echo "Built: $DIST/rdplink-linux.tar.gz"
