"""Authenticating to a Remote Setu host without sending the password.

The host issues a single-use nonce (GET /session/challenge) and the client
answers with HMAC-SHA256(key=password, message=nonce). The reply is a session
token, which is then sent as ``X-Rdp-Session`` on every request. The password
itself never crosses the network, so somebody listening on a plain-HTTP LAN
link or on a relay learns nothing they can reuse.

Hosts without the challenge endpoint (older releases) do not answer with a
nonce. For those the client falls back to the ``X-Office-Password`` header,
but only where nobody else can read it: over HTTPS or to this machine itself.
Anything on the path of a plain-HTTP link could otherwise answer the
challenge with an error and be handed the password.

Credentials are bound to the host they were issued for and are not carried
along when a server redirects to a different one.

A host encrypts with a self-signed certificate. secure_base() finds out and
accepts it, and the login then checks it: the host must return a proof that
needs the password and names that certificate. A pinned fingerprint
(RDPLINK_TLS_FINGERPRINT) is checked before anything is sent.
"""

import hashlib
import hmac
import http.client
import json
import os
import re
import ssl
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

SESSION_HEADER = "X-Rdp-Session"
SESSION_COOKIE = "rdplink_sid"
PASSWORD_HEADER = "X-Office-Password"

# First path segment(s) of every host API endpoint; used to find the host's
# base URL (which may carry a relay prefix such as /t/123456789).
_API_RE = re.compile(
    r"^(?P<base>.*?)/(?:info|clipboard|frame\.(?:jpg|png|delta)|displays|display|"
    r"input|record/\w+|files|download|upload|capabilities|quit|media-token|"
    r"audio|camera\.mjpg|usb/\w+)$")


_CODE_ALPHABET = frozenset("ABCDEFGHJKMNPQRSTUVWXYZ23456789")


def canonical(password):
    """Let a generated password be typed without dashes, in either case."""
    bare = (password or "").replace("-", "").replace(" ", "").upper()
    if len(bare) == 12 and set(bare) <= _CODE_ALPHABET:
        return "-".join((bare[:4], bare[4:8], bare[8:]))
    return password or ""


def proof(password, nonce):
    """The answer to a login challenge."""
    return hmac.new(password.encode(), nonce.encode(), hashlib.sha256).hexdigest()


def is_loopback(url):
    host = (urllib.parse.urlsplit(url or "").hostname or "").lower()
    return host in ("localhost", "::1") or host.startswith("127.")


TWO_FACTOR_FILE = os.path.join(os.path.expanduser("~"), ".config", "office-rdp",
                               "two-factor.json")


def _own_two_factor_secret(url):
    """The sign-in secret, when `url` is the host running on this machine."""
    if not is_loopback(url):
        return ""
    try:
        with open(TWO_FACTOR_FILE, encoding="utf-8") as fh:
            return str(json.load(fh).get("secret") or "")
    except (OSError, ValueError, AttributeError):
        return ""


def may_send_password(url):
    """True when the password itself may travel to `url` (TLS or loopback)."""
    parts = urllib.parse.urlsplit(url or "")
    return parts.scheme == "https" or is_loopback(url)


