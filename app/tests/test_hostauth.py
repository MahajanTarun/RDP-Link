"""Challenge-response login: the password must never be sent to the host."""

import json
import os
import shutil
import ssl
import subprocess
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest

from rdp_manager import hostauth


class _Host(BaseHTTPRequestHandler):
    password = "s3cret"
    legacy = False
    seen = []          # (path, headers, body) of every request

    def log_message(self, *args):
        pass

    def _reply(self, status, payload=None):
        body = json.dumps(payload or {}).encode()
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _record(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length).decode() if length else ""
        type(self).seen.append((self.path, dict(self.headers), body))
        return body

    def do_GET(self):
        self._record()
        if self.path == "/session/challenge":
            if self.legacy:
                # Old Go hosts answer unknown paths with the viewer page.
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b"<!DOCTYPE html><html></html>")
                return
            return self._reply(200, {"nonce": "abc123"})
        if self.headers.get("X-Rdp-Session") == "tok" or \
                self.headers.get("X-Office-Password") == self.password:
            return self._reply(200, {"ok": True})
        self._reply(401)

    def do_POST(self):
        body = json.loads(self._record() or "{}")
        if body.get("proof") == hostauth.proof(self.password, "abc123"):
            return self._reply(200, {"token": "tok", "expiresIn": 3600})
        self._reply(401)


@pytest.fixture
def host():
    _Host.seen, _Host.legacy = [], False
    hostauth._cache.clear()
    server = HTTPServer(("127.0.0.1", 0), _Host)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    yield f"http://127.0.0.1:{server.server_port}"
    server.shutdown()


def test_proof_matches_known_vector():
    assert hostauth.proof("key", "The quick brown fox jumps over the lazy dog") == \
        "f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8"


def test_login_uses_a_session_and_never_sends_the_password(host):
    headers = hostauth.headers_for_url(host + "/info", "s3cret")
    # The cookie carries the session through relays that drop the header.
    assert headers == {"X-Rdp-Session": "tok", "Cookie": "rdplink_sid=tok"}
    for _path, sent, body in _Host.seen:
        assert "s3cret" not in body
        assert "s3cret" not in json.dumps(sent)
    # The session is reused: no second login.
    hostauth.headers_for_url(host + "/clipboard", "s3cret")
    assert [p for p, _, _ in _Host.seen].count("/session") == 1


def test_wrong_password_gets_no_credential(host):
    assert hostauth.headers_for_url(host + "/info", "nope") == {}


def test_legacy_host_falls_back_to_the_password_header(host):
    _Host.legacy = True
    assert hostauth.headers_for_url(host + "/info", "s3cret") == \
        {"X-Office-Password": "s3cret"}


def test_base_of_keeps_the_relay_prefix():
    assert hostauth.base_of("https://r.example/t/123456789/frame.jpg?x=1") == \
        "https://r.example/t/123456789"
    assert hostauth.base_of("http://10.0.0.5:8088/record/start") == \
        "http://10.0.0.5:8088"
    assert hostauth.base_of("https://r.example/resolve") is None


def test_pin_rejects_a_malformed_fingerprint():
    with pytest.raises(ValueError):
        hostauth.pinned_context("127.0.0.1", 1, "abcd")


def test_wrong_password_is_reported_as_such(host):
    auth = hostauth.auth_for(host, "nope")
    assert auth.headers() == {}
    assert auth.problem == "password"


def test_blocked_host_is_reported_as_busy(host, monkeypatch):
    def busy(*_args, **_kwargs):
        raise hostauth.urllib.error.HTTPError(host, 429, "busy", {}, None)
    monkeypatch.setattr(hostauth.urllib.request, "urlopen", busy)
    auth = hostauth.auth_for(host, "s3cret")
    assert auth.headers() == {}
    assert auth.problem == "busy"


def test_forget_starts_a_fresh_login(host):
    first = hostauth.auth_for(host, "nope")
    first.headers()
    hostauth.forget(host, "nope")
    assert hostauth.auth_for(host, "nope") is not first


def test_password_only_travels_over_tls_or_loopback():
    assert hostauth.may_send_password("https://10.0.0.5:8088/info")
    assert hostauth.may_send_password("http://127.0.0.1:8088/info")
    assert hostauth.may_send_password("http://localhost:8088")
    assert not hostauth.may_send_password("http://10.0.0.5:8088/info")
    assert not hostauth.may_send_password("http://office-pc.local:8088")


def test_no_cleartext_fallback_on_a_plain_lan_link(host, monkeypatch):
    _Host.legacy = True
    monkeypatch.setattr(hostauth, "may_send_password", lambda url: False)
    auth = hostauth.HostAuth(host, "s3cret")
    assert auth.headers() == {}
    assert auth.problem == "insecure"
    for _path, sent, body in _Host.seen:
        assert "s3cret" not in body and "s3cret" not in json.dumps(sent)


