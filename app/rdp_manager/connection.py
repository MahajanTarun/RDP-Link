"""ConnectionController — builds FreeRDP args and manages connections.

The connect path is deliberately free of any blocking work: bridges spawn
in parallel, the FreeRDP process starts immediately, password goes straight
to its stdin. Feels like launching raw sdl-freerdp.
"""

import os
import subprocess
import sys
import threading

from . import secrets
from .exe import find_freerdp
from .bridges import BridgeManager
from .permissions import probe_device
from .paths import ASKPASS_PATH, IS_MAC

_FREERDP_MAJOR_CACHE = {}


def freerdp_major(exe):
    """Freerdp major version (cached). The /kbd layout syntax changed
    between FreeRDP 2.x ('/kbd:0x00000409') and 3.x ('/kbd:layout:0x409')."""
    if exe in _FREERDP_MAJOR_CACHE:
        return _FREERDP_MAJOR_CACHE[exe]
    major = 3                                        # optimistic default
    try:
        r = subprocess.run([exe, "--version"], capture_output=True, text=True,
                           timeout=5)
        import re as _re
        m = _re.search(r"version\s+(\d+)", r.stdout)
        if m:
            major = int(m.group(1))
    except (OSError, subprocess.SubprocessError):
        pass
    _FREERDP_MAJOR_CACHE[exe] = major
    return major


def kbd_flag(code, major):
    code = str(code)
    if major >= 3:
        return f"/kbd:layout:{code}"
    try:
        return f"/kbd:0x{int(code, 16):08X}"        # 2.x: 8-digit padded
    except ValueError:
        return None


def format_host(host):
    """Wrap IPv6 literals in brackets for /v:[addr]:port."""
    host = (host or "").strip()
    if ":" in host and not host.startswith("["):
        return f"[{host}]"
    return host


def sanitize_port(port):
    port = str(port or "").strip()
    return port if port.isdigit() and 0 < int(port) < 65536 else "3389"


def apply_scroll_direction(profile):
    """Make FreeRDP follow the local mouse/trackpad scroll direction.

    Merges UseLocalMouseScrollDirection into the user's sdl-freerdp.json
    before launch. Detection is cached (warmed at app start), so this is a
    tiny local file write; an unknown Auto value leaves the config alone.
    """
    from .scroll import apply_for_connect
    return apply_for_connect(profile)


SHARE_DIR_NAME = "Remote Setu Shared"
# The folder of installs from before the app was renamed. Still used if present.
OLD_SHARE_DIR_NAME = "RDP Link Shared"


def share_dir(profile, home=None):
    """Folder the remote session sees as the MacFiles drive.

    A dedicated folder by default. Sharing the whole home folder lets the
    remote desktop walk Documents, Desktop, Photos and other apps' data,
    and macOS raises a privacy prompt for each. Set "shareDir" in a profile
    to share a different folder ("~" shares the home folder again)."""
    home = home or os.path.expanduser("~")
    custom = str(profile.get("shareDir") or "").strip()
    if custom:
        if custom == "~" or custom.startswith("~/"):
            custom = home + custom[1:]
        return custom
    old = os.path.join(home, OLD_SHARE_DIR_NAME)
    return old if os.path.isdir(old) else os.path.join(home, SHARE_DIR_NAME)


def build_args(profile, stdin_pass=False, home=None, kbd_layout=None,
               freerdp_major_v=3):
    """FreeRDP flags for a profile (executable not included).
    No password ever appears here. `kbd_layout` ('0x409') comes from
    rdp_manager.keyboard.resolve_for_connect(); pass freerdp_major_v<2
    from freerdp_major() when driving an old FreeRDP 2.x client."""
    home = home or os.path.expanduser("~")
    args = [f"/v:{format_host(profile['host'])}:{sanitize_port(profile['port'])}",
            f"/u:{profile['username']}"]
    if kbd_layout:
        flag = kbd_flag(kbd_layout, freerdp_major_v)
        if flag:
            args.append(flag)
    if profile.get("smartSizing", True):
        args.append("/smart-sizing")
    if profile.get("audio") == "host":
        args.append("/sound")
    if profile.get("mic") == "native":
        args.append("/microphone")
    if profile.get("clipboard", True):
        args.append("/clipboard")
    if profile.get("fileTransfer", True):
        args.append(f"/drive:MacFiles,{share_dir(profile, home)}")
    if profile.get("certTofu", True):
        args.append("/cert:tofu")
    if stdin_pass:
        args.append("/from-stdin")
    return args


