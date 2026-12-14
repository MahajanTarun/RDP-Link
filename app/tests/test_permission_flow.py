"""Connect must make one device request, and report what really failed."""

import subprocess
import sys
import time

import pytest

from rdp_manager import bridges as bridges_mod
from rdp_manager import connection as conn_mod
from rdp_manager import paths
from rdp_manager.bridges import BridgeManager
from rdp_manager.connection import share_dir


class Root:
    def after(self, ms, fn=None):
        if ms == 0 and fn:
            fn()


class App:
    def __init__(self):
        self.root = Root()
        self.statuses = []
        self.denied = []

    def set_status(self, text, error=False, warn=False):
        self.statuses.append(text)

    def refresh_list(self):
        pass

    def report_permission_denied(self, profile, problems):
        self.denied.append(problems)


PROFILE = {"id": "p1", "name": "P", "host": "127.0.0.1"}


def _run_bridge(monkeypatch, stderr_text, rc):
    script = f"import sys; sys.stderr.write({stderr_text!r}); sys.exit({rc})"
    monkeypatch.setattr(
        bridges_mod.watchdog, "spawn",
        lambda args, **kw: subprocess.Popen([sys.executable, "-c", script], **kw))
    app = App()
    mgr = BridgeManager(app)
    procmap = {}
    assert mgr._spawn("Microphone", ["ffmpeg"], PROFILE, procmap)
    deadline = time.time() + 10
    while time.time() < deadline and not (app.denied or app.statuses):
        time.sleep(0.05)
    return app


@pytest.mark.skipif(sys.platform != "darwin", reason="macOS privacy only")
def test_bridge_denial_is_reported_as_permission(monkeypatch):
    app = _run_bridge(monkeypatch, "warming up\n[avfoundation] not authorized\n", 1)
    assert app.denied == [[("Microphone", "denied")]]


def test_other_bridge_failure_shows_the_real_error(monkeypatch):
    app = _run_bridge(
        monkeypatch, "first line\nSelected framerate is not supported\n", 1)
    assert not app.denied
    assert any("Selected framerate is not supported" in s for s in app.statuses)


def test_connect_does_not_probe_devices(monkeypatch):
    """The bridge is the only process that may open the device on connect."""
    calls = []
    monkeypatch.setattr(conn_mod, "probe_device",
                        lambda *a, **k: calls.append(a) or (True, ""))
    monkeypatch.setattr(conn_mod, "find_freerdp", lambda: "/bin/sleep")
    monkeypatch.setattr(conn_mod, "IS_MAC", True)
    monkeypatch.setattr("rdp_manager.keyboard.resolve_for_connect",
                        lambda profile, blocking=True: "0x409")
    monkeypatch.setattr(BridgeManager, "start", lambda self, profile: True)
    ctl = conn_mod.ConnectionController(App())
    profile = dict(PROFILE, port="1", username="u", mic="host", camera="host",
                   fileTransfer=False, savePassword=False)
    try:
        ctl.connect(profile)
        time.sleep(0.2)
        assert calls == []
    finally:
        for p in ctl.processes.values():
            p.kill()


def test_share_dir_defaults_to_a_dedicated_folder():
    assert share_dir({}, home="/h") == "/h/Remote Setu Shared"
    assert share_dir({"shareDir": "~"}, home="/h") == "/h"
    assert share_dir({"shareDir": "~/Work"}, home="/h") == "/h/Work"
    assert share_dir({"shareDir": "/data"}, home="/h") == "/data"


def test_share_dir_keeps_the_folder_from_before_the_rename(tmp_path):
    (tmp_path / "RDP Link Shared").mkdir()
    assert share_dir({}, home=str(tmp_path)) == str(tmp_path / "RDP Link Shared")


@pytest.mark.skipif(sys.platform != "darwin", reason="macOS path")
def test_askpass_path_has_no_space():
    home = paths.os.path.expanduser("~")
    assert " " not in paths.ASKPASS_PATH[len(home):]
