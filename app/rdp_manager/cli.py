"""Headless Remote Setu CLI.

Runs without importing tkinter: identity, status, screen sharing, remote
checks, screenshots, clipboard and input can all be driven from a terminal.

    rdp-link --id
    rdp-link --status
    rdp-link --share --port 8088
    rdp-link --connect 192.168.1.20:8088 --probe
    rdp-link --connect 123456789 --rendezvous https://relay.example.com
    rdp-link --connect HOST --save-frame shot.jpg
    rdp-link --connect HOST --clipboard-get
    rdp-link --connect HOST --type "hello" --click 120,80

The legacy FreeRDP profile manager keeps working:

    rdp-link --list
    rdp-link --connect-profile "Profile Name"
"""

import getpass
import json
import os
import shutil
import socket
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request
from argparse import SUPPRESS, ArgumentParser

from . import hostauth

DEFAULT_PORT = 8088
CONFIG_DIR = os.path.join(os.path.expanduser("~"), ".config", "office-rdp")


# -- helpers -----------------------------------------------------------------

def office_binary():
    """Locate the Go agent that ships next to the launcher or on PATH."""
    for name in ("office-rdp", "office-rdp.exe"):
        found = shutil.which(name)
        if found:
            return found
    here = os.path.dirname(os.path.abspath(sys.executable))
    candidates = [
        os.path.join(here, "office-rdp"),
        os.path.join(here, "office-rdp.exe"),
        os.path.join(here, "tools", "office-rdp"),
        os.path.join(here, "tools", "office-rdp-arm64"),
        # The Linux tarball keeps rdp-link-<arch> next to the agents.
        os.path.join(here, "office-rdp-linux"),
        os.path.join(here, "bin", "office-rdp"),
        os.path.join(here, "bin", "office-rdp-linux"),
        os.path.join(here, "bin", "office-rdp-linux-arm64"),
        os.path.join(here, "bin", "office-rdp-linux-amd64"),
        os.path.join(here, "..", "dist", "windows", "office-rdp.exe"),
        os.path.join(here, "..", "dist", "macos", "bin", "office-rdp-arm64"),
    ]
    for path in candidates:
        if os.path.isfile(path) and os.access(path, os.X_OK):
            return os.path.abspath(path)
    return None


def identity_paths():
    home = os.path.expanduser("~")
    return [
        os.path.join(home, ".config", "office-rdp", "identity.json"),
        os.path.join(home, "Library", "Application Support", "Office RDP",
                     "identity.json"),
    ]


def local_identity():
    """Return (peerId, alias, path) from the same identity file the agent uses."""
    for path in identity_paths():
        try:
            with open(path) as fh:
                data = json.load(fh)
        except (OSError, ValueError):
            continue
        peer = str(data.get("peerId") or "").strip()
        if peer:
            return peer, str(data.get("alias") or "").strip(), path
    return "", "", ""


def _run(argv):
    try:
        return subprocess.call(argv)
    except OSError as exc:
        print(f"error: cannot run {argv[0]}: {exc}", file=sys.stderr)
        return 1


def _password(args, prompt=False):
    if args.password:
        return args.password
    if args.password_file:
        try:
            with open(args.password_file) as fh:
                value = fh.read().strip()
            if value:
                return value
        except OSError as exc:
            # Carrying on without the password the user asked for would only
            # produce a confusing "unauthorized" later.
            print(f"error: cannot read password file: {exc}", file=sys.stderr)
            raise SystemExit(1)
    env = os.environ.get("RDPLINK_PASSWORD", "").strip()
    if env:
        return env
    if prompt and sys.stdin.isatty():
        try:
            return getpass.getpass("Access password: ")
        except (EOFError, KeyboardInterrupt):
            return ""
    return ""


_pinned_hosts = set()
# The rendezvous server and its relay are other machines than the host the
# fingerprint was given for: they are verified by their CA chain, never by
# (and never against) the host's pin.
_unpinned_hosts = set()