def test_redirect_to_another_host_drops_the_credentials():
    import urllib.request
    handler = hostauth._CredentialSafeRedirect()
    request = urllib.request.Request(
        "http://10.0.0.5:8088/info",
        headers={"X-Rdp-Session": "tok", "X-Office-Password": "pw"})
    moved = handler.redirect_request(request, None, 302, "Found", {},
                                     "http://evil.example/info")
    assert not any(k.lower() in ("x-rdp-session", "x-office-password")
                   for k in moved.headers)
    same = handler.redirect_request(request, None, 302, "Found", {},
                                    "http://10.0.0.5:8088/other")
    assert same.headers.get("X-rdp-session") == "tok"


def test_system_context_verifies_and_has_ca_certificates():
    import ssl
    context = hostauth.system_context()
    assert context.verify_mode == ssl.CERT_REQUIRED and context.check_hostname
    if any(os.path.isfile(p) for p in hostauth._SYSTEM_CA_FILES):
        assert context.cert_store_stats()["x509_ca"] > 0


# -- the host proves who it is ------------------------------------------------

class _Answer:
    def __init__(self, data):
        self.data = json.dumps(data).encode()

    def __enter__(self):
        return self

    def __exit__(self, *_exc):
        return False

    def read(self, *_size):
        return self.data


def _login_against(monkeypatch, link, proof_for):
    """Log in to a fake host whose proof names `proof_for`."""
    def urlopen(request, timeout=None):
        if isinstance(request, str):
            return _Answer({"nonce": "n"})
        answer = {"token": "t", "expiresIn": 600}
        if proof_for is not None:
            answer["hostProof"] = hostauth.proof("pw", f"rdplink-host|n|{proof_for}")
        return _Answer(answer)
    monkeypatch.setattr(hostauth.urllib.request, "urlopen", urlopen)
    monkeypatch.setattr(hostauth, "host_link", lambda _base: link)
    auth = hostauth.HostAuth("https://10.0.0.5:8088", "pw")
    return auth, auth.headers()


def test_host_that_names_its_certificate_is_trusted(monkeypatch):
    auth, headers = _login_against(monkeypatch, "aa11", "aa11")
    assert headers[hostauth.SESSION_HEADER] == "t" and auth.problem == ""


def test_machine_in_between_is_refused(monkeypatch):
    # It shows its own certificate and passes on the real host's proof.
    for seen, named in (("bb22", "aa11"), ("bb22", None), ("plain", "aa11")):
        auth, headers = _login_against(monkeypatch, seen, named)
        assert headers == {} and auth.problem == "impostor"


def test_older_host_without_a_proof_still_works_unencrypted(monkeypatch):
    auth, headers = _login_against(monkeypatch, "plain", None)
    assert headers[hostauth.SESSION_HEADER] == "t" and auth.problem == ""


def test_relay_and_this_machine_are_not_compared():
    assert hostauth.host_link("http://127.0.0.1:8088") == ""
    assert hostauth.host_link("https://relay.example.com/t/123456789") == ""
    assert hostauth.host_link("http://10.0.0.5:8088") == "plain"


def test_sign_in_code_is_used_once(monkeypatch):
    import email.message
    import urllib.error
    sent = []

    def urlopen(request, timeout=None):
        if isinstance(request, str):
            return _Answer({"nonce": "n"})
        sent.append(json.loads(request.data))
        if sent[-1].get("code") == "123456":
            return _Answer({"token": "t", "expiresIn": 600})
        headers = email.message.Message()
        headers["X-Rdp-Need"] = "code"
        raise urllib.error.HTTPError(request.full_url, 401, "no", headers, None)
    monkeypatch.setattr(hostauth.urllib.request, "urlopen", urlopen)
    auth = hostauth.HostAuth("http://10.0.0.5:8088", "pw")
    assert auth.headers() == {} and auth.problem == "code" and not auth.code_refused
    auth.give_code("123456")
    assert auth.headers()[hostauth.SESSION_HEADER] == "t"
    auth.invalidate()
    auth.headers()
    assert "code" not in sent[-1]


def test_address_typed_with_https_is_checked_at_the_login(tmp_path, monkeypatch):
    """A device shows its address with https; its own certificate must do."""
    openssl = shutil.which("openssl")
    if not openssl:
        pytest.skip("needs openssl")
    key, cert = str(tmp_path / "key"), str(tmp_path / "cert")
    subprocess.run([openssl, "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                    "-keyout", key, "-out", cert, "-days", "1",
                    "-subj", "/CN=device"], check=True, capture_output=True)
    server = HTTPServer(("127.0.0.1", 0), _Host)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(cert, key)
    server.socket = context.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    monkeypatch.setattr(hostauth, "_contexts", {})
    monkeypatch.setattr(hostauth, "_links", {})
    base = f"https://127.0.0.1:{server.server_port}"
    try:
        assert hostauth.secure_base(base) == base
        # Trusted only as far as the login, which has to name this certificate.
        assert len(hostauth.host_link(base)) == 64
        assert hostauth.host_link(base + "/t/123456789/") == ""
    finally:
        server.shutdown()
