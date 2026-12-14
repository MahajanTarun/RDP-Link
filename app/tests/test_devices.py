"""Saved devices keep working when addresses change."""

import http.server
import json
import threading

import pytest

from rdp_manager import devices, hostauth

PASSWORD = "ABCD-EFGH-JKLM"


def serve(peer_id, password=PASSWORD):
    """A host with just the login and /info."""
    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def _reply(self, code, data):
            body = json.dumps(data).encode()
            self.send_response(code)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            if self.path == "/session/challenge":
                self._reply(200, {"nonce": "n1"})
            elif self.headers.get("X-Rdp-Session") == "tok":
                self._reply(200, {"peerId": peer_id})
            else:
                self._reply(401, {})

        def do_POST(self):
            data = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            good = data.get("proof") == hostauth.proof(password, "n1")
            self._reply(200 if good else 401, {"token": "tok", "expiresIn": 600})

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server, f"127.0.0.1:{server.server_port}"


@pytest.fixture
def host():
    server, address = serve("123 456 789")
    yield address
    server.shutdown()
    server.server_close()


def closed_port():
    import socket
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return f"127.0.0.1:{s.getsockname()[1]}"


def test_new_address_is_found_by_id_and_remembered(host, monkeypatch):
    old = closed_port()
    monkeypatch.setattr(devices, "discover", lambda _b, peer: [host] if peer == "123456789" else [])
    device = devices.new("Desk", old, "123 456 789")
    assert devices.find(device, PASSWORD) == "http://" + host
    assert device["addresses"] == [host, old]


def test_second_saved_address_is_used(host):
    device = devices.new("Desk", host, "123456789")
    devices.remember_address(device, closed_port())       # the cable is out
    assert devices.find(device, PASSWORD) == "http://" + host


def test_another_machine_on_the_old_address_is_passed_over(host, monkeypatch):
    stranger, address = serve("999 999 999", password="ZZZZ-ZZZZ-ZZZZ")
    try:
        monkeypatch.setattr(devices, "discover", lambda *_a: [host])
        device = devices.new("Desk", address, "123456789")
        assert devices.find(device, PASSWORD) == "http://" + host
    finally:
        stranger.shutdown()
        stranger.server_close()


def test_changed_id_is_learnt_from_a_known_address(host):
    device = devices.new("Desk", host, "111222333")
    devices.find(device, PASSWORD)
    assert device["peerId"] == "123456789"


def test_not_found(monkeypatch):
    monkeypatch.setattr(devices, "discover", lambda *_a: [])
    with pytest.raises(devices.NotFound):
        devices.find(devices.new("Desk", closed_port(), "123456789"), PASSWORD)


@pytest.mark.parametrize("given, kept", [
    ("192.168.1.5", "192.168.1.5:8088"),
    ("http://desk.local:9000/", "desk.local:9000"),
    ("https://desk.example.com", "https://desk.example.com"),
    ("https://relay.example.com/t/123456789/", "https://relay.example.com/t/123456789"),
    ("fe80::1", "[fe80::1]:8088"),
    ("", ""),
])
def test_normalise(given, kept):
    assert devices.normalise(given) == kept


def test_damaged_settings_are_ignored():
    assert devices.clean({"a": 1}) == []
    assert devices.clean([None, {"name": "x"}, {"id": "1", "addresses": [3, "a:1"]}]) == [
        {"id": "1", "name": "Device", "peerId": "", "addresses": ["a:1"], "relay": ""}]