def _netloc(url):
    return urllib.parse.urlsplit(url or "").netloc.lower()


def _never_pin(url):
    if _netloc(url):
        _unpinned_hosts.add(_netloc(url))


def _pin_tls(url):
    """Trust a self-signed host once, by its pinned certificate fingerprint.

    Only the host named on the command line is pinned.
    """
    fingerprint = os.environ.get("RDPLINK_TLS_FINGERPRINT", "").strip()
    parts = urllib.parse.urlsplit(url)
    netloc = parts.netloc.lower()
    if (not fingerprint or parts.scheme != "https" or netloc in _pinned_hosts
            or netloc in _unpinned_hosts):
        return
    hostauth.install_pin(url, fingerprint)
    _pinned_hosts.add(netloc)


def _request(url, password="", method="GET", body=None, timeout=15):
    data = None
    _pin_tls(url)
    # A session obtained by challenge-response; the password is not sent.
    headers = hostauth.headers_for_url(url, password)
    if body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    request = urllib.request.Request(url, data=data, headers=headers,
                                     method=method)
    with urllib.request.urlopen(request, timeout=timeout) as response:
        return response.status, response.headers, response.read()


def _normalise_target(target, rendezvous):
    """Turn a peer ID, host:port or URL into a base URL."""
    target = (target or "").strip()
    if target.startswith(("http://", "https://")):
        return hostauth.secure_base(target)
    digits = "".join(ch for ch in target if ch.isdigit())
    if len(digits) == 9 and len(target.replace(" ", "")) == 9:
        if not rendezvous:
            from . import devices
            for addr in devices.discover(office_binary(), digits):
                return hostauth.secure_base("http://" + addr)
            raise ValueError("no device with this ID answered on the local "
                             "network; for other places pass --rendezvous")
        url = rendezvous.rstrip("/") + "/resolve?peerId=" + digits
        _never_pin(url)
        _, _, raw = _request(url, timeout=10)
        info = json.loads(raw.decode() or "{}")
        addr = str(info.get("addr") or "").strip()
        if addr:
            host, _, port = addr.rpartition(":")
            try:
                with socket.create_connection((host or addr, int(port or 80)),
                                              timeout=0.8):
                    return hostauth.secure_base("http://" + addr)
            except (OSError, ValueError):
                pass
        relay = str(info.get("url") or "").strip()
        if relay:
            # TLS ends at the relay, so the host's pin cannot apply to it.
            _never_pin(relay)
            return relay.rstrip("/")
        if addr:
            return hostauth.secure_base("http://" + addr)
        raise ValueError("the rendezvous returned no address for this peer")
    return hostauth.secure_base("http://" + _with_default_port(target))


def _with_default_port(target):
    """Add the Remote Setu port to a bare host name or address."""
    host, _, path = target.partition("/")
    if host.startswith("["):                       # [::1] or [::1]:8088
        has_port = "]:" in host
    elif host.count(":") > 1:                      # bare IPv6 address
        host, has_port = "[" + host + "]", False
    else:
        has_port = ":" in host
    if not has_port:
        host += f":{DEFAULT_PORT}"
    return host + ("/" + path if path else "")


def _reach_error(exc):
    """Explain a connection failure, with the fix when there is one."""
    text = str(exc)
    if "CERTIFICATE_VERIFY_FAILED" in text:
        if "self-signed" in text or "self signed" in text:
            text += ("\nhint: the host uses a self-signed certificate; pass the "
                     "fingerprint it printed at start with --tls-fingerprint SHA256")
        else:
            text += ("\nhint: this computer does not trust the certificate's "
                     "issuer; check the address and the system CA certificates")
    return text


def _print_json(value):
    print(json.dumps(value, indent=2, sort_keys=True))


# -- local commands ----------------------------------------------------------