def shell_quote_cmd(exe, profile, stdin_pass=False, kbd_layout=None):
    """Copy-pasteable command (password placeholder, never the real one)."""
    import shlex
    parts = [exe] + build_args(profile, stdin_pass=stdin_pass,
                               kbd_layout=kbd_layout,
                               freerdp_major_v=freerdp_major(exe))
    quoted = " ".join(shlex.quote(p) for p in parts)
    if stdin_pass:
        quoted = f"printf '%s\\n' 'YOUR_PASSWORD' | {quoted}"
    return quoted


class ConnectionController:
    def __init__(self, app):
        self.app = app
        self.processes = {}           # profile id -> FreeRDP Popen
        self.bridges = BridgeManager(app)

    def is_active(self, profile_id):
        p = self.processes.get(profile_id)
        return p is not None and p.poll() is None

    def any_active(self):
        return any(p.poll() is None for p in self.processes.values())

    # -- connect / disconnect -------------------------------------------------

    def connect(self, profile):
        pid = profile["id"]
        if self.is_active(pid):
            self.app.set_status(f"{profile['name']} is already connected")
            return
        exe = find_freerdp()
        if not exe:
            self.app.set_status(
                "Couldn't find sdl-freerdp/xfreerdp — install FreeRDP "
                "(macOS: brew install freerdp; Ubuntu: sudo apt install freerdp3-x11 "
                "or freerdp2-x11)", error=True)
            return

        password = None
        if profile.get("savePassword"):
            password = secrets.store_get(pid)
        use_stdin = password is not None and profile.get("stdinPass", True)

        # Keyboard: resolve the layout (cached auto-detect or fixed value)
        from .keyboard import resolve_for_connect
        kbd = resolve_for_connect(profile)

        # Mouse/trackpad: mirror the local scroll direction in the session.
        apply_scroll_direction(profile)

        if profile.get("fileTransfer", True):
            try:
                os.makedirs(share_dir(profile), exist_ok=True)
            except OSError:
                pass                     # FreeRDP reports a missing folder

        args = [exe] + build_args(profile, stdin_pass=use_stdin, kbd_layout=kbd,
                                  freerdp_major_v=freerdp_major(exe))
        env = dict(os.environ)
        if password is not None and os.access(ASKPASS_PATH, os.X_OK):
            env["FREERDP_ASKPASS"] = ASKPASS_PATH
            env["RDP_PROFILE_ID"] = pid

        if profile.get("camera") == "host" or profile.get("mic") == "host":
            if not self.bridges.start(profile):
                return

        stdin = subprocess.PIPE if use_stdin else subprocess.DEVNULL
        logf = open_log_append()
        try:
            proc = subprocess.Popen(args, env=env, stdin=stdin,
                                    stdout=logf, stderr=logf)
        except OSError as e:
            self.bridges.stop(pid)
            self.app.set_status(f"Couldn't start FreeRDP: {e}", error=True)
            return

        if use_stdin:
            try:
                proc.stdin.write(password.encode("utf-8") + b"\n")
                proc.stdin.flush()
                proc.stdin.close()
            except (BrokenPipeError, OSError):
                pass   # may have already exited; watcher reports

        # No separate permission probe here: the bridge above already opens
        # the device, which is the one request macOS should see. A second
        # process asking at the same moment produced two prompts per connect.

        self.processes[pid] = proc
        self.app.refresh_list()
        extras = []
        if profile.get("audio") == "host":
            extras.append("audio→Mac")
        if profile.get("mic") == "host":
            extras.append("mic bridge")
        elif profile.get("mic") == "native":
            extras.append("mic native")
        if profile.get("camera") == "host":
            extras.append("camera bridge")
        if profile.get("fileTransfer"):
            extras.append("files")
        suffix = f" ({', '.join(extras)})" if extras else ""
        direct = "direct" if use_stdin else "manual login"
        self.app.set_status(f"Connecting to {profile['name']}{suffix}… [{direct}]")
        threading.Thread(target=self._watch, args=(proc, profile),
                         daemon=True).start()

    def _watch(self, proc, profile):
        rc = proc.wait()
        self.app.root.after(0, lambda: self._on_exit(profile, rc))

    def _on_exit(self, profile, rc):
        self.processes.pop(profile["id"], None)
        self.bridges.stop(profile["id"])
        self.app.refresh_list()
        self.app.set_status(f"{profile['name']} disconnected (exit {rc})")

    def disconnect(self, profile):
        proc = self.processes.get(profile["id"])
        if proc is None or proc.poll() is not None:
            self.processes.pop(profile["id"], None)
            self.bridges.stop(profile["id"])
            self.app.refresh_list()
            self.app.set_status(f"{profile['name']} is not connected")
            return
        _terminate(proc)
        self.app.set_status(f"Disconnecting {profile['name']}…")

    def toggle(self, profile):
        if self.is_active(profile["id"]):
            self.disconnect(profile)
        else:
            self.connect(profile)

    def disconnect_all(self):
        """Send SIGTERM to everything in parallel, then reap — quitting with
        several sessions must not take N × 3 seconds."""
        procs = [p for p in self.processes.values() if p.poll() is None]
        for p in procs:
            try:
                p.terminate()
            except OSError:
                pass
        for p in procs:
            try:
                p.wait(timeout=3)
            except subprocess.TimeoutExpired:
                try:
                    p.kill()
                except OSError:
                    pass
            except OSError:
                pass
        self.bridges.stop_all()

    # -- permissions (macOS only) ---------------------------------------------

    def request_permissions(self, profile):
        """Explicit check ("Check Permissions…"). Not run on connect.

        The probe gets a long timeout: killing it early also dismisses the
        macOS prompt before the user can answer it."""
        if not IS_MAC:
            return
        def work():
            denied, other = [], []
            checks = []
            if profile.get("camera") == "host":
                checks.append(("Camera", "camera", profile.get("camDevice", "0")))
            if profile.get("mic") == "host":
                checks.append(("Microphone", "microphone", "0"))
            for label, kind, device in checks:
                if self.bridges.device_in_use(profile["id"], kind):
                    continue             # the live bridge already proves access
                ok, detail = probe_device(kind, device, timeout=60)
                if ok is False and detail == "denied":
                    denied.append((label, detail))
                elif ok is not True:
                    other.append(f"{label}: {detail}")
            if denied:
                self.app.root.after(0, lambda: self.app.report_permission_denied(
                    profile, denied))
            elif other:
                self.app.root.after(0, lambda: self.app.set_status(
                    "Device check failed — " + "; ".join(other), error=True))
            elif checks:
                self.app.root.after(0, lambda: self.app.set_status(
                    "Camera/microphone access is working"))
        threading.Thread(target=work, daemon=True).start()


