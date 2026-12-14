"""Screen-sharing host process helpers (no Tk, so they can be tested)."""

import os
import re
import secrets
import signal
import subprocess
import sys
import time

# No look-alikes (0/O, 1/I/L): the password is read off one screen and typed
# on another. 12 of 31 symbols is about 59 bits.
_ALPHABET = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
PASSWORD_FILE = os.path.join(os.path.expanduser("~"), ".config", "office-rdp",
                             "host-password")


def random_password():
    """A short password such as 7KQM-3XWP-9HTD."""
    chars = [secrets.choice(_ALPHABET) for _ in range(12)]
    return "-".join("".join(chars[i:i + 4]) for i in (0, 4, 8))


def failure_reason(log, port):
    """Turn the host's log into one sentence for the user."""
    low = log.lower()
    if "address already in use" in low or "only one usage of each socket" in low:
        return f"Port {port} is already in use. Close the other program or change the port."
    if "permission denied" in low and "listen" in low:
        return f"Port {port} is not allowed. Pick a number above 1024."
    lines = [line.strip() for line in log.splitlines() if line.strip()]
    errors = [line for line in lines if re.match(r"(serve|capture|cannot|panic|flag)\b", line)]
    if errors:
        return f"Sharing stopped: {errors[-1][:160]}"
    return "Sharing stopped unexpectedly."


def parse_leftovers(ps_output, uid, own_pid=None):
    """PIDs of hosts started by a window that no longer exists.

    The login service also has no parent, but it uses a different password
    file, so it is never matched."""
    found = []
    for line in ps_output.splitlines():
        parts = line.strip().split(None, 3)
        if len(parts) < 4:
            continue
        pid, ppid, owner, command = parts
        if not (pid.isdigit() and ppid == "1" and owner == str(uid)):
            continue
        if ("office-rdp" in command and " --host " in command
                and f"--password-file {PASSWORD_FILE}" in command
                and int(pid) != own_pid):
            found.append(int(pid))
    return found


def find_leftovers(own_pid=None):
    if sys.platform == "win32":
        return []
    try:
        out = subprocess.run(["ps", "-axwwo", "pid=,ppid=,uid=,command="],
                             capture_output=True, text=True, timeout=5).stdout
    except (OSError, subprocess.SubprocessError):
        return []
    return parse_leftovers(out, os.getuid(), own_pid)


def stop(pids, wait_s=5):
    """Stop leftover hosts; True when all of them are gone."""
    for pid in pids:
        try:
            os.kill(pid, signal.SIGTERM)
        except OSError:
            pass
    deadline = time.time() + wait_s
    while time.time() < deadline:
        if not set(pids) & set(find_leftovers()):
            return True
        time.sleep(0.1)
    return False
