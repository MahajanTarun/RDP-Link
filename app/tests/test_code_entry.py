"""Access passwords can be typed one character at a time, without dashes."""

import pathlib
import subprocess
import sys

import pytest

from rdp_manager import hostauth, hostproc
from rdp_manager.ui import code_entry


def test_dashes_and_case_do_not_matter():
    for typed in ("7KQM-3XWP-9HTD", "7kqm3xwp9htd", " 7KQM 3XWP 9HTD "):
        assert hostauth.canonical(typed) == "7KQM-3XWP-9HTD"
    assert hostauth.canonical("My-own Password") == "My-own Password"


def test_alphabets_agree():
    assert code_entry.ALPHABET == set(hostproc._ALPHABET) == hostauth._CODE_ALPHABET


# Windows are tested in a separate process: a Tk window that another test's
# background thread cleans up would crash the whole run.
SCRIPT = """
import sys, tkinter as tk
from types import SimpleNamespace as E
from rdp_manager.ui import code_entry
try:
    root = tk.Tk()
except tk.TclError:
    sys.exit(77)
entry = code_entry.CodeEntry(root)
entry.pack()
press = lambda n, c="", k="": entry._key(E(keysym=k or c, char=c, state=0), n)
for n, c in enumerate("7kqm3xwp9htd"):
    press(n, c)
assert entry.get() == "7KQM-3XWP-9HTD"
press(4, "z")                        # retype one box
assert entry.get() == "7KQM-ZXWP-9HTD"
press(5, k="BackSpace")
assert entry.get() == "" and entry.incomplete()
entry.fill("abcd-efgh-jkmn", 6)      # a full paste starts at box 1
assert entry.get() == "ABCD-EFGH-JKMN"
entry._toggle()
entry._plain.insert(0, "My-own Password")
assert entry.get() == "My-own Password"
root.destroy()
"""


def test_typing_correcting_and_pasting():
    result = subprocess.run([sys.executable, "-c", SCRIPT], capture_output=True,
                            text=True, timeout=60,
                            cwd=pathlib.Path(__file__).parents[1])
    if result.returncode == 77:
        pytest.skip("no display")
    assert result.returncode == 0, result.stderr
