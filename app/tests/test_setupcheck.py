"""Tests for the setup assistant's checks and fixes."""

import shlex

from rdp_manager import setupcheck


def test_mac_firewall_script_quotes_paths_with_spaces():
    agent = "/Volumes/Tarun's SSD/Apps/Remote Setu.app/Contents/MacOS/office-rdp"
    script = setupcheck._mac_firewall_script(agent)
    # The path survives the AppleScript string and the shell.
    inner = script[len('do shell script "'):script.rindex('" with administrator')]
    inner = inner.replace('\\"', '"')
    parts = shlex.split(inner)
    assert agent in parts, inner
    assert "&&" in parts


def test_mac_firewall_script_escapes_quotes():
    agent = '/tmp/weird "name"/office-rdp'
    script = setupcheck._mac_firewall_script(agent)
    assert '\\"' in script
    inner = script[len('do shell script "'):script.rindex('" with administrator')]
    inner = inner.replace('\\"', '"')
    parts = shlex.split(inner)
    assert agent in parts


def test_summarize_counts_problems():
    items = [
        {"status": "ok"}, {"status": "warn"}, {"status": "fail"}, {"status": "info"},
    ]
    bad, total = setupcheck.summarize(items)
    assert (bad, total) == (2, 4)


def test_collect_returns_items():
    items = setupcheck.collect()
    assert items
    for item in items:
        assert item["status"] in ("ok", "warn", "fail", "info")
        assert item["label"]


def test_usermod_gets_a_login_name_not_a_uid():
    command = setupcheck._linux_input_command("tarun")
    assert "usermod -aG input tarun;" in command
    assert "PKEXEC_UID" not in command
    # Quoted, so an unusual name cannot add a command to the root shell.
    assert "usermod -aG input 'CORP\\tarun';" in \
        setupcheck._linux_input_command("CORP\\tarun")


def test_login_name_is_a_name(monkeypatch):
    name = setupcheck._login_name()
    if setupcheck.PLATFORM != "Windows":
        assert name and not name.isdigit()


def test_firewall_uses_the_configured_port(monkeypatch, tmp_path):
    import json
    config = tmp_path / ".config" / "office-rdp"
    config.mkdir(parents=True)
    monkeypatch.setattr(setupcheck.os.path, "expanduser",
                        lambda p: str(tmp_path) if p == "~" else p)
    assert setupcheck.configured_port() == 8088          # nothing saved yet
    (config / "gui.json").write_text(json.dumps({"port": 9443}))
    assert setupcheck.configured_port() == 9443
    (config / "gui.json").write_text(json.dumps({"port": "junk"}))
    assert setupcheck.configured_port() == 8088

    ran = []
    monkeypatch.setattr(setupcheck, "_pkexec",
                        lambda command: ran.append(command) or True)
    (config / "gui.json").write_text(json.dumps({"port": 9443}))
    setupcheck._linux_firewall()
    assert ran == ["ufw allow 9443/tcp"]


def test_ufw_rule_is_matched_by_port_not_by_substring():
    status = ("Status: active\n\nTo                Action      From\n"
              "--                ------      ----\n"
              "18088/tcp         ALLOW       Anywhere\n"
              "9443/tcp          ALLOW       Anywhere\n"
              "22                DENY        Anywhere\n")
    assert setupcheck._ufw_allows(status, 9443)
    assert not setupcheck._ufw_allows(status, 8088)      # 18088 is not 8088
    assert not setupcheck._ufw_allows(status, 22)


def test_linux_items_name_the_configured_port(monkeypatch):
    monkeypatch.setattr(setupcheck, "configured_port", lambda: 9443)
    monkeypatch.setattr(setupcheck, "_run", lambda cmd, timeout=8: (
        (0, "Status: active\n9443/tcp   ALLOW   Anywhere\n")
        if cmd[0] == "ufw" else (1, "")))
    firewall = next(i for i in setupcheck._linux_items()
                    if i["key"] == "firewall")
    assert firewall["label"] == "Firewall (ufw) port 9443"
    assert firewall["status"] == "ok"