class _CredentialSafeRedirect(urllib.request.HTTPRedirectHandler):
    """Follow redirects, but never hand credentials to another host."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        new = super().redirect_request(req, fp, code, msg, headers, newurl)
        if new is None:
            return None
        old_parts = urllib.parse.urlsplit(req.full_url)
        new_parts = urllib.parse.urlsplit(newurl)
        if (old_parts.scheme, old_parts.netloc) != (new_parts.scheme, new_parts.netloc):
            for name in (SESSION_HEADER, PASSWORD_HEADER, "Cookie", "Authorization"):
                for store in (new.headers, new.unredirected_hdrs):
                    for key in [k for k in store if k.lower() == name.lower()]:
                        del store[key]
        return new


# CA bundles of macOS, Debian/Ubuntu, Fedora and Alpine, in that order.
_SYSTEM_CA_FILES = ("/etc/ssl/cert.pem", "/etc/ssl/certs/ca-certificates.crt",
                    "/etc/pki/tls/certs/ca-bundle.crt")


def system_context():
    """A verifying SSL context that also works where Python has no CA store.

    The python.org build for macOS (and apps frozen from it) looks for its CA
    file in a directory that is normally empty, so every public relay would
    fail verification. Verification itself is never relaxed.
    """
    context = ssl.create_default_context()
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    paths = ssl.get_default_verify_paths()
    if sys.platform != "win32" and not paths.cafile and not paths.capath:
        for path in _SYSTEM_CA_FILES:
            if os.path.isfile(path):
                context.load_verify_locations(cafile=path)
                break
    return context


def base_of(url):
    """Base URL of the host that `url` belongs to, or None if unknown."""
    match = _API_RE.match(url.split("?", 1)[0])
    return match.group("base") if match else None


class HostAuth:
    """Caches one session per host and hands out request headers."""

    RETRY_AFTER = 2.0          # seconds between failed login attempts

    def __init__(self, base_url, password):
        self.base = (base_url or "").rstrip("/")
        self.password = canonical(password)
        self._lock = threading.Lock()
        self._token = ""
        self._expiry = 0.0
        self._legacy = False   # host has no challenge endpoint
        self._last_failure = 0.0
        # "", "password", "code" (a sign-in code is needed), "busy", "offline",
        # "insecure" (the host offers no challenge and the link is not private
        # enough for the password) or "impostor" (something in between)
        self.problem = ""
        self.code = ""         # six digits, used for one login
        self.code_refused = False

    def headers(self, extra=None):
        """Headers for one request (a copy of `extra` plus the credential)."""
        headers = dict(extra or {})
        if not self.password:
            return headers
        with self._lock:
            if not self._legacy and time.time() >= self._expiry:
                self._login()
            if self._legacy:
                headers[PASSWORD_HEADER] = self.password
            elif self._token:
                headers[SESSION_HEADER] = self._token
                # Relays older than 0.2.1 drop the session header but pass
                # the cookie; without it every request there ends in a 401.
                headers["Cookie"] = f"{SESSION_COOKIE}={self._token}"
        return headers

    @property
    def uses_password(self):
        """True for a host that takes the password itself."""
        return self._legacy

    def invalidate(self):
        """Forget the session, e.g. after a 401."""
        with self._lock:
            self._token, self._expiry = "", 0.0

    def give_code(self, code):
        """Use a sign-in code for the next login, without the usual pause."""
        with self._lock:
            self.code, self._last_failure = code, 0.0

    def _login(self):
        now = time.time()
        if now - self._last_failure < self.RETRY_AFTER:
            return
        self._token, self._expiry = "", 0.0
        nonce = ""
        try:
            with urllib.request.urlopen(self.base + "/session/challenge",
                                        timeout=6) as response:
                raw = response.read(4096)
        except urllib.error.HTTPError as exc:
            if exc.code == 429:            # throttled: try again later
                self._last_failure, self.problem = now, "busy"
                return
            raw = b""                      # an answer, but not a challenge
        except Exception:                  # unreachable: try again later
            self._last_failure, self.problem = now, "offline"
            return
        self.problem = ""
        try:
            nonce = str(json.loads(raw.decode()).get("nonce") or "")
        except (ValueError, AttributeError, UnicodeDecodeError):
            nonce = ""
        if not nonce:
            # The host answered but has no challenge endpoint: an older
            # release, or the Android host. Use the password header.
            if _links.get(_netloc(self.base)):
                # Every host that encrypts this way offers a challenge.
                self._last_failure, self.problem = now, "impostor"
            elif may_send_password(self.base):
                self._legacy = True
            else:
                self._last_failure, self.problem = now, "insecure"
            return
        fields = {"nonce": nonce, "proof": proof(self.password, nonce)}
        code, self.code = self.code, ""
        own_secret = _own_two_factor_secret(self.base)
        if code:
            fields["code"] = code
        elif own_secret:
            fields["codeProof"] = proof(own_secret, nonce)
        body = json.dumps(fields).encode()
        request = urllib.request.Request(
            self.base + "/session", data=body, method="POST",
            headers={"Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(request, timeout=6) as response:
                data = json.load(response)
        except urllib.error.HTTPError as exc:
            self._last_failure = now
            if exc.code == 429:
                self.problem = "busy"
            elif exc.headers.get("X-Rdp-Need") == "code":
                self.problem, self.code_refused = "code", bool(code)
            else:
                self.problem = "password"
            return
        except Exception:
            self._last_failure, self.problem = now, "offline"
            return
        link = host_link(self.base)
        answer = data.get("hostProof")
        if link and (answer or link != "plain") and not hmac.compare_digest(
                str(answer or ""),
                proof(self.password, f"rdplink-host|{nonce}|{link}")):
            # Not the host, or somebody sits between it and us.
            self._last_failure, self.problem = now, "impostor"
            return
        self._token = data.get("token") or ""
        ttl = int(data.get("expiresIn") or 0)
        # Renew a little before the host forgets the session.
        self._expiry = now + max(30, ttl - 120) if self._token else 0.0
        if not self._token:
            self._last_failure = now


_cache = {}
_cache_lock = threading.Lock()


def auth_for(base_url, password):
    """Shared HostAuth for a host (one login per process and host)."""
    key = ((base_url or "").rstrip("/"), password or "")
    with _cache_lock:
        if key not in _cache:
            _cache[key] = HostAuth(*key)
        return _cache[key]


def forget(base_url, password):
    """Drop a cached login, so the next one starts fresh."""
    with _cache_lock:
        _cache.pop(((base_url or "").rstrip("/"), password or ""), None)


def headers_for_url(url, password, extra=None):
    """Credential headers for a full API URL."""
    headers = dict(extra or {})
    if not password:
        return headers
    base = base_of(url)
    if base is None:
        if may_send_password(url):
            headers[PASSWORD_HEADER] = password
        return headers
    return auth_for(base, password).headers(headers)


# ------------------------------------------------------------------ TLS ----

def _normalise_fingerprint(text):
    return re.sub(r"[^0-9a-f]", "", (text or "").lower())


def pinned_context(host, port, fingerprint, timeout=6):
    """SSL context that trusts exactly the certificate with `fingerprint`.

    The host's certificate is fetched once, its SHA-256 fingerprint is compared
    with the pinned one, and the context then accepts that certificate only.
    Raises ssl.SSLError when the fingerprint does not match.
    """
    want = _normalise_fingerprint(fingerprint)
    if len(want) != 64:
        raise ValueError("a SHA-256 fingerprint has 64 hex digits")
    pem = ssl.get_server_certificate((host, port), timeout=timeout)
    got = hashlib.sha256(ssl.PEM_cert_to_DER_cert(pem)).hexdigest()
    if not hmac.compare_digest(got, want):
        raise ssl.SSLError(
            "the host's TLS certificate does not match the pinned fingerprint")
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    # The certificate is self-signed and names the host by address; identity
    # comes from the pin, not from the name.
    context.check_hostname = False
    context.verify_mode = ssl.CERT_REQUIRED
    context.load_verify_locations(cadata=pem)
    return context


_contexts = {}          # netloc -> context that trusts one certificate
_links = {}             # netloc -> what that host must name in its proof


def _netloc(url):
    parts = urllib.parse.urlsplit(url or "")
    port = parts.port or (443 if parts.scheme == "https" else 80)
    return f"{(parts.hostname or '').lower()}:{port}"


def host_link(base_url):
    """What the host at `base_url` must name in its login proof.

    The fingerprint for a host whose certificate nobody vouched for, "plain"
    for an unencrypted one, and "" where there is nothing to compare: on this
    machine, and behind a certificate that was verified in another way.
    """
    parts = urllib.parse.urlsplit(base_url)
    if parts.path.strip("/"):
        return ""                # a path means a relay: encryption ends there
    if parts.scheme == "https":
        return _links.get(_netloc(base_url), "")
    return "" if is_loopback(base_url) else "plain"


class _PinnedHTTPSHandler(urllib.request.HTTPSHandler):
    """HTTPS that trusts a pinned host by its certificate, all others by CA."""

    def https_open(self, req):
        context = _contexts.get(_netloc(req.full_url)) or self._context
        return self.do_open(http.client.HTTPSConnection, req, context=context)


def _install_opener():
    urllib.request.install_opener(urllib.request.build_opener(
        _PinnedHTTPSHandler(context=system_context()), _CredentialSafeRedirect()))


_install_opener()


def install_pin(base_url, fingerprint):
    """Make urllib (and connection_context()) trust a pinned host.

    Returns the context, or None when `base_url` is not HTTPS or no
    fingerprint was given.
    """
    parts = urllib.parse.urlsplit(base_url or "")
    if parts.scheme != "https" or not fingerprint:
        return None
    context = pinned_context(parts.hostname, parts.port or 443, fingerprint)
    _contexts[_netloc(base_url)] = context
    return context


def connection_context(base_url=""):
    """Context for http.client connections to `base_url`."""
    return _contexts.get(_netloc(base_url)) or system_context()


def _trust_for_login(secure, timeout):
    """Take a host's own certificate as it comes; the login then checks it."""
    parts = urllib.parse.urlsplit(secure)
    pem = ssl.get_server_certificate(
        (parts.hostname, parts.port or 443), timeout=timeout)
    seen = hashlib.sha256(ssl.PEM_cert_to_DER_cert(pem)).hexdigest()
    install_pin(secure, seen)
    _links[_netloc(secure)] = seen


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def secure_base(base_url, timeout=6):
    """The address to use for a host: encrypted whenever the host offers it.

    Hosts since 0.3 refuse plain connections from other machines with status
    426. Their certificate is self-signed, so it is taken as it comes and
    checked at the login, where the host has to name it in a proof that needs
    the password. Older hosts and the relay are returned unchanged.
    """
    base = (base_url or "").rstrip("/")
    parts = urllib.parse.urlsplit(base)
    if not parts.hostname or parts.path:
        return base
    if parts.scheme == "https":
        # Typed or copied with https: the same self-signed certificate, unless
        # it is already pinned or a known authority vouches for it.
        if _netloc(base) in _contexts:
            return base
        fingerprint = os.environ.get("RDPLINK_TLS_FINGERPRINT", "").strip()
        if fingerprint:
            install_pin(base, fingerprint)
            return base
        try:
            urllib.request.urlopen(base + "/session/challenge",
                                   timeout=timeout).close()
        except urllib.error.HTTPError as exc:
            exc.close()
        except (OSError, http.client.HTTPException) as exc:
            reason = getattr(exc, "reason", exc)
            if isinstance(reason, ssl.SSLCertVerificationError):
                _trust_for_login(base, timeout)
        return base
    if parts.scheme != "http" or is_loopback(base):
        return base
    opener = urllib.request.build_opener(_NoRedirect())
    try:
        with opener.open(base + "/session/challenge", timeout=timeout):
            return base
    except urllib.error.HTTPError as exc:
        exc.close()
        if exc.code != 426:
            return base
    except (OSError, ValueError, http.client.HTTPException):
        return base              # unreachable: the caller reports it
    secure = urllib.parse.urlunsplit(parts._replace(
        scheme="https", netloc=_netloc(base) if ":" not in (parts.hostname or "")
        else f"[{parts.hostname}]:{parts.port or 80}"))
    fingerprint = os.environ.get("RDPLINK_TLS_FINGERPRINT", "").strip()
    if fingerprint:
        install_pin(secure, fingerprint)
        return secure
    _trust_for_login(secure, timeout)
    return secure