def _terminate(proc, wait_s=3):
    """SIGTERM -> wait -> SIGKILL so a hung FreeRDP can never linger."""
    if proc.poll() is not None:
        return
    try:
        proc.terminate()
        proc.wait(timeout=wait_s)
    except subprocess.TimeoutExpired:
        try:
            proc.kill()
        except OSError:
            pass
    except OSError:
        pass


class HeadlessApp:
    """Minimal App interface for --connect CLI mode (no GUI, no Tk)."""

    def __init__(self):
        self.root = _HeadlessRoot()

    def set_status(self, text, error=False, warn=False):
        stream = sys.stderr
        print(f"[rdp] {text}", file=stream, flush=True)

    def refresh_list(self):
        pass

    def report_permission_denied(self, profile, problems):
        names = " and ".join(n for n, _ in problems)
        print(f"[rdp] WARNING: {names} permission denied — grant it to the "
              f"app in System Settings", file=sys.stderr)

    def connect_and_wait(self, profile):
        ctl = ConnectionController(self)
        ctl.connect(profile)
        proc = ctl.processes.get(profile["id"])
        if not proc:
            return 1
        try:
            rc = proc.wait()
        except KeyboardInterrupt:
            _terminate(proc)
            rc = proc.wait()
        finally:
            ctl.bridges.stop(profile["id"])
        return rc if isinstance(rc, int) else 0


def open_log_append():
    from .logutil import current_log_path
    return open(current_log_path(), "a", encoding="utf-8")


class _HeadlessRoot:
    """after() shim so BridgeManager timers work without Tk."""

    def after(self, ms, func=None):
        import threading
        t = threading.Timer(ms / 1000.0, func)
        t.daemon = True
        t.start()
        return t
