"""Share a real Windows desktop and check what a guest receives.

Runs on the CI's Windows machine, and on any Windows PC:
    python scripts/windows-screen-test.py dist\\windows\\office-rdp.exe
It needs a signed-in desktop. Besides the picture it checks that only changed
parts are sent, that the pointer moves, and that plain connections from other
machines are refused. The picture is saved as windows-screen.jpg.
"""

import ctypes
import io
import json
import os
import socket
import ssl
import struct
import subprocess
import sys
import tempfile
import time
import tkinter as tk
import urllib.error
import urllib.request

from PIL import Image

PORT, PASSWORD = 18480, "ABCD-EFGH-JKMN"
TLS = ssl._create_unverified_context()      # the host signs its own certificate


def get(url, data=None):
    request = urllib.request.Request(url, data=data, headers={
        "X-Office-Password": PASSWORD, "Content-Type": "application/json"})
    with urllib.request.urlopen(request, timeout=15, context=TLS) as answer:
        return answer.status, answer.read()


def check(name, ok, detail=""):
    print(("PASS  " if ok else "FAIL  ") + name, detail, flush=True)
    if not ok:
        raise SystemExit(1)


def main():
    ctypes.windll.user32.SetProcessDPIAware()
    home = tempfile.mkdtemp()
    log = open(os.path.join(home, "host.log"), "w+")
    host = subprocess.Popen(
        [sys.argv[1], "--host", "--port", str(PORT), "--password", PASSWORD,
         "--no-public-ip"], stdout=log, stderr=log,
        env=dict(os.environ, USERPROFILE=home, APPDATA=home, LOCALAPPDATA=home))
    root = tk.Tk()
    root.overrideredirect(True)
    root.attributes("-topmost", True)
    root.geometry("300x200+100+100")
    root.configure(bg="#ff0000")
    root.update()
    base = f"https://127.0.0.1:{PORT}"
    try:
        for _ in range(60):
            root.update()
            try:
                status, picture = get(base + "/frame.jpg")
                break
            except (OSError, urllib.error.URLError):
                time.sleep(0.5)
        else:
            check("host answers", False)
        time.sleep(1)
        root.update()
        status, picture = get(base + "/frame.jpg")
        with open("windows-screen.jpg", "wb") as out:
            out.write(picture)
        image = Image.open(io.BytesIO(picture)).convert("RGB")
        size = tuple(ctypes.windll.user32.GetSystemMetrics(i) for i in (0, 1))
        check("the whole screen is captured", image.size == size, f"{image.size}")
        r, g, b = image.getpixel((250, 200))
        check("a red window is seen in its place", r > 200 and g < 60 and b < 60, f"{(r, g, b)}")

        _, whole = get(base + "/frame.delta?since=")
        tag = struct.unpack(">Q", whole[4:12])[0]
        root.configure(bg="#0000ff")
        root.update()
        status, part = get(f"{base}/frame.delta?wait=1&since={tag:x}")
        check("a change is sent in part", status == 200 and len(part) < len(whole),
              f"{len(part)} of {len(whole)} bytes")

        get(base + "/input", json.dumps({"type": "move", "x": 333, "y": 222}).encode())
        time.sleep(0.5)
        point = (ctypes.c_long * 2)()
        ctypes.windll.user32.GetCursorPos(ctypes.byref(point))
        check("the pointer moves", abs(point[0] - 333) < 3 and abs(point[1] - 222) < 3,
              f"{tuple(point)}")

        own = socket.gethostbyname(socket.gethostname())
        if not own.startswith("127."):
            try:
                status, _ = get(f"http://{own}:{PORT}/info")
            except urllib.error.HTTPError as refused:
                status = refused.code
            check("plain connections are refused", status == 426, f"status {status}")
    finally:
        root.destroy()
        host.terminate()
        host.wait(10)
        log.seek(0)
        print(log.read()[-1500:])


main()
