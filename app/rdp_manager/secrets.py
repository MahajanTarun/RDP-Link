"""Secret storage with zero dependencies.

- macOS: Keychain (generic password). Passwords saved by 0.2.1 and earlier
  sit under an older service name; store_get() moves them across.
- Linux: `secret-tool` (libsecret) when available; otherwise a 0600 JSON
  file under the config dir (documented plaintext fallback).
- The fallback is never silent: store_set() returns STORED_FILE when the
  password went to that file, and the UI says so.

Hex scheme (fixes a macOS 26 quirk): `security -w` prints NON-ASCII stored
passwords hex-encoded, corrupting them on read. We now always store
"hex:" + hexdump; reads transparently decode the prefix and fall back to
raw values for passwords written by v3.
"""

import json
import os
import subprocess
import sys

from . import LEGACY_SECRET_SERVICES, SECRET_SERVICE
from .paths import (ASKPASS_PATH, LEGACY_ASKPASS_PATH, SUPPORT_DIR,
                    ensure_dirs)

IS_MAC = sys.platform == "darwin"

_SECRETS_FILE = os.path.join(SUPPORT_DIR, "secrets.json")
_HEX = "hex:"


# --------------------------------------------------------------- low level --

def _security(*args):
    try:
        return subprocess.run(["/usr/bin/security", *args], capture_output=True)
    except OSError:
        return None


# `security -i` reads one command per line; longer lines are cut off.
_SECURITY_LINE_MAX = 4000


def _security_quote(value):
    """Quote one argument for the `security -i` command reader."""
    value = str(value)
    if any(ch in value for ch in "\n\r\0"):
        raise ValueError("control character in a keychain argument")
    return '"' + value.replace("\\", "\\\\").replace('"', '\\"') + '"'


def _security_stdin(*args):
    """Run one `security` command with its arguments on STDIN.

    Anything on a command line is readable by every local user through `ps`
    for as long as the process lives; standard input is not.
    """
    try:
        line = " ".join(_security_quote(a) for a in args) + "\n"
    except ValueError:
        return None
    data = line.encode("utf-8")
    if len(data) > _SECURITY_LINE_MAX:
        return None
    try:
        return subprocess.run(["/usr/bin/security", "-i"], input=data,
                              capture_output=True)
    except OSError:
        return None


def _secret_tool(*args, input_bytes=None):
    """secret-tool reads the secret from STDIN when storing — must be piped."""
    try:
        return subprocess.run(["secret-tool", *args], capture_output=True,
                              input=input_bytes)
    except OSError:
        return None


def _file_read(account):
    try:
        with open(_SECRETS_FILE, "r", encoding="utf-8") as f:
            return json.load(f).get(account)
    except (OSError, ValueError, AttributeError):
        return None


def _file_write(account, secret_hex):
    if secret_hex is not None:
        ensure_dirs()
    data = {}
    try:
        with open(_SECRETS_FILE, "r", encoding="utf-8") as f:
            data = json.load(f)
    except (OSError, ValueError):
        data = {}
    if not isinstance(data, dict):
        data = {}
    if secret_hex is None:
        if account not in data:
            return                      # nothing to delete: write nothing
        data.pop(account)
    else:
        data[account] = secret_hex
    tmp = _SECRETS_FILE + ".tmp"
    # Created 0600 from the start: writing with the default umask and fixing
    # the mode afterwards leaves the passwords world-readable for a moment.
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        json.dump(data, f)
    os.replace(tmp, _SECRETS_FILE)
    try:
        os.chmod(_SECRETS_FILE, 0o600)
    except OSError:
        pass


# ----------------------------------------------------------------- public --

# Where store_set() put the password. All three are truthy, so
# `if store_set(...)` still means "saved"; compare with STORED_FILE to tell
# the user that no keychain was available.
STORED_KEYCHAIN = "keychain"       # macOS Keychain
STORED_KEYRING = "keyring"         # libsecret (GNOME Keyring, KWallet, ...)
STORED_FILE = "file"               # 0600 file in the config dir, NOT encrypted


def secrets_file():
    """Path of the plaintext fallback file (for messages to the user)."""
    return _SECRETS_FILE


