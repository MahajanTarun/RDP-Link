"""Profile storage + schema migration (v1/v2/v3 -> v4)."""

import json
import os
import re
import time
import uuid

from .paths import PROFILES_FILE, ensure_dirs

# Per-device routing options. "native" (raw RDP /microphone) is mic-only.
ROUTES = {
    "audio": ("host", "remote"),
    "mic": ("host", "native", "remote"),
    "camera": ("host", "remote"),
}
ROUTE_LABELS = {
    "host": "This computer",
    "native": "Native RDP microphone (xrdp 0.10+)",
    "remote": "Remote PC's own device",
}

DEFAULTS = {
    "port": "3389",
    "smartSizing": True,
    "savePassword": False,
    "audio": "host",
    "mic": "host",
    "camera": "remote",
    "camDevice": "0",
    "clipboard": True,
    "fileTransfer": True,
    "stdinPass": True,
    "certTofu": True,
    "keyboard": "auto",
    "mouseScroll": "auto",
    "scroll": "auto",
}

SCROLL_CHOICES = ("auto", "natural", "traditional")


def default_profiles():
    return [{
        "id": str(uuid.uuid4()),
        "name": "Ubuntu PC",
        "host": "192.168.1.10",
        "port": "3389",
        "username": "user",
        "smartSizing": True,
        "savePassword": False,
        "audio": "host",
        "mic": "host",
        "camera": "remote",
        "camDevice": "0",
        "clipboard": True,
        "fileTransfer": True,
        "stdinPass": True,
        "certTofu": True,
        "keyboard": "auto",
        "mouseScroll": "auto",
        "scroll": "auto",
    }]


def normalize(p):
    """Validate one profile dict; migrate legacy keys; fill defaults."""
    p = dict(p)
    # Hand-written or imported profiles may lack the identity fields every
    # reader indexes (p["id"], p["name"], ...). Fill them without writing:
    # the id is derived from the entry, so it is the same on every load.
    for key in ("name", "host", "username"):
        value = p.get(key)
        p[key] = "" if value is None else str(value).strip()
    if not str(p.get("id") or "").strip():
        p["id"] = str(uuid.uuid5(uuid.NAMESPACE_URL, "rdp-link-profile:" + "\x1f".join(
            (p["name"], p["host"], p["username"], str(p.get("port") or "")))))
    else:
        p["id"] = str(p["id"]).strip()
    had_mouse_scroll = "mouseScroll" in p
    # migrate legacy boolean device flags (v1/v2) into route strings
    if "audio" not in p:
        p["audio"] = "host" if p.get("audioOut", True) else "remote"
    if "mic" not in p:
        p["mic"] = "host" if p.get("microphone", p.get("micBridge", True)) else "remote"
    for legacy in ("audioOut", "microphone", "micBridge"):
        p.pop(legacy, None)
    for key, val in DEFAULTS.items():
        if p.get(key) is None:
            p[key] = val
        p.setdefault(key, val)
    if not (p["keyboard"] == "auto"
            or re.fullmatch(r"0x[0-9A-Fa-f]+", str(p["keyboard"]))):
        p["keyboard"] = "auto"

    # Mouse/trackpad scroll direction. `scroll` is an older alias; keep both
    # keys in sync so hand-written profiles continue to work.
    if not had_mouse_scroll and p.get("scroll") in SCROLL_CHOICES:
        p["mouseScroll"] = p["scroll"]
    raw_scroll = str(p.get("mouseScroll", "auto")).strip().lower()
    if raw_scroll in ("natural", "true", "yes", "on", "1", "local"):
        scroll = "natural"
    elif raw_scroll in ("traditional", "normal", "false", "no", "off", "0",
                        "inverted", "reverse"):
        scroll = "traditional"
    else:
        scroll = "auto"
    p["mouseScroll"] = scroll
    p["scroll"] = scroll

    for key, allowed in ROUTES.items():
        if p[key] in allowed:
            continue
        if p[key] is True:                 # legacy boolean leaking through
            p[key] = "host"
        elif p[key] is False:
            p[key] = "remote"
        elif key == "mic" and p[key] == "host":
            p[key] = "host"
        else:
            p[key] = DEFAULTS[key]         # e.g. "native" on audio/camera
    # port sanity
    port = str(p["port"]).strip()
    p["port"] = port if port.isdigit() and 0 < int(port) < 65536 else "3389"
    return p


class ProfileStore:
    """Loads/saves profiles.json atomically; migrations on load.

    `readonly=True` is for callers that only look profiles up (the CLI's
    --list and --connect): loading then creates no directory, installs no
    helper and never writes or renames profiles.json.
    """

    def __init__(self, path=None, readonly=False):
        self.path = path or PROFILES_FILE
        self.readonly = readonly
        if not readonly:
            self.prepare()
        try:
            with open(self.path, "r", encoding="utf-8") as f:
                raw = json.load(f)
            if not isinstance(raw, list):
                raise ValueError("profiles.json is not a list")
            self.profiles = [normalize(p) for p in raw if isinstance(p, dict)]
        except FileNotFoundError:
            self.profiles = default_profiles()
            if not readonly:
                self.save()
        except (OSError, ValueError, TypeError, KeyError, AttributeError):
            self.profiles = default_profiles()
            if readonly:
                return
            # A damaged file is kept aside, never overwritten: one stray
            # comma must not cost the user every saved connection.
            try:
                os.replace(self.path,
                           f"{self.path}.corrupt-{int(time.time())}")
            except OSError:
                pass
            self.save()

    def prepare(self):
        """Create the support directories and the askpass helper (writes)."""
        ensure_dirs()
        self._install_askpass()

    @staticmethod
    def _install_askpass():
        from .secrets import install_askpass
        install_askpass()

    def save(self):
        if self.readonly:
            raise RuntimeError("this ProfileStore was opened read-only")
        tmp = self.path + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(self.profiles, f, indent=2)
        os.replace(tmp, self.path)

    def find(self, profile_id):
        for p in self.profiles:
            if p["id"] == profile_id:
                return p
        return None

    def upsert(self, profile):
        existing = self.find(profile["id"])
        if existing is not None:
            self.profiles[self.profiles.index(existing)] = profile
        else:
            self.profiles.append(profile)
        self.save()

    def remove(self, profile_id):
        self.profiles = [p for p in self.profiles if p["id"] != profile_id]
        self.save()