def cmd_id(args):
    binary = office_binary()
    if binary:
        return _run([binary, "--id"])
    peer, alias, _ = local_identity()
    if not peer:
        print("error: no Remote Setu identity yet; run --share once or install "
              "office-rdp", file=sys.stderr)
        return 1
    print(peer)
    if alias:
        print("Alias:", alias, file=sys.stderr)
    return 0


def cmd_status(args):
    if args.status:
        return cmd_remote_status(args, args.status)

    peer, alias, path = local_identity()
    binary = office_binary()
    info = {
        "peerId": peer,
        "alias": alias,
        "identity": path,
        "configDir": CONFIG_DIR,
        "officeBinary": binary or "",
        "port": args.port,
    }
    if binary:
        try:
            out = subprocess.run([binary, "--version"], capture_output=True,
                                 text=True, timeout=10)
            info["version"] = out.stdout.strip()
        except (OSError, subprocess.SubprocessError):
            pass
    if args.json:
        _print_json(info)
        return 0
    if not peer:
        print("Not initialised yet (run `rdp-link --share`).")
        return 1
    print(f"Remote Setu ID : {peer}")
    if alias:
        print(f"Alias       : {alias}")
    print(f"Identity    : {path}")
    print(f"Port        : {info['port']}")
    print(f"Agent       : {info.get('officeBinary') or 'not found'}")
    if info.get("version"):
        print(f"Version     : {info['version']}")
    return 0


def cmd_remote_status(args, target):
    password = _password(args, prompt=True)
    try:
        base = _normalise_target(target, args.rendezvous)
        if password:
            _give_code(args, base, password)
        _, _, raw = _request(base + "/info", password, timeout=args.timeout)
    except urllib.error.HTTPError as exc:
        print(f"error: {target} -> {exc.code} {exc.reason}", file=sys.stderr)
        return 1
    except (urllib.error.URLError, OSError, ValueError) as exc:
        print(f"error: {_reach_error(exc)}", file=sys.stderr)
        return 1
    info = json.loads(raw.decode() or "{}")
    if args.json:
        _print_json(info)
        return 0
    print(f"Connected to: {base}")
    print(f"Remote Setu ID : {info.get('peerId', '?')}")
    print(f"Alias       : {info.get('alias', '?')}")
    print(f"LAN         : {info.get('lanIp', '?')}:{info.get('port', '?')}")
    print(f"WAN         : {info.get('wanIp', '?')}:{info.get('port', '?')}")
    return 0


def cmd_share(args):
    binary = office_binary()
    if not binary:
        print("error: office-rdp not found; install the package or put the "
              "agent on PATH", file=sys.stderr)
        return 1
    argv = [binary, "--host", "--port", str(args.port),
            "--display", str(args.display)]
    if args.read_only:
        argv.append("--read-only")
    if args.test_pattern:
        argv.append("--test-pattern")
    # Audio and camera are opt-in; encryption is on unless turned off.
    for flag in ("allow_audio", "allow_camera", "no_tls"):
        if getattr(args, flag, False):
            argv.append("--" + flag.replace("_", "-"))
    if args.rendezvous:
        argv += ["--rendezvous", args.rendezvous]
    if args.relay_insecure:
        argv.append("--relay-insecure")
    if args.relay_ca:
        argv += ["--relay-ca", args.relay_ca]
    if args.password_file and not args.password:
        argv += ["--password-file", args.password_file]

    if not args.password:
        print("Starting headless host:", " ".join(argv), file=sys.stderr)
        try:
            os.execv(binary, argv)
        except OSError as exc:
            print(f"error: cannot start host: {exc}", file=sys.stderr)
            return 1
        return 0

    # Keep the password off the process list: write it to a 0600 file, let the
    # agent read it at startup, and remove the file when the host exits.
    import signal
    import tempfile
    # mkstemp already creates the file for the owner only (0600 on POSIX, the
    # user's private temp directory on Windows).
    handle, path = tempfile.mkstemp(prefix="rdplink-cli-", suffix=".pw")
    process = None
    previous = None
    try:
        try:
            if hasattr(os, "fchmod"):            # not on Windows before 3.13
                os.fchmod(handle, 0o600)
            os.write(handle, args.password.encode())
        finally:
            os.close(handle)
        argv += ["--password-file", path]
        print("Starting headless host:", " ".join(argv), file=sys.stderr)
        # A plain `kill` must also stop the host and remove the file.
        try:
            previous = signal.signal(signal.SIGTERM, _raise_interrupt)
        except ValueError:                       # not the main thread
            previous = None
        process = subprocess.Popen(argv)
        return process.wait()
    except KeyboardInterrupt:
        return _stop_child(process)
    except OSError as exc:
        print(f"error: cannot start host: {exc}", file=sys.stderr)
        return 1
    finally:
        if previous is not None:
            signal.signal(signal.SIGTERM, previous)
        try:
            os.unlink(path)
        except OSError:
            pass


