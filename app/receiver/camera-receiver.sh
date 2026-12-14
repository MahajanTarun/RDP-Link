#!/bin/bash
# camera-receiver.sh — run on the LINUX HOST (not the guest Mac/Linux client).
# Turns the client's camera bridge stream into a local virtual webcam
# (/dev/video*, card "MacCamera") that Teams/Zoom/browsers can select.
#
# Zero-setup usage (from your client machine, one click in the app):
#   d=$(ssh user@host mktemp -d) && scp camera-receiver.sh mic-receiver.sh "user@host:$d/"
#   ssh -t user@host "sudo -v; bash $d/camera-receiver.sh --install; \
#                     bash $d/mic-receiver.sh --install; rm -rf $d"
#
# On the host directly:
#   ./camera-receiver.sh --install    # deps + systemd service + firewall (sudo)
#   ./camera-receiver.sh --check      # diagnose why the camera isn't showing
#   ./camera-receiver.sh --run        # foreground run from a terminal
#   (the service runs --prepare as root, then --serve as an unprivileged user)
#   ./camera-receiver.sh              # same as --run
#   sudo systemctl status ubuntu-rdp-camera-receiver
#
# The receiver listens on one address only (never 0.0.0.0): the interface
# facing the client that ran the installer, or RDPLINK_BIND_ADDR from
# /etc/default/ubuntu-rdp-camera-receiver (use 127.0.0.1 behind a tunnel).
#
# One-time manual deps (the installer does this too):
#   sudo apt install -y v4l2loopback-dkms ffmpeg v4l-utils

set -u

LABEL=MacCamera
DATA_PORT=7272
CTL_PORT=7274
PARAMS="devices=1 video_nr=10 card_label=$LABEL exclusive_caps=1"
SERVICE=ubuntu-rdp-camera-receiver
CONF="/etc/default/$SERVICE"
SUDO=""
[[ "$(id -u)" == "0" ]] || SUDO="sudo"

die() { echo "ERROR: $*" >&2; exit 1; }

# Settings remembered by --install (and editable by hand): KEY=value lines.
# Values already in the environment win.
load_conf() {
  local key value
  [[ -r "$CONF" ]] || return 0
  while IFS='=' read -r key value; do
    case "$key" in
      RDPLINK_BIND_ADDR|RDPLINK_PEER)
        [[ -n "${!key:-}" ]] || printf -v "$key" '%s' "$value" ;;
    esac
  done < "$CONF"
}
load_conf

# --------------------------------------------------------------------------
# The stream and the handshake are not authenticated, so nothing listens on
# every interface. The receiver binds to one local address:
#   RDPLINK_BIND_ADDR  an explicit address (e.g. 127.0.0.1 behind an SSH or
#                      VPN tunnel), or
#   the address of the interface that routes to RDPLINK_PEER (the client that
#   ran the installer over SSH), or of the default route when no peer is known.
# No packet is sent to find it; only AF_INET is needed (works in the sandbox).
resolve_bind_addr() {
  if [[ -n "${RDPLINK_BIND_ADDR:-}" ]]; then
    echo "$RDPLINK_BIND_ADDR"; return 0
  fi
  python3 - "${RDPLINK_PEER:-}" <<'PY'
import socket, sys
peer = sys.argv[1] if len(sys.argv) > 1 else ""
if not peer or ":" in peer:
    peer = "192.0.2.1"          # TEST-NET-1: route lookup only
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
try:
    s.connect((peer, 9))
    print(s.getsockname()[0])
except OSError:
    sys.exit(1)
PY
}

# The client address to remember at install time (IPv4 only, from SSH).
install_peer() {
  local client="${SSH_CLIENT%% *}"
  [[ "$client" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]] && echo "$client"
  return 0
}

# --------------------------------------------------------------------------
# Control responder: answers the client's UDP handshake so the app can say
# "receiver detected" instead of streaming into the void.
start_responder() {
  BIND_ADDR=$BIND_ADDR DATA_PORT=$DATA_PORT CTL_PORT=$CTL_PORT ROLE=camera \
  python3 - <<'PY' &
import socket, os
role = os.environ["ROLE"]
ctl = int(os.environ["CTL_PORT"])
data_port = int(os.environ["DATA_PORT"])
bind_addr = os.environ["BIND_ADDR"]
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind((bind_addr, ctl))
while True:
    try:
        data, addr = s.recvfrom(256)
    except OSError:
        continue
    if data.strip() != b"RDPCTL1 PING":
        continue
    # If ffmpeg's data receiver is bound we cannot bind the same port.
    t = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    try:
        t.bind((bind_addr, data_port))
        state = "closed"      # nothing listening -> ffmpeg receiver is down
        t.close()
    except OSError:
        state = "open"        # port in use -> data receiver is listening
    except Exception:
        state = "unknown"
    s.sendto(f"RDPCTL1 PONG role={role} data={state}".encode(), addr)
PY
  RESPONDER_PID=$!
}

