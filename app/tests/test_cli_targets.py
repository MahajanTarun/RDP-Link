"""Target parsing and failure reporting of the rdp-link command line."""
import argparse

import pytest

from rdp_manager import cli


@pytest.mark.parametrize("target,expected", [
    ("192.168.1.20", "http://192.168.1.20:8088"),
    ("192.168.1.20:9000", "http://192.168.1.20:9000"),
    ("office-pc.local", "http://office-pc.local:8088"),
    ("[::1]", "http://[::1]:8088"),
    ("[::1]:9000", "http://[::1]:9000"),
    ("fd00::10", "http://[fd00::10]:8088"),
    ("https://host.example:8443/", "https://host.example:8443"),
])
def test_bare_host_gets_the_rdp_link_port(target, expected):
    assert cli._normalise_target(target, None) == expected


def test_peer_id_without_rendezvous_is_a_clean_error(capsys, monkeypatch):
    monkeypatch.setattr("rdp_manager.devices.discover", lambda *_a: [])
    args = argparse.Namespace(password="x", password_file=None, rendezvous=None,
                              timeout=1, json=False)
    assert cli.cmd_remote_status(args, "123 456 789") == 1
    assert "pass --rendezvous" in capsys.readouterr().err


def test_peer_id_is_found_on_the_local_network(monkeypatch):
    monkeypatch.setattr("rdp_manager.devices.discover", lambda _b, peer: ["10.0.0.5:8088"])
    monkeypatch.setattr(cli.hostauth, "secure_base", lambda base: base.replace("http:", "https:"))
    assert cli._normalise_target("123 456 789", None) == "https://10.0.0.5:8088"


def test_unreadable_password_file_stops_the_command(tmp_path, capsys):
    args = argparse.Namespace(password=None,
                              password_file=str(tmp_path / "missing"))
    with pytest.raises(SystemExit) as exc:
        cli._password(args)
    assert exc.value.code == 1
    assert "cannot read password file" in capsys.readouterr().err


def test_certificate_failure_points_at_the_fingerprint_option():
    text = cli._reach_error(OSError("[SSL: CERTIFICATE_VERIFY_FAILED] self-signed"))
    assert "--tls-fingerprint" in text