def _raise_interrupt(signum, frame):
    raise KeyboardInterrupt


def _stop_child(process):
    """End and reap the host after Ctrl-C or SIGTERM; returns 130."""
    if process is None:
        return 130
    try:
        process.terminate()
        process.wait(timeout=10)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait()
    except OSError:
        pass
    return 130


def cmd_delegate(args, *flags):
    binary = office_binary()
    if not binary:
        print("error: office-rdp not found", file=sys.stderr)
        return 1
    argv = [binary, *flags]
    if flags[0] == "--list-peers":
        if not args.rendezvous:
            print("error: --peers needs --rendezvous", file=sys.stderr)
            return 2
        argv.append(args.rendezvous)
    return _run(argv)


# -- guest commands ----------------------------------------------------------

def _looks_like_link_target(target):
    if "://" in target or ":" in target:
        return True
    digits = "".join(ch for ch in target if ch.isdigit())
    return len(digits) == 9 and len(target.replace(" ", "")) == 9


def cmd_connect(args, target):
    from .profiles import ProfileStore

    # Only a lookup: most targets are not profile names, so nothing is written.
    store = ProfileStore(readonly=True)
    profile = next((p for p in store.profiles
                    if p["name"].lower() == target.lower() or p["id"] == target),
                   None)
    if profile and not _looks_like_link_target(target):
        from .connection import HeadlessApp
        store.prepare()                  # log directory and askpass helper
        return HeadlessApp().connect_and_wait(profile)
    return cmd_link(args, target)


def _give_code(args, base, password):
    """Finish a login that also needs a code from an authenticator app."""
    auth = hostauth.auth_for(base, password)
    typed = getattr(args, "code", None)
    if typed:
        auth.give_code(typed)
    auth.headers()
    if auth.problem == "code" and not typed and sys.stdin.isatty():
        try:
            auth.give_code(input("Sign-in code: ").strip())
        except (EOFError, KeyboardInterrupt):
            return
        auth.headers()
    if auth.problem == "code":
        raise ValueError("wrong sign-in code" if auth.code_refused else
                         "this host needs a sign-in code; pass it with --code")
    if auth.problem == "impostor":
        raise ValueError("the host could not prove its identity; someone may "
                         "be intercepting the connection")


def cmd_link(args, target):
    password = _password(args, prompt=True)
    try:
        base = _normalise_target(target, args.rendezvous)
        _pin_tls(base)
        if password:
            _give_code(args, base, password)
        _, _, raw = _request(base + "/info", password, timeout=args.timeout)
    except urllib.error.HTTPError as exc:
        hint = " (check the password)" if exc.code == 401 else ""
        print(f"error: cannot reach {target}: {exc.code} {exc.reason}{hint}",
              file=sys.stderr)
        return 1
    except (urllib.error.URLError, OSError, ValueError) as exc:
        print(f"error: cannot reach {target}: {_reach_error(exc)}", file=sys.stderr)
        return 1

    info = json.loads(raw.decode() or "{}")
    if args.json:
        _print_json({"url": base, "info": info})
    else:
        print(f"Connected to {info.get('alias') or 'host'} "
              f"({info.get('peerId', '?')}) at {base}")

    # Each action reports 1 on success and -1 on failure; one failure fails
    # the command, whatever else succeeded.
    results = []
    if args.probe or args.save_frame:
        results.append(_fetch_frame(args, base, password))
    if args.clipboard_set is not None:
        results.append(_clipboard_set(args, base, password))
    if args.clipboard_get:
        results.append(_clipboard_get(args, base, password))
    if args.click:
        results.append(_click(args, base, password))
    if args.type_text is not None:
        results.append(_input(args, base, password,
                          {"type": "text", "text": args.type_text}))
    if args.key:
        results.append(_input(args, base, password,
                          {"type": "key", "key": args.key}))
    if args.open:
        results.append(_open_viewer(base, password))
    return 1 if any(r < 0 for r in results) else 0


