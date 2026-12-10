"""Zero-setup host side: push receiver scripts to the Linux host over SSH.

No SSH libraries — uses the system `ssh` and `tar` binaries. The install runs in
a visible terminal window so the user can answer sudo prompts; after that
the receivers run as systemd services and no setup is ever needed again.
"""

import os
import re
import shlex
import subprocess
import tempfile

from .paths import receiver_script, IS_MAC

# Host names, IPv4 and bracket-less IPv6 literals; never a leading dash.
_HOST_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:-]{0,252}$")
# A login name, optionally Windows/AD style: DOMAIN\user or user@domain.
_NAME = r"[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}"
_USER_RE = re.compile(
    r"^(?:[A-Za-z0-9][A-Za-z0-9.-]{0,62}\\)?" + _NAME +
    r"\$?(?:@[A-Za-z0-9][A-Za-z0-9.-]{0,62})?$")

CAMERA_SCRIPT = "camera-receiver.sh"
MIC_SCRIPT = "mic-receiver.sh"

# Runs on the host: unpack the scripts into a fresh private directory and
# print its name. A fixed /tmp path could be pre-created (or swapped for a
# symlink) by another user of the host before sudo runs the script.
_REMOTE_UNPACK = ('umask 077; d=$(mktemp -d "${TMPDIR:-/tmp}/rdp-link-setup.XXXXXXXXXX") '
                  '&& tar -xf - -C "$d" && echo "$d"')
# Runs on the host with a terminal, so sudo can ask for the password.
_REMOTE_INSTALL = ('sudo -v; bash "$d/camera-receiver.sh" --install; '
                   'bash "$d/mic-receiver.sh" --install; rm -rf "$d"')


def setup_command(host, username=None, ssh_port=None):
    """Shell one-liner that installs both receivers on `host`.

    `ssh_port` is the SSH listener (default 22). It is NEVER derived from
    the RDP port — the two are unrelated services (bug in v4.4: profiles on
    an alternate RDP port broke SSH setup)."""
    host = str(host or "").strip()
    username = str(username or "").strip()
    # The command is run by a shell, and profiles can be imported or edited
    # by hand: only accept values that are plainly a host, a user and a port.
    if not _HOST_RE.match(host):
        raise ValueError(f"not a valid host name or address: {host!r}")
    if username and not _USER_RE.match(username):
        raise ValueError(f"not a valid user name: {username!r}")
    port = str(ssh_port).strip() if ssh_port else ""
    if port and not (port.isdigit() and 0 < int(port) < 65536):
        raise ValueError(f"not a valid SSH port: {ssh_port!r}")
    # The user goes in with -l, so a DOMAIN\user or user@domain name is never
    # mistaken for part of the host; shlex.quote keeps the backslash literal.
    login = f"-l {shlex.quote(username)} " if username else ""
    ssh = (f"ssh -o ConnectTimeout=8 {f'-p {port} ' if port else ''}"
           f"{login}")
    target = shlex.quote(host)
    camera = receiver_script(CAMERA_SCRIPT)
    mic = receiver_script(MIC_SCRIPT)
    # COPYFILE_DISABLE keeps macOS tar from adding ._* resource-fork entries.
    pack = (f"COPYFILE_DISABLE=1 tar -cf - -C {shlex.quote(os.path.dirname(camera))} "
            f"{shlex.quote(os.path.basename(camera))} "
            f"-C {shlex.quote(os.path.dirname(mic))} "
            f"{shlex.quote(os.path.basename(mic))}")
    # The directory name comes back from the host; it is only used when it is
    # a plain path, and it is passed on inside single quotes. A failed check
    # ends with `false`, not `exit`: the command may be pasted into a shell.
    check = ('case "$d" in /*rdp-link-setup.*) ;; *) d= ;; esac; '
             'case "$d" in *[!A-Za-z0-9._/-]*) d= ;; esac; '
             '[ -n "$d" ] || { echo "Could not create a private directory '
             'on the host." >&2; false; }')
    install = shlex.quote("d='") + '"$d"' + shlex.quote("'; " + _REMOTE_INSTALL)
    return (f"d=$({pack} | {ssh}{target} {shlex.quote(_REMOTE_UNPACK)} | tail -n 1) && "
            f"{{ {check}; }} && "
            f"{ssh}-tt {target} {install}")


def _applescript_string(text):
    return '"' + text.replace("\\", "\\\\").replace('"', '\\"') + '"'


def open_terminal(cmd):
    """Run `cmd` in a visible terminal window; returns True when launched."""
    try:
        # Write the (possibly quote-heavy) command to a temp script so the
        # terminal launcher never has to parse embedded quotes/semicolons.
        # mkstemp gives a private, unpredictable name: a fixed path in the
        # shared temp directory could be pre-created by another local user.
        fd, script_path = tempfile.mkstemp(prefix="rdp-link-host-setup-",
                                           suffix=".sh")
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            f.write("#!/bin/sh\n" + cmd + "\n")
        os.chmod(script_path, 0o700)
        launch = f"bash {shlex.quote(script_path)}"
        if IS_MAC:
            subprocess.run(
                ["osascript", "-e",
                 'tell application "Terminal"\n'
                 f'do script {_applescript_string(launch)}\n'
                 'activate\nend tell'],
                check=True, capture_output=True, timeout=10)
            return True
        for term, style in (("gnome-terminal", ["--"]),
                            ("konsole", ["-e"]),
                            ("x-terminal-emulator", ["-e"]),
                            ("xterm", ["-e"])):
            from shutil import which
            exe = which(term)
            if exe:
                # Each word is its own argument: gnome-terminal execs argv
                # directly and fails on a single "bash /path" string.
                subprocess.Popen([exe] + style + ["bash", script_path],
                                 stdout=subprocess.DEVNULL,
                                 stderr=subprocess.DEVNULL)
                return True
    except (OSError, subprocess.SubprocessError, subprocess.TimeoutExpired):
        pass
    return False


def deploy_receivers(profile):
    """Open a terminal that installs the receivers on the profile's host."""
    try:
        cmd = setup_command(profile["host"], profile.get("username"),
                            ssh_port=profile.get("sshPort"))
    except ValueError:
        return False
    return open_terminal(cmd)


def copy_setup_command(profile) -> str:
    return setup_command(profile["host"], profile.get("username"),
                         ssh_port=profile.get("sshPort"))


def receiver_health_hint(host):
    """Manual diagnostic command shown when handshake fails."""
    return (f"ssh {shlex.quote(str(host))} -- '/usr/local/bin/ubuntu-rdp-camera-receiver "
            f"--check || ~/camera-receiver.sh --check'")