# --------------------------------------------------------------------------
find_node() {
  for dev in /dev/video*; do
    [[ -e "$dev" ]] || continue
    if v4l2-ctl -d "$dev" --all 2>/dev/null | grep -qi "Driver name.*v4l2.*loopback"; then
      echo "$dev"; return 0
    fi
  done
  return 1
}

ensure_module() {
  if ! lsmod | grep -q v4l2loopback; then
    echo "Loading v4l2loopback ($PARAMS)…"
    $SUDO modprobe v4l2loopback $PARAMS || die "modprobe v4l2loopback failed"
  fi
  if [[ "$($SUDO cat /sys/module/v4l2loopback/parameters/exclusive_caps 2>/dev/null)" != "1" ]]; then
    echo "Reloading module with exclusive_caps=1 (required by Teams/Chrome)…"
    $SUDO modprobe -r v4l2loopback || true
    $SUDO modprobe v4l2loopback $PARAMS || die "modprobe failed"
  fi
}

check_firewall() {
  command -v ufw >/dev/null 2>&1 || return 0
  if $SUDO ufw status 2>/dev/null | grep -q "Status: active"; then
    if ! $SUDO ufw status 2>/dev/null | grep -qE "727[2-5]"; then
      echo "WARNING: ufw is active but UDP 7272-7275 is not allowed."
      echo "  Fix:  sudo ufw allow 7272:7275/udp"
      return 1
    fi
  fi
  return 0
}

# Open the bridge ports in ufw. The video stream is not authenticated, so the
# rule is limited to the machine that ran the installer over SSH whenever that
# address is known; only a local install falls back to an open rule.
allow_firewall() {
  command -v ufw >/dev/null 2>&1 || return 0
  $SUDO ufw status 2>/dev/null | grep -q "Status: active" || return 0
  local client="${SSH_CLIENT%% *}"
  if [[ -n "$client" ]]; then
    $SUDO ufw allow from "$client" to any port 7272:7275 proto udp || true
    echo "Firewall: UDP 7272-7275 allowed from $client only."
  elif ! $SUDO ufw status | grep -qE "727[2-5]"; then
    $SUDO ufw allow 7272:7275/udp || true
    echo "Firewall: UDP 7272-7275 allowed from any address."
    echo "  Tighten it:  sudo ufw delete allow 7272:7275/udp"
    echo "               sudo ufw allow from <client-ip> to any port 7272:7275 proto udp"
  fi
}

# --------------------------------------------------------------------------
check() {
  echo "== kernel module =="
  lsmod | grep v4l2loopback >/dev/null \
    && echo "  v4l2loopback loaded" \
    || echo "  v4l2loopback NOT loaded -> sudo modprobe v4l2loopback $PARAMS"
  echo "== loopback device =="
  if node=$(find_node); then
    echo "  found: $node"
    caps=$(cat /sys/module/v4l2loopback/parameters/exclusive_caps 2>/dev/null)
    echo "  exclusive_caps=$caps  (must be 1 or Teams/Chrome won't list it)"
  else
    echo "  no v4l2loopback device node found"
  fi
  echo "== receiver =="
  systemctl is-active "$SERVICE" 2>/dev/null | grep -q active \
    && echo "  systemd service '$SERVICE' is ACTIVE" \
    || pgrep -af "udp://[0-9.]*:$DATA_PORT" \
    || echo "  no receiver listening on udp port $DATA_PORT"
  echo "== control responder =="
  local addr
  addr=$(resolve_bind_addr || echo 127.0.0.1)
  echo "  bound to: $addr"
  python3 -c "
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.settimeout(2)
s.sendto(b'RDPCTL1 PING', ('$addr', $CTL_PORT))
print('  responding:', s.recvfrom(256)[0].decode())
" 2>/dev/null || echo "  control responder NOT running (install with --install)"
  echo "== firewall =="
  check_firewall || true
  echo "== all video devices =="
  v4l2-ctl --list-devices 2>/dev/null || true
}