def _fetch_frame(args, base, password):
    data = b""
    ctype = ""
    for path in ("/frame.jpg", "/frame.png"):
        try:
            _, headers, data = _request(base + path, password,
                                        timeout=args.timeout)
            ctype = headers.get("Content-Type", "")
            if data:
                break
        except urllib.error.HTTPError as exc:
            if exc.code in (404, 415, 503):
                continue
            print(f"error: {path} -> {exc.code} {exc.reason}", file=sys.stderr)
            return -1
        except (urllib.error.URLError, OSError) as exc:
            print(f"error: {exc}", file=sys.stderr)
            return -1
    if not data:
        print("error: the host returned no frame (screen permission?)",
              file=sys.stderr)
        return -1

    size = ""
    try:
        from PIL import Image
        import io
        with Image.open(io.BytesIO(data)) as image:
            size = f" {image.width}x{image.height}"
    except Exception:
        pass
    saved = ""
    if args.save_frame:
        path = args.save_frame
        if not os.path.splitext(path)[1]:
            path += ".png" if "png" in ctype else ".jpg"
        try:
            with open(path, "wb") as fh:
                fh.write(data)
        except OSError as exc:
            print(f"error: cannot save the frame: {exc}", file=sys.stderr)
            return -1
        saved = path
    if args.json:
        _print_json({"frame": {"bytes": len(data), "size": size.strip(),
                               "contentType": ctype, "saved": saved}})
    else:
        print(f"frame: {len(data)} bytes{size} {ctype}".rstrip())
        if saved:
            print(f"saved: {saved}")
    return 1


def _clipboard_get(args, base, password):
    try:
        _, _, raw = _request(base + "/clipboard", password, timeout=args.timeout)
    except (urllib.error.URLError, OSError) as exc:
        print(f"error: clipboard: {exc}", file=sys.stderr)
        return -1
    try:
        text = json.loads(raw.decode() or "{}").get("text", "")
    except ValueError:
        text = raw.decode(errors="replace")
    if args.json:
        _print_json({"clipboard": text})
    else:
        print(text)
    return 1


def _clipboard_set(args, base, password):
    return _input(args, base, password, {"type": "clipboard"},
                  path="/clipboard", body={"text": args.clipboard_set})


def _click(args, base, password):
    try:
        x_text, y_text = args.click.split(",", 1)
        event = {"type": "click", "x": float(x_text), "y": float(y_text),
                 "button": 1}
    except ValueError:
        print("error: --click expects X,Y", file=sys.stderr)
        return -1
    return _input(args, base, password, event)


def _input(args, base, password, event, path="/input", body=None):
    payload = body if body is not None else event
    try:
        _request(base + path, password, method="POST", body=payload,
                 timeout=args.timeout)
    except (urllib.error.URLError, OSError) as exc:
        print(f"error: {path}: {exc}", file=sys.stderr)
        return -1
    if args.json:
        key = "clipboard" if path == "/clipboard" else "input"
        _print_json({key: payload})
    return 1


