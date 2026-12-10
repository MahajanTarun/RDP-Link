"""Profile normalization / migration tests."""

from rdp_manager.profiles import normalize


def test_empty_gets_defaults():
    n = normalize({})
    assert n["port"] == "3389"
    assert n["audio"] == "host"
    assert n["mic"] == "host"
    assert n["camera"] == "remote"
    assert n["stdinPass"] is True
    assert n["certTofu"] is True


def test_v1_v2_boolean_migration():
    n = normalize({"id": "x", "audioOut": False, "microphone": False,
                   "camera": True, "micBridge": True})
    assert n["audio"] == "remote"
    assert n["mic"] == "remote"
    assert n["camera"] == "host"
    assert "audioOut" not in n and "microphone" not in n and "micBridge" not in n


def test_legacy_boolean_leak_through():
    n = normalize({"camera": True, "mic": False, "audio": "weird"})
    assert n["camera"] == "host"
    assert n["mic"] == "remote"
    assert n["audio"] == "host"


def test_native_mic_allowed_but_not_audio_or_camera():
    n = normalize({"mic": "native"})
    assert n["mic"] == "native"
    n = normalize({"audio": "native"})
    assert n["audio"] == "host"      # coerced back: audio has no native mode
    n = normalize({"camera": "native"})
    assert n["camera"] == "remote"


def test_bad_port_falls_back():
    assert normalize({"port": "abc"})["port"] == "3389"
    assert normalize({"port": "99999"})["port"] == "3389"
    assert normalize({"port": 3390})["port"] == "3390"


def test_cam_device_none_fills_default():
    assert normalize({"camDevice": None})["camDevice"] == "0"


def test_corrupt_profiles_file_is_kept_aside(tmp_path):
    """A damaged profiles.json must be preserved, not overwritten."""
    import os
    from rdp_manager.profiles import ProfileStore
    path = tmp_path / "profiles.json"
    path.write_text('[{"name": "office", "host": "10.0.0.5"},]')   # stray comma
    ProfileStore(path=str(path))
    kept = [n for n in os.listdir(tmp_path) if ".corrupt-" in n]
    assert len(kept) == 1
    assert "office" in (tmp_path / kept[0]).read_text()


def test_profile_missing_identity_keys_is_usable():
    """A hand-written entry must not raise KeyError in the readers."""
    n = normalize({"host": "10.0.0.5"})
    assert n["name"] == "" and n["username"] == "" and n["host"] == "10.0.0.5"
    assert n["id"]
    # No write is needed to keep the id: it is the same on every load.
    assert normalize({"host": "10.0.0.5"})["id"] == n["id"]
    assert normalize({"host": "10.0.0.6"})["id"] != n["id"]
    assert normalize({"id": "keep-me", "name": None})["id"] == "keep-me"


def test_store_tolerates_incomplete_and_foreign_entries(tmp_path):
    import json
    from rdp_manager.profiles import ProfileStore
    path = tmp_path / "profiles.json"
    path.write_text(json.dumps([{"name": "office"}, "junk", 7, None,
                                {"id": 12, "host": "h", "port": None}]))
    store = ProfileStore(path=str(path), readonly=True)
    assert [p["name"] for p in store.profiles] == ["office", ""]
    for p in store.profiles:
        # Exactly what cli.cmd_list and the profile list index.
        assert f'{p["username"]}@{p["host"]}:{p["port"]}'
        assert store.find(p["id"]) is p
    assert store.profiles[1]["id"] == "12"


def test_readonly_load_has_no_side_effects(tmp_path, monkeypatch):
    import pytest
    from rdp_manager import profiles
    from rdp_manager.profiles import ProfileStore

    def forbidden(*_a, **_k):
        raise AssertionError("a read-only load must not write")

    monkeypatch.setattr(profiles, "ensure_dirs", forbidden)
    monkeypatch.setattr(ProfileStore, "_install_askpass",
                        staticmethod(forbidden))

    missing = tmp_path / "none" / "profiles.json"
    store = ProfileStore(path=str(missing), readonly=True)
    assert store.profiles                          # in-memory defaults
    assert not missing.parent.exists()

    damaged = tmp_path / "profiles.json"
    damaged.write_text("{not json")
    store = ProfileStore(path=str(damaged), readonly=True)
    assert store.profiles
    assert damaged.read_text() == "{not json"
    assert [p.name for p in tmp_path.iterdir()] == ["profiles.json"]
    with pytest.raises(RuntimeError):
        store.save()


def test_object_instead_of_list_is_kept_aside(tmp_path, monkeypatch):
    import os
    from rdp_manager import profiles
    from rdp_manager.profiles import ProfileStore
    monkeypatch.setattr(profiles, "ensure_dirs", lambda: None)
    monkeypatch.setattr(ProfileStore, "_install_askpass",
                        staticmethod(lambda: None))
    path = tmp_path / "profiles.json"
    path.write_text('{"name": "office"}')
    store = ProfileStore(path=str(path))
    assert store.profiles
    assert len([n for n in os.listdir(tmp_path) if ".corrupt-" in n]) == 1
