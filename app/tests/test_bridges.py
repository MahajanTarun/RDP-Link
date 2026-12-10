"""Receiver handshake protocol + camera enumeration tests."""

import subprocess
import sys

from rdp_manager.bridges import probe_receiver, list_cameras


def _free_udp_port():
    import socket
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def _spawn_responder(role, ctl_port, data_port, data_listening):
    """Python stand-in for the receiver control responder (same protocol)."""
    code = f"""
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", {ctl_port}))
data_sock = None
if {data_listening}:
    data_sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    data_sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    data_sock.bind(("127.0.0.1", {data_port}))
while True:
    data, addr = s.recvfrom(256)
    if data.strip() != b"RDPCTL1 PING":
        continue
    state = "open" if {data_listening} else "closed"
    s.sendto(f"RDPCTL1 PONG role={role} data={{state}}".encode(), addr)
"""
    proc = subprocess.Popen([sys.executable, "-c", code])
    return proc


def _wait_responder(ctl_port, deadline_s=3.0):
    """Wait until the test responder answers (avoids bind/startup race)."""
    import time
    end = time.time() + deadline_s
    while time.time() < end:
        if probe_receiver("127.0.0.1", ctl_port, timeout=0.8, attempts=1):
            return True
    return False


def test_handshake_receiver_up():
    ctl, data = _free_udp_port(), _free_udp_port()
    p = _spawn_responder("camera", ctl, data, data_listening=True)
    try:
        assert _wait_responder(ctl)
        resp = probe_receiver("127.0.0.1", ctl, timeout=3)
        assert resp == {"role": "camera", "data": "open"}
    finally:
        p.terminate()
        p.wait(timeout=5)


def test_handshake_receiver_up_data_closed():
    ctl, data = _free_udp_port(), _free_udp_port()
    p = _spawn_responder("mic", ctl, data, data_listening=False)
    try:
        assert _wait_responder(ctl)
        resp = probe_receiver("127.0.0.1", ctl, timeout=3)
        assert resp is not None
        assert resp["role"] == "mic"
        assert resp["data"] == "closed"   # app will say "data receiver down"
    finally:
        p.terminate()
        p.wait(timeout=5)


def test_handshake_no_receiver():
    assert probe_receiver("127.0.0.1", _free_udp_port(), timeout=0.4,
                          attempts=1) is None


def test_list_cameras_returns_video_only():
    devs = list_cameras()
    assert isinstance(devs, list) and len(devs) > 0
    joined = " ".join(devs)
    if sys.platform == "darwin":
        # regression: v3 mixed audio devices into the camera picker
        assert "Microphone" not in joined


def test_linux_camera_device_path_prefixed(monkeypatch):
    """The Linux picker stores 'video2' but ffmpeg needs '/dev/video2'."""
    from rdp_manager.bridges import _camera_input_args
    monkeypatch.setattr(sys, "platform", "linux")
    assert _camera_input_args("video2") == ["-f", "v4l2", "-i", "/dev/video2"]
    assert _camera_input_args("/dev/video1") == ["-f", "v4l2", "-i", "/dev/video1"]
    monkeypatch.setattr(sys, "platform", "darwin")
    assert _camera_input_args("1")[0:2] == ["-f", "avfoundation"]


# -- receiver scripts ---------------------------------------------------------

def _script(name):
    from rdp_manager.paths import receiver_script
    with open(receiver_script(name), encoding="utf-8") as fh:
        return fh.read()


def test_receivers_never_listen_on_all_interfaces():
    """The stream is unauthenticated UDP: no socket binds to 0.0.0.0."""
    for name in ("camera-receiver.sh", "mic-receiver.sh"):
        text = _script(name)
        code = "\n".join(line for line in text.splitlines()
                         if not line.lstrip().startswith("#"))
        assert "0.0.0.0" not in code, name
        assert 's.bind((bind_addr, ctl))' in code
        assert 'udp://$BIND_ADDR:$DATA_PORT?localaddr=$BIND_ADDR' in code


def test_real_responder_binds_only_the_given_address():
    """Run the responder shipped in the script, bound to loopback."""
    import os
    import re
    import socket
    text = _script("camera-receiver.sh")
    code = re.search(r"python3 - <<'PY' &\n(.*?)\nPY\n", text, re.S).group(1)
    ctl, data = _free_udp_port(), _free_udp_port()
    env = dict(os.environ, BIND_ADDR="127.0.0.1", CTL_PORT=str(ctl),
               DATA_PORT=str(data), ROLE="camera")
    p = subprocess.Popen([sys.executable, "-c", code], env=env)
    try:
        assert _wait_responder(ctl)
        assert probe_receiver("127.0.0.1", ctl, timeout=3) == {
            "role": "camera", "data": "closed"}
        # Bound to loopback only: the wildcard address is still free. (An
        # 0.0.0.0 bind would make this fail with "address already in use".)
        other = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        try:
            host = socket.gethostbyname(socket.gethostname())
        except OSError:
            host = "127.0.0.1"
        try:
            if not host.startswith("127."):
                other.bind((host, ctl))
        finally:
            other.close()
    finally:
        p.terminate()
        p.wait(timeout=5)


def _bash():
    import shutil
    return shutil.which("bash")


def test_bind_address_resolution_in_the_scripts():
    import os
    import pytest
    if not _bash() or sys.platform == "win32":
        pytest.skip("needs bash")
    for name in ("camera-receiver.sh", "mic-receiver.sh"):
        text = _script(name)
        start = text.index("resolve_bind_addr() {")
        function = text[start:text.index("\n}\n", start) + 3]

        def resolve(**env):
            clean = {k: v for k, v in os.environ.items()
                     if not k.startswith("RDPLINK_")}
            return subprocess.run(
                [_bash(), "-c", "set -u\n" + function + "resolve_bind_addr"],
                env=dict(clean, **env), capture_output=True, text=True,
                timeout=20).stdout.strip()

        assert resolve(RDPLINK_BIND_ADDR="127.0.0.1") == "127.0.0.1"
        # The interface that faces the client; for a local client, loopback.
        assert resolve(RDPLINK_PEER="127.0.0.1") == "127.0.0.1"
        assert resolve() != "0.0.0.0"


def test_mic_receiver_survives_an_unset_xdg_runtime_dir():
    """`set -u` used to abort on $XDG_RUNTIME_DIR before doing anything."""
    import os
    import pytest
    from rdp_manager.paths import receiver_script
    if not _bash() or sys.platform == "win32":
        pytest.skip("needs bash")
    env = {k: v for k, v in os.environ.items()
           if k not in ("XDG_RUNTIME_DIR", "XDG_CONFIG_HOME")}
    done = subprocess.run([_bash(), receiver_script("mic-receiver.sh"), "--bogus"],
                          env=env, capture_output=True, text=True, timeout=20)
    assert "unbound variable" not in done.stderr
    assert done.returncode == 2 and "usage:" in done.stdout