def _open_viewer(base, password):
    """Launch the GUI viewer when the user explicitly asks for it."""
    try:
        from .viewer_launch import open_viewer
    except Exception as exc:  # pragma: no cover - packaging issue
        print(f"error: viewer unavailable: {exc}", file=sys.stderr)
        return -1
    if _netloc(base) in _unpinned_hosts:
        # The viewer inherits the environment; the pin is not for this URL.
        os.environ.pop("RDPLINK_TLS_FINGERPRINT", None)
    used_browser, argv = open_viewer(base, password or None)
    if used_browser:
        # The password is never put in a URL: the page asks for it.
        print("viewer: opened in the browser; enter the access password there")
    else:
        print("viewer: launched")
    return 1


# -- CLI installation --------------------------------------------------------

def _launcher_argv():
    """The command that starts this launcher (frozen app or Python script)."""
    if getattr(sys, "frozen", False):
        return [sys.executable]
    script = os.path.abspath(
        os.path.join(os.path.dirname(__file__), "..", "ubuntu_rdp_manager.py"))
    return [sys.executable, script]


def _write_wrapper(path, argv):
    import shlex
    body = ("#!/bin/sh\n"
            "exec " + " ".join(shlex.quote(part) for part in argv) +
            ' "$@"\n')
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(body)
    os.chmod(path, 0o755)


def _cli_dirs():
    override = os.environ.get("RDPLINK_CLI_BIN")
    if override:
        return [override]
    if os.name == "nt":
        return []
    return ["/usr/local/bin",
            os.path.join(os.path.expanduser("~"), ".local", "bin")]


def _agent_paths():
    """Wrappers for the Go tools that sit next to the launcher."""
    here = os.path.dirname(os.path.abspath(sys.executable))
    found = {}
    for name in ("office-rdp", "office-rdp.exe"):
        for base in (here, os.path.join(here, "tools")):
            path = os.path.join(base, name)
            if os.path.isfile(path):
                found["office-rdp"] = path
                break
    rendezvous = os.path.join(here, "tools", "office-rdp-rendezvous-arm64")
    if os.path.isfile(rendezvous):
        found["office-rdp-rendezvous"] = rendezvous
    return found


def cmd_install_cli(args):
    if os.name == "nt":
        return _install_windows_cli(remove=False)
    launcher = _launcher_argv()
    agents = _agent_paths()
    installed = []
    for directory in _cli_dirs():
        try:
            os.makedirs(directory, exist_ok=True)
            _write_wrapper(os.path.join(directory, "rdp-link"), launcher)
            installed.append(os.path.join(directory, "rdp-link"))
            for name, path in agents.items():
                _write_wrapper(os.path.join(directory, name), [path])
                installed.append(os.path.join(directory, name))
            break
        except OSError:
            continue
    if not installed:
        print("error: cannot write a CLI wrapper (try sudo, or set "
              "RDPLINK_CLI_BIN to a writable directory)", file=sys.stderr)
        return 1
    for path in installed:
        print("installed:", path)
    if installed[0].startswith("/usr/local/bin"):
        print("Open a new terminal and run: rdp-link --help")
    else:
        print("Add this directory to PATH:", os.path.dirname(installed[0]))
    return 0


def _windows_user_path(install):
    import winreg
    target = os.path.dirname(os.path.abspath(sys.executable))
    key = winreg.OpenKey(winreg.HKEY_CURRENT_USER, "Environment", 0,
                         winreg.KEY_READ | winreg.KEY_SET_VALUE)
    try:
        current, _ = winreg.QueryValueEx(key, "Path")
    except FileNotFoundError:
        current = ""
    parts = [p for p in current.split(";") if p]
    present = any(os.path.normcase(p) == os.path.normcase(target) for p in parts)
    if install and not present:
        parts.append(target)
    if not install:
        parts = [p for p in parts
                 if os.path.normcase(p) != os.path.normcase(target)]
    winreg.SetValueEx(key, "Path", 0, winreg.REG_EXPAND_SZ, ";".join(parts))
    winreg.CloseKey(key)
    try:
        import ctypes
        ctypes.windll.user32.SendMessageTimeoutW(
            0xFFFF, 0x001A, 0, ctypes.c_wchar_p("Environment"), 0x0002, 5000,
            None)
    except Exception:
        pass
    return target


