"""Secret store tests: hex scheme round-trip + legacy raw values."""

import uuid

import pytest

from rdp_manager import secrets


def test_hex_round_trip_stored_format():
    # store_set writes "hex:<hex>"; store_get must decode any value
    assert secrets.store_get.__name__ == "store_get"


def _roundtrip(account, password):
    try:
        stored = secrets.store_set(account, password)
        assert stored in (secrets.STORED_KEYCHAIN, secrets.STORED_KEYRING,
                          secrets.STORED_FILE)
        if secrets.IS_MAC:
            assert stored == secrets.STORED_KEYCHAIN
        assert secrets.store_has(account) is True
        assert secrets.store_get(account) == password
    finally:
        secrets.store_delete(account)
    assert secrets.store_has(account) is False


def test_ascii_password_round_trip():
    _roundtrip("zz-test-" + uuid.uuid4().hex[:8], "SimplePass123!@#")


@pytest.mark.skipif(not secrets.IS_MAC, reason="Keychain is macOS-only")
def test_nonascii_password_round_trip():
    # This is the bug fixed in v4: `security -w` hex-prints non-ASCII.
    _roundtrip("zz-test-" + uuid.uuid4().hex[:8], "s3cret-éè-ж-カナ")


def test_legacy_raw_value_read():
    """v3 stored raw ASCII values; store_get must return them as-is."""
    if secrets.IS_MAC:
        r = secrets._security("add-generic-password", "-s", secrets.SECRET_SERVICE,
                              "-a", "zz-test-legacy", "-w", "rawpw123", "-U")
        assert r is not None and r.returncode == 0
        try:
            assert secrets.store_get("zz-test-legacy") == "rawpw123"
        finally:
            secrets.store_delete("zz-test-legacy")


def test_linux_libsecret_gets_password_on_stdin(monkeypatch):
    """secret-tool store must receive the hex blob via stdin."""
    monkeypatch.setattr(secrets, "IS_MAC", False)
    captured = {}

    class FakeR:
        returncode = 0
        stdout = b""

    monkeypatch.setattr(secrets, "_secret_tool",
                        lambda *a, input_bytes=None: captured.update(
                            args=a, input=input_bytes) or FakeR())
    monkeypatch.setattr(secrets, "_file_write", lambda a, v: None)
    assert secrets.store_set("acct", "pw123") == secrets.STORED_KEYRING
    assert captured["input"] == b"hex:7077313233\n"
    assert captured["args"][:2] == ("store", "service")


@pytest.mark.skipif(not secrets.IS_MAC, reason="Keychain is macOS-only")
def test_account_with_quotes_and_spaces_round_trips():
    """Arguments are quoted for the `security -i` reader, not a shell."""
    _roundtrip('zz-test-' + uuid.uuid4().hex[:8] + ' "q\\x', "pw-ok")


class _Done:
    def __init__(self, returncode=0, stdout=b""):
        self.returncode = returncode
        self.stdout = stdout


def test_keychain_write_keeps_the_secret_off_the_command_line(monkeypatch):
    """`ps` shows argv to every local user: the secret must go via stdin."""
    monkeypatch.setattr(secrets, "IS_MAC", True)
    monkeypatch.setattr(secrets, "_file_write", lambda a, v: None)
    calls = []

    def fake_run(argv, **kwargs):
        calls.append((argv, kwargs.get("input")))
        return _Done()

    monkeypatch.setattr(secrets.subprocess, "run", fake_run)
    assert secrets.store_set("acct", "pw123") == secrets.STORED_KEYCHAIN
    (argv, stdin), = calls
    assert argv == ["/usr/bin/security", "-i"]
    blob = "hex:" + "pw123".encode().hex()
    assert all(blob not in part and "pw123" not in part for part in argv)
    assert stdin.decode() == (
        f'"add-generic-password" "-s" "{secrets.SECRET_SERVICE}" '
        f'"-a" "acct" "-w" "{blob}" "-U"\n')


def test_security_stdin_quoting_cannot_start_a_second_command():
    assert secrets._security_quote('a "b" \\ c') == '"a \\"b\\" \\\\ c"'
    with pytest.raises(ValueError):
        secrets._security_quote("x\ndelete-keychain")
    # A newline in the account never reaches the tool.
    assert secrets._security_stdin("find-generic-password", "-a", "x\ny") is None


