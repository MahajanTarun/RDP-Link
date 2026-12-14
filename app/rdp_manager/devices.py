"""Saved devices: set up once, then connect with one click.

A device is remembered by its Remote Setu ID and by every address it has been
reached at. Connecting tries all of them together with a search on the local
network, so it does not matter whether the device is on Wi-Fi or on a cable
today, or whether the router has given it another address. The relay is the
last resort.

The password is kept by secrets.py (Keychain or keyring). A device counts as
found only when it accepts that password, so another machine that now has the
old address is passed over.
"""

import concurrent.futures
import json
import socket
import subprocess
import time
import urllib.parse
import urllib.request
import uuid

from . import hostauth, secrets

MAX_ADDRESSES = 6
DEFAULT_PORT = 8088


class NotFound(Exception):
    """No address of the device answered with the saved password."""


def account(device):
    """Name of the device's password in the password store."""
    return "link:" + device["id"]


def digits(text):
    return "".join(c for c in str(text or "") if c.isdigit())


def normalise(address):
    """host:port; an https:// or relay address keeps its full URL."""
    text = (address or "").strip().rstrip("/")
    if text.count(":") > 1 and "[" not in text and "://" not in text:
        text = f"[{text}]"               # a bare IPv6 address
    parts = urllib.parse.urlsplit(text if "://" in text else "//" + text)
    if parts.scheme == "https" or ("://" in text and parts.path):
        return text
    try:
        port = parts.port
    except ValueError:
        port = None
    host = parts.hostname or ""
    if not host:
        return ""
    return f"[{host}]:{port or DEFAULT_PORT}" if ":" in host \
        else f"{host}:{port or DEFAULT_PORT}"


def clean(items):
    """Valid devices from the settings file, whatever it contains."""
    out = []
    for item in items if isinstance(items, list) else []:
        if not isinstance(item, dict) or not item.get("id"):
            continue
        out.append({
            "id": str(item["id"]),
            "name": str(item.get("name") or "Device"),
            "peerId": digits(item.get("peerId")),
            "addresses": [str(a) for a in item.get("addresses") or []
                          if isinstance(a, str)][:MAX_ADDRESSES],
            "relay": str(item.get("relay") or ""),
        })
    return out


def new(name, address="", peer_id="", relay=""):
    device = {"id": uuid.uuid4().hex, "name": name.strip() or "Device",
              "peerId": digits(peer_id), "addresses": [], "relay": relay.strip()}
    if address:
        remember_address(device, address)
    return device


def remember_address(device, address):
    """Put an address that worked first. Reports whether anything changed."""
    address = normalise(address)
    if not address:
        return False
    before = list(device["addresses"])
    device["addresses"] = ([address] + [a for a in before if a != address])[:MAX_ADDRESSES]
    return device["addresses"] != before


def discover(binary, peer_id):
    """Addresses a device announces on the local network right now."""
    if not binary or not peer_id:
        return []
    try:
        out = subprocess.run([binary, "--find", peer_id], capture_output=True,
                             text=True, timeout=8).stdout
        return [str(f["addr"]) for f in json.loads(out)]
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError):
        return []


def _open_port(address, timeout=1.2):
    """Seconds a connection takes, or None when nothing answers."""
    parts = urllib.parse.urlsplit(address if "://" in address else "//" + address)
    port = parts.port or (443 if parts.scheme == "https" else 80)
    started = time.monotonic()
    try:
        with socket.create_connection((parts.hostname, port), timeout=timeout):
            return time.monotonic() - started
    except (OSError, ValueError, UnicodeError):
        return None


def check(base, password):
    """(accepted, peer ID) of the host at a base URL.

    A host that asks for a sign-in code has accepted the password already.
    """
    auth = hostauth.HostAuth(base, password)
    headers = auth.headers()
    if auth.problem == "code":
        return True, ""
    if not headers:
        return False, ""
    try:
        request = urllib.request.Request(auth.base + "/info", headers=headers)
        with urllib.request.urlopen(request, timeout=5) as response:
            return True, digits(json.load(response).get("peerId"))
    except (OSError, ValueError, AttributeError):
        return False, ""


def _relay_base(device):
    if not device["relay"] or not device["peerId"]:
        return ""
    url = device["relay"].rstrip("/") + "/resolve?peerId=" + device["peerId"]
    try:
        with urllib.request.urlopen(url, timeout=6) as response:
            return str(json.load(response).get("url") or "").rstrip("/")
    except (OSError, ValueError, AttributeError):
        return ""


def find(device, password, binary=None):
    """Base URL where the device accepts the password.

    Updates the device's addresses and ID when they have changed. Blocking:
    call it off the Tk thread.
    """
    tried = set()

    def attempt(addresses):
        fresh = [a for a in dict.fromkeys(map(normalise, addresses))
                 if a and a not in tried]
        tried.update(fresh)
        if not fresh:
            return ""
        with concurrent.futures.ThreadPoolExecutor(len(fresh)) as pool:
            delays = list(pool.map(_open_port, fresh))
        answered = sorted((d, a) for d, a in zip(delays, fresh) if d is not None)
        for _delay, address in answered:
            try:
                base = hostauth.secure_base(
                    address if "://" in address else "http://" + address)
                accepted, peer_id = check(base, password)
            except (OSError, ValueError):
                continue
            if accepted:
                remember_address(device, address)
                if peer_id:
                    device["peerId"] = peer_id
                return base
        return ""

    pool = concurrent.futures.ThreadPoolExecutor(1)
    search = pool.submit(discover, binary, device["peerId"])
    pool.shutdown(wait=False)        # a known address need not wait for it
    base = attempt(device["addresses"]) or attempt(search.result())
    if base:
        return base
    base = _relay_base(device)
    if base and check(base, password)[0]:
        return base
    raise NotFound(device["name"])


def load_password(device):
    return secrets.store_get(account(device)) or ""


def save_password(device, password):
    return secrets.store_set(account(device), password)


def forget(device):
    secrets.store_delete(account(device))
