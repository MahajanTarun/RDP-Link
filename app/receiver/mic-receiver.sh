#!/bin/bash
# mic-receiver.sh — run on the LINUX HOST (not the guest Mac/Linux client).
# Turns the client's microphone bridge stream into a local "MacMic" input
# that Teams / Zoom / browsers can select. Works with xrdp 0.9.x — it does
# NOT use the RDP audio channel at all.
#
# Zero-setup usage (from your client machine, one click in the app):
#   d=$(ssh user@host mktemp -d) && scp camera-receiver.sh mic-receiver.sh "user@host:$d/"
#   ssh -t user@host "sudo -v; bash $d/mic-receiver.sh --install; \
#                     bash $d/camera-receiver.sh --install; rm -rf $d"
#
# On the host directly:
#   ./mic-receiver.sh --install     # deps + systemd user service + firewall
#   ./mic-receiver.sh --run         # foreground run (what the service runs)
#   systemctl --user status ubuntu-rdp-mic-receiver
#
# The receiver listens on one address only (never 0.0.0.0): the interface
# facing the client that ran the installer, or RDPLINK_BIND_ADDR from
# ~/.config/ubuntu-rdp-mic-receiver.conf (use 127.0.0.1 behind a tunnel).
#
# One-time manual deps:
#   sudo apt install -y ffmpeg pulseaudio-utils   # pactl; pipewire-pulse works too

set -u