def store_set(account, password, allow_file=True):
    """Store a password (as hex+prefix) and say where it went.

    Returns STORED_KEYCHAIN, STORED_KEYRING or STORED_FILE, or "" when the
    password was not stored. STORED_FILE is the unencrypted fallback: callers
    that show a UI must tell the user, or pass allow_file=False to refuse it.
    """
    blob = _HEX + password.encode("utf-8").hex()
    if IS_MAC:
        # The secret travels on stdin, never on the command line.
        r = _security_stdin("add-generic-password", "-s", SECRET_SERVICE,
                            "-a", account, "-w", blob, "-U")
        if r is not None and r.returncode == 0:
            _file_write(account, None)      # drop an older plaintext copy
            return STORED_KEYCHAIN
    else:
        r = _secret_tool("store", "service", "rdp-link",
                         "username", account, input_bytes=(blob + "\n").encode())
        if r is not None and r.returncode == 0:
            _file_write(account, None)
            return STORED_KEYRING
    if not allow_file:
        return ""
    try:
        _file_write(account, blob)
    except OSError:
        return ""
    return STORED_FILE


def apply_save_choice(account, save, password=None):
    """Honour the "Save password" box of a profile.

    Unchecked: nothing is stored and a previously saved password is deleted.
    Checked: a newly typed password (not None) is stored. Returns the
    store_set() result, or None when nothing had to be written.
    """
    if not save:
        store_delete(account)
        return None
    if password is None:
        return None
    return store_set(account, password)


def _keychain_read(service, account):
    r = _security("find-generic-password", "-s", service, "-a", account, "-w")
    if r is None or r.returncode != 0:
        return None
    out = r.stdout.decode("utf-8", "replace")
    return out[:-1] if out.endswith("\n") else out


def _decode(raw):
    if raw.startswith(_HEX):
        try:
            return bytes.fromhex(raw[len(_HEX):]).decode("utf-8")
        except (ValueError, UnicodeDecodeError):
            return None
    return raw  # legacy v3 item (raw ASCII)


def _migrate_legacy_keychain(account):
    """Move a password saved under an older service name to SECRET_SERVICE.

    Returns the password or None. The old item is removed only after the
    new one was written, so a failed write loses nothing.
    """
    for service in LEGACY_SECRET_SERVICES:
        raw = _keychain_read(service, account)
        if raw is None:
            continue
        password = _decode(raw)
        if password is None:
            continue
        r = _security_stdin("add-generic-password", "-s", SECRET_SERVICE,
                            "-a", account, "-w",
                            _HEX + password.encode("utf-8").hex(), "-U")
        if r is not None and r.returncode == 0:
            _security("delete-generic-password", "-s", service, "-a", account)
        return password
    return None


def store_get(account):
    """Return the password or None."""
    raw = None
    if IS_MAC:
        raw = _keychain_read(SECRET_SERVICE, account)
        if raw is None:
            migrated = _migrate_legacy_keychain(account)
            if migrated is not None:
                return migrated
    else:
        r = _secret_tool("lookup", "service", "rdp-link",
                         "username", account)
        if r is not None and r.returncode == 0 and r.stdout.strip():
            raw = r.stdout.decode("utf-8", "replace").strip()
    if raw is None:
        raw = _file_read(account)
    if raw is None:
        return None
    return _decode(raw)


def store_has(account):
    return store_get(account) is not None


def store_delete(account):
    if IS_MAC:
        for service in (SECRET_SERVICE, *LEGACY_SECRET_SERVICES):
            _security("delete-generic-password", "-s", service, "-a", account)
    else:
        # Without this a deleted profile's password stays in the keyring.
        _secret_tool("clear", "service", "rdp-link", "username", account)
    try:
        _file_write(account, None)
    except OSError:
        pass


# ---------------------------------------------------------------- askpass --

def install_askpass():
    """Write the askpass helper (fallback for FreeRDP builds without
    /from-stdin support). Decodes the hex: scheme; xxd with perl fallback."""
    script = """#!/bin/zsh
set -e
PROFILE_ID="${RDP_PROFILE_ID:-}"
[[ -n "$PROFILE_ID" ]] || exit 1
VAL=$(/usr/bin/security find-generic-password -s "%s" -a "$PROFILE_ID" -w)
case "$VAL" in
  hex:*) PRINTED=${VAL#hex:}
         { /usr/bin/xxd -r -p 2>/dev/null || /usr/bin/perl -ne 'print pack("H*", $_)' ; } <<< "$PRINTED" ;;
  *)     print -r -- "$VAL" ;;
esac
""" % SECRET_SERVICE
    try:
        ensure_dirs()
        os.makedirs(os.path.dirname(ASKPASS_PATH), mode=0o700, exist_ok=True)
        fd = os.open(ASKPASS_PATH, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o700)
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            f.write(script)
        os.chmod(ASKPASS_PATH, 0o700)
        if LEGACY_ASKPASS_PATH != ASKPASS_PATH and os.path.exists(LEGACY_ASKPASS_PATH):
            os.unlink(LEGACY_ASKPASS_PATH)   # old copy at a path with a space
    except OSError:
        pass