def _install_windows_cli(remove):
    if not getattr(sys, "frozen", False):
        print("error: --install-cli must be run from the installed "
              "rdp-link.exe", file=sys.stderr)
        return 1
    target = _windows_user_path(install=not remove)
    action = "removed from" if remove else "added to"
    print(f"{target} {action} the user PATH")
    print("Open a new terminal for the change to take effect.")
    return 0


def cmd_uninstall_cli(args):
    if os.name == "nt":
        return _install_windows_cli(remove=True)
    removed = 0
    for directory in _cli_dirs():
        for name in ("rdp-link", "office-rdp", "office-rdp-rendezvous"):
            path = os.path.join(directory, name)
            try:
                os.unlink(path)
                print("removed:", path)
                removed += 1
            except OSError:
                pass
    if not removed:
        print("nothing to remove")
    return 0


# -- legacy profile commands -------------------------------------------------

def cmd_list(args):
    from .profiles import ProfileStore
    from .connection import ConnectionController
    store = ProfileStore(readonly=True)
    ctl = ConnectionController(None)
    for profile in store.profiles:
        mark = "*" if ctl.is_active(profile["id"]) else " "
        print(f"{mark} {profile['name']:<24} "
              f"{profile['username']}@{profile['host']}:{profile['port']}")
    return 0


def cmd_connect_profile(args, name):
    from .profiles import ProfileStore
    from .connection import HeadlessApp
    store = ProfileStore()
    profile = next((p for p in store.profiles
                    if p["name"].lower() == name.lower() or p["id"] == name),
                   None)
    if not profile:
        names = ", ".join(p["name"] for p in store.profiles) or "(none)"
        print(f"error: no profile named {name!r}. Profiles: {names}",
              file=sys.stderr)
        return 1
    return HeadlessApp().connect_and_wait(profile)


# -- parser ------------------------------------------------------------------

