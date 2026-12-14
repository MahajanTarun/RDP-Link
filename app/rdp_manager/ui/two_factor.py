"""Set-up window for sign-in codes: scan the QR code, then confirm once."""

import json
import subprocess
import tkinter as tk


def set_up(parent, binary):
    """Returns True when two-factor login was turned on."""
    made = subprocess.run([binary, "--two-factor", "new"], capture_output=True,
                          text=True, check=True, timeout=10)
    data = json.loads(made.stdout)
    secret, rows = data["secret"], data["qr"]

    win = tk.Toplevel(parent, bg="#ffffff", padx=20, pady=16)
    win.title("Sign-in codes")
    win.resizable(False, False)
    result = []

    def label(text, **kw):
        options = {"bg": "#ffffff", "fg": "#1f1f1f", "wraplength": 340, "justify": "left"}
        item = tk.Label(win, text=text, **{**options, **kw})
        item.pack(anchor="w", pady=(0, 8))
        return item

    label("1. Scan this with an authenticator app on your phone.")
    cell = 5
    size = cell * len(rows)
    picture = tk.Canvas(win, width=size, height=size, bg="#ffffff", highlightthickness=0)
    picture.pack(pady=(0, 8))
    for y, row in enumerate(rows):
        for x, dark in enumerate(row):
            if dark == "1":
                picture.create_rectangle(x * cell, y * cell, (x + 1) * cell,
                                         (y + 1) * cell, fill="#000000", outline="")
    label("No camera? Type this key into the app:", fg="#595959")
    key = tk.Entry(win, width=40, relief="flat", bg="#ffffff", fg="#1f1f1f",
                   readonlybackground="#ffffff", font=("TkFixedFont", 11))
    key.insert(0, " ".join(secret[i:i + 4] for i in range(0, len(secret), 4)))
    key.configure(state="readonly")
    key.pack(anchor="w", pady=(0, 10))
    message = label("2. Enter the six-digit code it shows.")
    code = tk.Entry(win, width=10, justify="center", relief="solid", borderwidth=1,
                    bg="#ffffff", fg="#1f1f1f", insertbackground="#1f1f1f",
                    font=("TkFixedFont", 18))
    code.pack(anchor="w")

    def confirm(_event=None):
        # Both values go through standard input, not the process list.
        saved = subprocess.run([binary, "--two-factor", "save"], text=True,
                               input=f"{secret}\n{code.get()}\n",
                               capture_output=True, timeout=10)
        if saved.returncode == 0:
            result.append(True)
            win.destroy()
            return
        message.configure(text="That code is not right. Check the clock on both "
                          "devices and enter the next code.", fg="#cf1322")
        code.delete(0, "end")

    label("Lost your phone? Turn sign-in codes off here, at this computer.",
          fg="#595959").pack_configure(pady=(12, 0))
    buttons = tk.Frame(win, bg="#ffffff")
    buttons.pack(anchor="e", pady=(14, 0))
    for text, command in (("Cancel", win.destroy), ("Turn on", confirm)):
        tk.Button(buttons, text=text, command=command,
                  highlightbackground="#ffffff").pack(side="left", padx=(8, 0))
    code.bind("<Return>", confirm)
    win.bind("<Escape>", lambda _e: win.destroy())
    if parent.winfo_viewable():
        win.transient(parent)
    win.wait_visibility()
    win.grab_set()
    code.focus_set()
    parent.wait_window(win)
    return bool(result)
