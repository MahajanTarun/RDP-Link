"""Access-password entry: one box per character, no dashes to type."""

import tkinter as tk
from tkinter import simpledialog

ALPHABET = frozenset("ABCDEFGHJKMNPQRSTUVWXYZ23456789")
LENGTH = 12


def clean(text):
    """The characters of `text` that can be part of a generated password."""
    return "".join(c for c in text.upper() if c in ALPHABET)[:LENGTH]


class CodeEntry(tk.Frame):
    def __init__(self, parent, on_submit=None, bg="#ffffff"):
        super().__init__(parent, bg=bg)
        self._submit = on_submit or (lambda: None)
        self._boxes = []
        self._row = tk.Frame(self, bg=bg)
        self._row.pack(anchor="w")
        for i in range(LENGTH):
            box = tk.Entry(self._row, width=2, justify="center", bg="#ffffff",
                           fg="#1f1f1f", insertbackground="#1f1f1f", relief="solid",
                           borderwidth=1, highlightthickness=1,
                           highlightbackground="#ffffff", highlightcolor="#1677ff",
                           font=("TkFixedFont", 15))
            box.pack(side="left", padx=(12 if i and i % 4 == 0 else 0, 3))
            box.bind("<KeyPress>", lambda e, n=i: self._key(e, n))
            box.bind("<<Paste>>", lambda e, n=i: self._paste(n))
            box.bind("<FocusIn>", lambda e: e.widget.selection_range(0, "end"))
            self._boxes.append(box)
        self._plain = tk.Entry(self, width=32, bg="#ffffff",
                               fg="#1f1f1f", insertbackground="#1f1f1f",
                               relief="solid", borderwidth=1, font=("TkDefaultFont", 13))
        self._plain.bind("<Return>", lambda _e: self._submit())
        self._other = tk.Label(self, bg=bg, fg="#1677ff", cursor="hand2",
                               text="Use a different password")
        self._other.bind("<Button-1>", lambda _e: self._toggle())
        self._other.pack(anchor="w", pady=(4, 0))
        self._use_plain = False

    def get(self):
        if self._use_plain:
            return self._plain.get().strip()
        bare = "".join(b.get() for b in self._boxes)
        if len(bare) == LENGTH:
            return "-".join((bare[:4], bare[4:8], bare[8:]))
        return ""

    def incomplete(self):
        """Some, but not all, of the boxes are filled."""
        return not self._use_plain and \
            0 < sum(bool(b.get()) for b in self._boxes) < LENGTH

    def focus_first(self):
        (self._plain if self._use_plain else self._boxes[0]).focus_set()

    def _toggle(self):
        self._use_plain = not self._use_plain
        if self._use_plain:
            self._row.pack_forget()
            self._plain.pack(anchor="w", before=self._other)
        else:
            self._plain.pack_forget()
            self._row.pack(anchor="w", before=self._other)
        self._other.configure(text="Use the 12 boxes" if self._use_plain
                              else "Use a different password")
        self.focus_first()

    def _set(self, n, text):
        self._boxes[n].delete(0, "end")
        self._boxes[n].insert(0, text)

    def _go(self, n):
        n = max(0, min(LENGTH - 1, n))
        self._boxes[n].focus_set()
        self._boxes[n].selection_range(0, "end")

    def fill(self, text, start=0):
        chars = clean(text)
        if len(chars) == LENGTH:
            start = 0
        for i, char in enumerate(chars[:LENGTH - start]):
            self._set(start + i, char)
        self._go(start + len(chars))

    def _paste(self, n):
        try:
            self.fill(self.clipboard_get(), n)
        except tk.TclError:
            pass
        return "break"

    def _key(self, event, n):
        key = event.keysym
        if key in ("Return", "KP_Enter"):
            self._submit()
        elif key == "BackSpace":
            if self._boxes[n].get():
                self._set(n, "")
            elif n:
                self._set(n - 1, "")
                self._go(n - 1)
        elif key == "Delete":
            self._set(n, "")
        elif key in ("Left", "Right"):
            self._go(n + (1 if key == "Right" else -1))
        elif key in ("Tab", "ISO_Left_Tab"):
            return None
        elif event.state & 0x4 or (event.state & 0x8 and
                                   self.tk.call("tk", "windowingsystem") == "aqua"):
            return None          # Ctrl/Cmd shortcuts such as paste
        elif clean(event.char):
            self._set(n, clean(event.char))
            self._go(n + 1)
        return "break"


def ask(parent, title="Remote Setu", message="Access password on the other device:"):
    """Ask for an access password; returns None when cancelled."""
    win = tk.Toplevel(parent, bg="#ffffff", padx=20, pady=16)
    win.title(title)
    win.resizable(False, False)
    result = []
    text = tk.Label(win, text=message, bg="#ffffff", fg="#1f1f1f")
    text.pack(anchor="w", pady=(0, 8))

    def done():
        value = entry.get()
        if value:
            result.append(value)
            win.destroy()
        else:
            text.configure(text="Fill in the whole password.", fg="#cf1322")
    entry = CodeEntry(win, on_submit=done)
    entry.pack(anchor="w")
    row = tk.Frame(win, bg="#ffffff")
    row.pack(anchor="e", pady=(14, 0))
    for label, command in (("Cancel", win.destroy), ("Connect", done)):
        tk.Button(row, text=label, command=command,
                  highlightbackground="#ffffff").pack(side="left", padx=(8, 0))
    win.bind("<Escape>", lambda _e: win.destroy())
    if parent.winfo_viewable():
        win.transient(parent)
    win.wait_visibility()
    win.grab_set()
    entry.focus_first()
    parent.wait_window(win)
    return result[0] if result else None


def ask_sign_in_code(parent, again=False):
    """Ask for the six digits of an authenticator app; None when cancelled."""
    message = ("That code did not work. Wait for the next one and try again:"
               if again else "Six-digit code from your authenticator app:")
    while True:
        value = simpledialog.askstring("Remote Setu", message, parent=parent)
        if value is None:
            return None
        digits = "".join(value.split())
        if len(digits) == 6 and digits.isdigit():
            return digits
        message = "The code has six digits:"