def build_parser():
    parser = ArgumentParser(
        prog="rdp-link",
        description="Remote Setu headless CLI — share, connect and inspect from "
                    "a terminal without a GUI.")
    parser.add_argument("--version", "-V", action="store_true",
                        help="print the version and exit")
    parser.add_argument("--id", action="store_true",
                        help="print this device's 9-digit Remote Setu ID")
    parser.add_argument("--install-cli", action="store_true",
                        help="install the rdp-link command on PATH")
    parser.add_argument("--uninstall-cli", action="store_true",
                        help="remove the installed rdp-link command")
    parser.add_argument("--status", nargs="?", const="", metavar="TARGET",
                        help="show local status, or the status of TARGET")
    parser.add_argument("--share", action="store_true",
                        help="run the screen-sharing host agent (headless)")
    parser.add_argument("--connect", metavar="TARGET",
                        help="connect to a peer ID, host:port or URL")
    parser.add_argument("--connect-profile", metavar="NAME",
                        help="connect to a legacy FreeRDP profile")
    parser.add_argument("--list", action="store_true",
                        help="list legacy FreeRDP profiles")
    parser.add_argument("--doctor", action="store_true",
                        help="run host capture/input diagnostics")
    parser.add_argument("--displays", action="store_true",
                        help="list capturable displays")
    parser.add_argument("--peers", action="store_true",
                        help="list rendezvous peers (needs --rendezvous)")
    parser.add_argument("--probe", action="store_true",
                        help="fetch one frame and print its size")
    parser.add_argument("--save-frame", metavar="PATH",
                        help="save one frame to PATH")
    parser.add_argument("--clipboard-get", action="store_true",
                        help="print the host clipboard")
    parser.add_argument("--clipboard-set", metavar="TEXT",
                        help="write TEXT to the host clipboard")
    parser.add_argument("--click", metavar="X,Y",
                        help="click at host screen coordinates")
    parser.add_argument("--type", dest="type_text", metavar="TEXT",
                        help="type TEXT on the host")
    parser.add_argument("--key", metavar="KEY",
                        help="press a key or special key (enter, tab, …)")
    parser.add_argument("--open", action="store_true",
                        help="also open the GUI viewer")
    parser.add_argument("--json", action="store_true",
                        help="print machine-readable JSON")
    parser.add_argument("--password", metavar="PW",
                        help="access password (prefer --password-file or "
                             "RDPLINK_PASSWORD)")
    parser.add_argument("--password-file", metavar="FILE",
                        help="read the access password from FILE")
    parser.add_argument("--rendezvous", metavar="URL",
                        help="rendezvous server for 9-digit peer IDs")
    parser.add_argument("--tls-fingerprint", metavar="SHA256",
                        help="trust an https host with a self-signed "
                             "certificate by the fingerprint it prints at "
                             "start-up (also RDPLINK_TLS_FINGERPRINT)")
    parser.add_argument("--port", type=int, default=DEFAULT_PORT,
                        help=f"host port for --share (default {DEFAULT_PORT})")
    parser.add_argument("--display", type=int, default=0,
                        help="display index to capture (default 0)")
    parser.add_argument("--read-only", action="store_true",
                        help="start the host in view-only mode")
    parser.add_argument("--test-pattern", action="store_true",
                        help="stream a synthetic pattern instead of the screen")
    parser.add_argument("--allow-audio", action="store_true",
                        help="with --share: let guests listen to this machine")
    parser.add_argument("--allow-camera", action="store_true",
                        help="with --share: let guests watch this machine's camera")
    parser.add_argument("--code", metavar="DIGITS",
                        help="sign-in code from your authenticator app, when "
                             "the host asks for one")
    parser.add_argument("--two-factor", choices=("on", "off", "status"),
                        help="ask guests for a code from an authenticator app")
    parser.add_argument("--no-tls", action="store_true",
                        help="with --share: also accept unencrypted "
                             "connections (trusted networks only)")
    parser.add_argument("--tls", action="store_true", help=SUPPRESS)
    parser.add_argument("--relay-insecure", action="store_true",
                        help="skip relay TLS verification (testing only)")
    parser.add_argument("--relay-ca", metavar="FILE",
                        help="custom CA bundle for the relay")
    parser.add_argument("--timeout", type=float, default=15,
                        help="HTTP timeout in seconds (default 15)")
    return parser


def main(argv=None):
    parser = build_parser()
    args = parser.parse_args(argv)
    if getattr(args, "tls_fingerprint", None):
        # Exported so the viewer process started by --connect inherits it.
        os.environ["RDPLINK_TLS_FINGERPRINT"] = args.tls_fingerprint

    if args.version:
        from . import __version__
        print(f"Remote Setu {__version__}")
        return 0
    if args.id:
        return cmd_id(args)
    if args.install_cli:
        return cmd_install_cli(args)
    if args.uninstall_cli:
        return cmd_uninstall_cli(args)
    if args.share:
        return cmd_share(args)
    if args.two_factor:
        return cmd_delegate(args, "--two-factor", args.two_factor)
    if args.doctor:
        return cmd_delegate(args, "--doctor")
    if args.displays:
        return cmd_delegate(args, "--displays")
    if args.peers:
        return cmd_delegate(args, "--list-peers")
    if args.list:
        return cmd_list(args)
    if args.connect_profile:
        return cmd_connect_profile(args, args.connect_profile)
    if args.status is not None:
        return cmd_status(args)
    if args.connect:
        return cmd_connect(args, args.connect)

    remote = (args.probe or args.save_frame or args.clipboard_get
              or args.clipboard_set is not None or args.click
              or args.type_text is not None or args.key)
    if remote:
        print("error: add --connect TARGET to use remote options",
              file=sys.stderr)
        return 2
    parser.print_help()
    return 0
