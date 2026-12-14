import re

from rdp_manager import hostproc as hp


def line(pid, ppid, uid, password_file):
    return (f"{pid} {ppid} {uid} /Volumes/A B/Remote Setu.app/tools/office-rdp-arm64 "
            f"--host --port 18124 --display 0 --password-file {password_file}")


def test_password_is_short_and_readable():
    seen = {hp.random_password() for _ in range(50)}
    assert len(seen) == 50
    for pw in seen:
        assert re.fullmatch(r"([A-HJKMNP-Z2-9]{4}-){2}[A-HJKMNP-Z2-9]{4}", pw)


def test_leftovers_match_only_orphaned_window_hosts():
    service = hp.PASSWORD_FILE.replace("host-password", "service-password")
    ps = "\n".join([line(10, 1, 501, hp.PASSWORD_FILE),
                    line(11, 77, 501, hp.PASSWORD_FILE),
                    line(12, 1, 502, hp.PASSWORD_FILE),
                    line(13, 1, 501, service),
                    line(14, 1, 501, hp.PASSWORD_FILE), "garbage"])
    assert hp.parse_leftovers(ps, 501, own_pid=14) == [10]


def test_failure_reason():
    log = "host agent starting\nserve: listen tcp4 0.0.0.0:8088: bind: address already in use\n"
    assert hp.failure_reason(log, 8088).startswith("Port 8088 is already in use")
    assert "serve: boom" in hp.failure_reason("x\nserve: boom\n", 1)
    assert hp.failure_reason("", 1) == "Sharing stopped unexpectedly."


def test_phone_passwords_match_the_desktop_format():
    """Both apps must create the same kind of password."""
    import pathlib
    import pytest
    from rdp_manager import hostproc
    kt = (pathlib.Path(__file__).parents[2] / "android/app/src/main/java/io/github"
          "/mahajantarun/rdplink/MainActivity.kt")
    if not kt.exists():
        pytest.skip("phone source is not part of this checkout")
    kt = kt.read_text(encoding="utf-8")
    assert f'val alphabet = "{hostproc._ALPHABET}"' in kt
    assert '(1..12)' in kt and 'chunked(4).joinToString("-")' in kt