DATA_PORT=7273
CTL_PORT=7275
# XDG_RUNTIME_DIR is unset in cron, sudo and some SSH sessions; `set -u` must
# not abort on it. Without a private runtime directory the FIFO goes into a
# fresh mktemp directory (created in run_receiver), never a fixed /tmp name.
RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
FIFO=""
[[ -d "$RUNTIME_DIR" && -w "$RUNTIME_DIR" ]] && FIFO="$RUNTIME_DIR/mac-mic.fifo"
SERVICE=ubuntu-rdp-mic-receiver
CONF="${XDG_CONFIG_HOME:-$HOME/.config}/$SERVICE.conf"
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
SUDO=""
[[ "$(id -u)" == "0" ]] || SUDO="sudo"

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
start_responder() {
  BIND_ADDR=$BIND_ADDR DATA_PORT=$DATA_PORT CTL_PORT=$CTL_PORT ROLE=mic \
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
    t = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    try:
        t.bind((bind_addr, data_port))
        state = "closed"; t.close()
    except OSError:
        state = "open"
    except Exception:
        state = "unknown"
    s.sendto(f"RDPCTL1 PONG role={role} data={state}".encode(), addr)
PY
  RESPONDER_PID=$!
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

check() {
  echo "== pulse/pipewire =="
  pactl info >/dev/null 2>&1 && echo "  sound server reachable" \
    || echo "  pactl failed — is a user sound server running?"
  echo "== virtual source =="
  pactl list short sources 2>/dev/null | grep -i macmic \
    || echo "  'MacMic' source not loaded"
  echo "== receiver =="
  systemctl --user is-active "$SERVICE" 2>/dev/null | grep -q active \
    && echo "  systemd user service '$SERVICE' is ACTIVE" \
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
  check_firewall || true
}

install_deps() {
  local missing=()
  command -v ffmpeg >/dev/null || missing+=("ffmpeg")
  command -v pactl >/dev/null || missing+=("pulseaudio-utils")
  [[ ${#missing[@]} -eq 0 ]] && return 0
  echo "Installing missing packages: ${missing[*]}"
  if command -v apt >/dev/null; then
    $SUDO apt update -qq && $SUDO apt install -y "${missing[@]}"
  elif command -v dnf >/dev/null; then
    $SUDO dnf install -y ffmpeg pulseaudio-utils
  elif command -v pacman >/dev/null; then
    $SUDO pacman -Sy --noconfirm ffmpeg libpulse
  else
    echo "Unsupported package manager — install ${missing[*]} manually." >&2
    exit 1
  fi
}

do_install() {
  install_deps

  echo "Installing service binary…"
  mkdir -p "$HOME/.local/bin"
  install -m 0755 "${BASH_SOURCE[0]}" "$HOME/.local/bin/$SERVICE"

  # Remember which client the stream comes from, so the receiver binds only
  # to the interface that faces it.
  local peer
  peer=$(install_peer)
  if [[ -n "$peer" ]]; then
    mkdir -p "$(dirname "$CONF")"
    echo "RDPLINK_PEER=$peer" > "$CONF"
  fi

  echo "Installing systemd user service…"
  mkdir -p "$HOME/.config/systemd/user"
  cat > "$HOME/.config/systemd/user/$SERVICE.service" <<EOF
[Unit]
Description=Remote Setu mic receiver (MacMic)

[Service]
Type=simple
ExecStart=%h/.local/bin/$SERVICE --run
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
EOF
  systemctl --user daemon-reload
  systemctl --user enable --now "$SERVICE"
  # let the service run before first login too (best effort)
  $SUDO loginctl enable-linger "$USER" 2>/dev/null || true

  # The audio stream is not authenticated: when the installer runs over SSH,
  # open the ports for that client only.
  if command -v ufw >/dev/null 2>&1 && $SUDO ufw status 2>/dev/null | grep -q "Status: active"; then
    client="${SSH_CLIENT%% *}"
    if [[ -n "$client" ]]; then
      $SUDO ufw allow from "$client" to any port 7272:7275 proto udp || true
    else
      $SUDO ufw status | grep -qE "727[2-5]" || $SUDO ufw allow 7272:7275/udp || true
    fi
  fi

  echo ""
  echo "Installed ✓ — user service '$SERVICE' is enabled and running."
  echo "In Teams/Zoom on this host, select the 'MacMic' input device."
  echo "Verify anytime with:  $SERVICE --check"
}

do_uninstall() {
  systemctl --user disable --now "$SERVICE" 2>/dev/null || true
  rm -f "$HOME/.config/systemd/user/$SERVICE.service" \
        "$HOME/.local/bin/$SERVICE" "$CONF"
  systemctl --user daemon-reload
  echo "Uninstalled."
}

# --------------------------------------------------------------------------
run_receiver() {
  check_firewall || true
  command -v pactl >/dev/null || { echo "pactl not found — run --install" >&2; exit 1; }

  # Recreate the FIFO fresh each run — a stale one makes ffmpeg prompt
  # "Overwrite? [y/N]" on stdin (there is none under systemd) and exit.
  BIND_ADDR=$(resolve_bind_addr) && [[ -n "$BIND_ADDR" ]] \
    || { echo "no local address to listen on yet (set RDPLINK_BIND_ADDR in $CONF)" >&2; exit 1; }
  FIFO_DIR=""
  if [[ -z "$FIFO" ]]; then
    FIFO_DIR=$(mktemp -d "${TMPDIR:-/tmp}/mac-mic.XXXXXXXX") || exit 1
    FIFO="$FIFO_DIR/mac-mic.fifo"
  fi
  rm -f "$FIFO"
  mkfifo -m 600 "$FIFO"

  # Reload the virtual source fresh each run
  local stale
  for stale in $(pactl list short modules 2>/dev/null \
                 | grep "module-pipe-source.*source_name=MacMic" | cut -f1); do
    pactl unload-module "$stale" || true
  done
  pactl load-module module-pipe-source "file=$FIFO" source_name=MacMic \
        source_properties=device.description=MacMic format=s16le rate=48000 channels=1

  start_responder
  trap 'kill $RESPONDER_PID 2>/dev/null; [[ -z "$FIFO_DIR" ]] || rm -rf "$FIFO_DIR"' EXIT

  echo "Receiving Mac microphone on udp://$BIND_ADDR:$DATA_PORT -> source 'MacMic'"
  echo "In Teams/Zoom on this host, select the 'MacMic' input device."
  # -y: never prompt to overwrite the FIFO; -nostdin: no prompts at all.
  ffmpeg -nostdin -y -hide_banner -loglevel error -fflags nobuffer \
    -i "udp://$BIND_ADDR:$DATA_PORT?localaddr=$BIND_ADDR" -f s16le -ac 1 -ar 48000 "$FIFO"
}

case "${1:-}" in
  --check)    check ;;
  --install)  do_install ;;
  --uninstall) do_uninstall ;;
  --run|"")   run_receiver ;;
  *) echo "usage: $0 [--check|--install|--uninstall|--run]"; exit 2 ;;
esac