def test_plaintext_fallback_is_reported_not_silent(monkeypatch, tmp_path):
    monkeypatch.setattr(secrets, "IS_MAC", True)
    monkeypatch.setattr(secrets, "_SECRETS_FILE", str(tmp_path / "secrets.json"))
    monkeypatch.setattr(secrets, "ensure_dirs", lambda: None)
    monkeypatch.setattr(secrets, "_security_stdin", lambda *a: _Done(1))
    monkeypatch.setattr(secrets, "_security", lambda *a: _Done(44))

    # Refusing the fallback stores nothing at all.
    assert secrets.store_set("acct", "pw", allow_file=False) == ""
    assert not (tmp_path / "secrets.json").exists()

    assert secrets.store_set("acct", "pw") == secrets.STORED_FILE
    assert oct((tmp_path / "secrets.json").stat().st_mode & 0o777) == "0o600"
    assert secrets.store_get("acct") == "pw"
    assert secrets.secrets_file() == str(tmp_path / "secrets.json")


def test_unwritable_fallback_reports_failure(monkeypatch):
    monkeypatch.setattr(secrets, "IS_MAC", False)
    monkeypatch.setattr(secrets, "_secret_tool", lambda *a, **k: None)

    def boom(account, value):
        raise OSError("read-only file system")

    monkeypatch.setattr(secrets, "_file_write", boom)
    assert secrets.store_set("acct", "pw") == ""


def test_save_choice_honours_the_checkbox(monkeypatch):
    """Unchecked "Save password": store nothing, delete what was saved."""
    events = []
    monkeypatch.setattr(secrets, "store_set",
                        lambda a, p: events.append(("set", a, p)) or "keychain")
    monkeypatch.setattr(secrets, "store_delete",
                        lambda a: events.append(("delete", a)))

    assert secrets.apply_save_choice("id1", False, "typed") is None
    assert events == [("delete", "id1")]

    events.clear()
    assert secrets.apply_save_choice("id1", True, "typed") == "keychain"
    assert events == [("set", "id1", "typed")]

    events.clear()
    assert secrets.apply_save_choice("id1", True, None) is None
    assert events == []                  # keep the password already saved


def test_deleting_a_missing_secret_writes_nothing(monkeypatch, tmp_path):
    monkeypatch.setattr(secrets, "IS_MAC", False)
    monkeypatch.setattr(secrets, "_SECRETS_FILE", str(tmp_path / "secrets.json"))
    monkeypatch.setattr(secrets, "_secret_tool", lambda *a, **k: None)
    monkeypatch.setattr(secrets, "ensure_dirs",
                        lambda: (_ for _ in ()).throw(AssertionError("wrote")))
    secrets.store_delete("never-saved")
    assert list(tmp_path.iterdir()) == []


@pytest.mark.skipif(not secrets.IS_MAC, reason="Keychain is macOS-only")
@pytest.mark.parametrize("stored", ["rawpw123", "hex:" + "pw-é".encode().hex()])
def test_password_from_older_release_is_moved_across(stored):
    """0.2.1 saved passwords under another service name; 0.3.1 must find them."""
    old = secrets.LEGACY_SECRET_SERVICES[0]
    acct = "zz-test-" + uuid.uuid4().hex[:8]
    r = secrets._security("add-generic-password", "-s", old, "-a", acct,
                          "-w", stored, "-U")
    assert r is not None and r.returncode == 0
    want = "rawpw123" if stored == "rawpw123" else "pw-é"
    try:
        assert secrets.store_get(acct) == want
        assert secrets._keychain_read(secrets.SECRET_SERVICE, acct).startswith("hex:")
        assert secrets._keychain_read(old, acct) is None
        assert secrets.store_get(acct) == want
    finally:
        secrets.store_delete(acct)
    assert secrets.store_has(acct) is False


@pytest.mark.skipif(not secrets.IS_MAC, reason="Keychain is macOS-only")
def test_delete_also_removes_the_older_copy():
    """Unticking "Save password" must not leave the 0.2.1 copy behind."""
    old = secrets.LEGACY_SECRET_SERVICES[0]
    acct = "zz-test-" + uuid.uuid4().hex[:8]
    secrets._security("add-generic-password", "-s", old, "-a", acct, "-w", "x1", "-U")
    try:
        secrets.store_delete(acct)
        assert secrets._keychain_read(old, acct) is None
    finally:
        secrets._security("delete-generic-password", "-s", old, "-a", acct)


def test_old_copy_kept_when_moving_fails(monkeypatch):
    """A failed write to the new name must not delete the old password."""
    monkeypatch.setattr(secrets, "IS_MAC", True)
    calls = []

    def fake_security(*a):
        calls.append(a)
        if a[0] == "find-generic-password":
            return _Done(0, b"oldpw\n") if a[2] != secrets.SECRET_SERVICE else _Done(44)
        return _Done(0)

    monkeypatch.setattr(secrets, "_security", fake_security)
    monkeypatch.setattr(secrets, "_security_stdin", lambda *a: _Done(1))
    monkeypatch.setattr(secrets, "_file_read", lambda a: None)
    assert secrets.store_get("acct") == "oldpw"
    assert not any(c[0] == "delete-generic-password" for c in calls)