# --------------------------------------------------------------------------
install_deps() {
  local missing=()
  command -v ffmpeg >/dev/null || missing+=("ffmpeg")
  command -v v4l2-ctl >/dev/null || missing+=("v4l-utils")
  modinfo v4l2loopback >/dev/null 2>&1 || missing+=("v4l2loopback-dkms")
  [[ ${#missing[@]} -eq 0 ]] && return 0
  echo "Installing missing packages: ${missing[*]}"
  if command -v apt >/dev/null; then
    $SUDO apt update -qq && $SUDO apt install -y "${missing[@]}"
  elif command -v dnf >/dev/null; then
    $SUDO dnf install -y v4l2loopback v4l-utils ffmpeg
  elif command -v pacman >/dev/null; then
    $SUDO pacman -Sy --noconfirm v4l2loopback-dkms v4l-utils ffmpeg
  else
    die "unsupported package manager — install ${missing[*]} manually"
  fi
}

do_install() {
  install_deps
  ensure_module
  # persist across reboots
  echo "v4l2loopback" | $SUDO tee /etc/modules-load.d/v4l2loopback.conf >/dev/null
  echo "options v4l2loopback $PARAMS" | $SUDO tee /etc/modprobe.d/v4l2loopback.conf >/dev/null

  echo "Installing service binary…"
  $SUDO install -m 0755 "${BASH_SOURCE[0]}" "/usr/local/bin/$SERVICE"

  # Remember which client the stream comes from, so the receiver binds only
  # to the interface that faces it.
  local peer
  peer=$(install_peer)
  if [[ -n "$peer" ]]; then
    echo "RDPLINK_PEER=$peer" | $SUDO tee "$CONF" >/dev/null
    RDPLINK_PEER=$peer
  fi

  echo "Installing systemd service…"
  # Only loading the kernel module needs root (ExecStartPre=+). The part that
  # listens on the network and parses the incoming video runs as a throwaway
  # unprivileged user that can reach nothing but the video devices.
  $SUDO tee "/etc/systemd/system/$SERVICE.service" >/dev/null <<EOF
[Unit]
Description=Remote Setu camera receiver (MacCamera)
After=network.target

[Service]
Type=simple
ExecStartPre=+/usr/local/bin/$SERVICE --prepare
ExecStart=/usr/local/bin/$SERVICE --serve
Restart=on-failure
RestartSec=3
DynamicUser=yes
SupplementaryGroups=video
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
DevicePolicy=closed
DeviceAllow=char-video4linux rw
ProtectKernelModules=yes
ProtectKernelTunables=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
SystemCallArchitectures=native

[Install]
WantedBy=multi-user.target
EOF
  $SUDO systemctl daemon-reload
  $SUDO systemctl enable "$SERVICE"
  $SUDO systemctl restart "$SERVICE"

  allow_firewall

  echo ""
  echo "Installed ✓  — service '$SERVICE' is enabled and running."
  echo "In Teams/Zoom on this host, select the '$LABEL' camera."
  echo "Verify anytime with:  $SERVICE --check"
}

do_uninstall() {
  $SUDO systemctl disable --now "$SERVICE" 2>/dev/null || true
  $SUDO rm -f "/etc/systemd/system/$SERVICE.service" "/usr/local/bin/$SERVICE" "$CONF"
  $SUDO systemctl daemon-reload
  echo "Uninstalled."
}

# --------------------------------------------------------------------------
# Root part: load the kernel module and make it persistent.
prepare_receiver() {
  ensure_module
  echo "v4l2loopback" | $SUDO tee /etc/modules-load.d/v4l2loopback.conf >/dev/null 2>&1 || true
  echo "options v4l2loopback $PARAMS" | $SUDO tee /etc/modprobe.d/v4l2loopback.conf >/dev/null 2>&1 || true
  # The device node shows up a moment after the module loads.
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    find_node >/dev/null && return 0
    sleep 0.5
  done
  die "no v4l2loopback device node appeared"
}

# Unprivileged part: receive the stream and feed the virtual camera. It never
# calls sudo, so it can run as a locked-down service user.
serve_receiver() {
  NODE=$(find_node || true)
  [[ -n "$NODE" ]] || die "no v4l2loopback device node found (run --prepare as root first)"
  [[ -w "$NODE" ]] || die "cannot write to $NODE (the user must be in the 'video' group)"
  BIND_ADDR=$(resolve_bind_addr) && [[ -n "$BIND_ADDR" ]] \
    || die "no local address to listen on yet (set RDPLINK_BIND_ADDR in $CONF)"

  start_responder
  trap 'kill $RESPONDER_PID 2>/dev/null' EXIT

  echo "Receiving camera on udp://$BIND_ADDR:$DATA_PORT -> $NODE (Ctrl-C to stop)"
  echo "In Teams/Zoom on this host, select the '$LABEL' camera."
  ffmpeg -hide_banner -loglevel error -fflags nobuffer -flags low_delay \
    -i "udp://$BIND_ADDR:$DATA_PORT?localaddr=$BIND_ADDR" -f v4l2 -pix_fmt yuyv422 "$NODE"
}

# Foreground run from a terminal: prepare (asks for sudo), then serve.
run_receiver() {
  prepare_receiver
  check_firewall || true
  serve_receiver
}

case "${1:-}" in
  --check)    check ;;
  --install)  do_install ;;
  --uninstall) do_uninstall ;;
  --prepare)  prepare_receiver ;;
  --serve)    serve_receiver ;;
  --run|"")   run_receiver ;;
  *) echo "usage: $0 [--check|--install|--uninstall|--run]"; exit 2 ;;
esac
