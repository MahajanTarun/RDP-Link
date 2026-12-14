"""Remote Setu guest viewer (Tk).

Connects to a host agent over HTTP, renders screen frames, forwards mouse and
keyboard input, and syncs the clipboard. Works against the desktop Go agent and
the Android host service.
"""

import http.client
import io
import json
import os
import queue
import sys
import tempfile
import shutil
import subprocess
import threading
import time
import tkinter as tk
import urllib.error
import urllib.parse
import urllib.request
import webbrowser
from tkinter import filedialog, messagebox, simpledialog, ttk

from rdp_manager import framedelta, hostauth
from rdp_manager.ui import code_entry
from rdp_manager.logo import LOGO_PNG

POLL_MS = 60

# Ant Design 5 light palette for the viewer chrome. The remote image keeps its
# own colours; the surrounding UI stays bright, calm and high-contrast.
BG = "#f5f5f5"
SURFACE = "#ffffff"
BORDER = "#d9d9d9"
SPLIT = "#f0f0f0"
TEXT = "#1f1f1f"
MUTED = "#595959"
ACCENT = "#1677ff"
ACCENT_HOVER = "#4096ff"
ACCENT_SOFT = "#e6f4ff"
OK_SOFT = "#f6ffed"
OK_TEXT = "#389e0d"
WARN_SOFT = "#fffbe6"
WARN_TEXT = "#d48806"
ERROR_SOFT = "#fff2f0"
ERROR_TEXT = "#cf1322"
CANVAS_BG = "#f0f0f0"

try:  # optional, gives smooth scaling and JPEG support
    from PIL import Image, ImageTk

    HAVE_PIL = True
except Exception:  # pragma: no cover - depends on the runtime image
    HAVE_PIL = False


CONFIG_DIR = os.path.join(os.path.expanduser("~"), ".config", "office-rdp")
VIEWER_CONFIG = os.path.join(CONFIG_DIR, "viewer.json")


def _load_viewer_settings(host):
    try:
        with open(VIEWER_CONFIG) as fh:
            data = json.load(fh)
        return data.get(host, {})
    except Exception:
        return {}


def _save_viewer_settings(host, values):
    try:
        os.makedirs(CONFIG_DIR, exist_ok=True)
        data = {}
        try:
            with open(VIEWER_CONFIG) as fh:
                data = json.load(fh)
        except Exception:
            data = {}
        data[host] = values
        with open(VIEWER_CONFIG, "w") as fh:
            json.dump(data, fh, indent=2)
    except Exception:
        pass


class Chip(tk.Label):
    """Toolbar button that keeps its colours on every platform.

    ``tk.Button`` ignores ``bg``/``fg`` under the native macOS Aqua theme, which
    makes themed buttons invisible. A ``Label`` with a click binding and a
    hairline border renders identically on macOS, Windows and Linux.
    """

    def __init__(self, parent, text, command, primary=False):
        self._command = command
        self._primary = primary
        self._base = ACCENT if primary else SURFACE
        super().__init__(
            parent, text=text, bg=self._base,
            fg="#ffffff" if primary else TEXT,
            padx=13, pady=5, cursor="hand2", borderwidth=0,
            highlightthickness=1,
            highlightbackground=ACCENT if primary else BORDER,
            highlightcolor=ACCENT if primary else BORDER)
        self.bind("<Button-1>", lambda _event: self._command())
        self.bind("<Enter>", lambda _event: self._on_hover(True))
        self.bind("<Leave>", lambda _event: self._on_hover(False))

    def _on_hover(self, inside):
        if self._primary:
            self.configure(bg=ACCENT_HOVER if inside else ACCENT)
        else:
            self.configure(fg=ACCENT_HOVER if inside else TEXT,
                           highlightbackground=ACCENT_HOVER if inside else BORDER)


class InputSender:
    """Sends input events to the host from a background thread.

    Two things matter here: the Tk thread must never block on the network,
    and the connection must be reused. Opening a new TCP connection for every
    mouse move made the viewer freeze on a slow link.
    """

    def __init__(self, host_url, password, stop_event):
        self.password = password
        self.stop = stop_event
        self.queue = queue.Queue(maxsize=256)
        self._conn = None
        self.set_host(host_url)
        self._thread = threading.Thread(target=self._run, daemon=True)

    def start(self):
        self._thread.start()

    def set_host(self, host_url):
        self.host_url = host_url.rstrip("/")
        self._parts = urllib.parse.urlsplit(self.host_url)
        self._prefix = self._parts.path.rstrip("/")

    def send(self, payload):
        """Queue an event; the oldest event is dropped when the queue is full."""
        try:
            self.queue.put_nowait(payload)
        except queue.Full:
            try:
                self.queue.get_nowait()
            except queue.Empty:
                pass
            try:
                self.queue.put_nowait(payload)
            except queue.Full:
                pass

    # -- internals --------------------------------------------------------
    def _run(self):
        while not self.stop.is_set():
            try:
                first = self.queue.get(timeout=0.2)
            except queue.Empty:
                continue
            batch = [first]
            while True:
                try:
                    batch.append(self.queue.get_nowait())
                except queue.Empty:
                    break
            self._flush(batch)

    def _flush(self, batch):
        """Send the batch, keeping only the last pointer move."""
        pending_move = None
        for event in batch:
            if event.get("type") == "move":
                pending_move = event
                continue
            if pending_move is not None:
                self._post(pending_move)
                pending_move = None
            self._post(event)
        if pending_move is not None:
            self._post(pending_move)

    def _post(self, payload):
        body = json.dumps(payload).encode()
        headers = hostauth.auth_for(self.host_url, self.password).headers(
            {"Content-Type": "application/json",
             "Content-Length": str(len(body))})
        path = (self._prefix or "") + "/input"
        for _attempt in (0, 1):
            try:
                if self._conn is None:
                    self._conn = self._connect()
                self._conn.request("POST", path, body=body, headers=headers)
                response = self._conn.getresponse()
                response.read()
                return
            except Exception:
                self._close()
        return

    def _connect(self):
        host = self._parts.hostname or "127.0.0.1"
        port = self._parts.port or (443 if self._parts.scheme == "https" else 80)
        if self._parts.scheme == "https":
            return http.client.HTTPSConnection(
                host, port, timeout=3,
                context=hostauth.connection_context(self.host_url))
        return http.client.HTTPConnection(host, port, timeout=3)

    def _close(self):
        if self._conn is not None:
            try:
                self._conn.close()
            except Exception:
                pass
            self._conn = None

class Viewer:
    def __init__(self, host_url, password=None):
        self.host_url = host_url.rstrip("/")
        self.password = password
        # A self-signed host is trusted by its pinned fingerprint only.
        hostauth.install_pin(self.host_url,
                             os.environ.get("RDPLINK_TLS_FINGERPRINT", ""))
        # The address as given names the saved window settings; host_url may
        # change to the encrypted address once the host has answered.
        self._given_url = self.host_url
        self._settings = _load_viewer_settings(self._given_url)
        self.root = tk.Tk()
        self.root.title(f"Remote Setu — {self.host_url}")
        self.root.geometry(self._settings.get("geometry", "1200x760"))
        self.root.minsize(480, 360)
        self.root.configure(bg=BG)
        style = ttk.Style(self.root)
        style.configure("TCombobox", fieldbackground=SURFACE, background=SURFACE,
                        foreground=TEXT, bordercolor=BORDER, arrowcolor=MUTED,
                        padding=(8, 4))

        toolbar = tk.Frame(self.root, bg=SURFACE)
        toolbar.pack(fill="x")
        tk.Frame(self.root, bg=SPLIT, height=1).pack(fill="x")

        # Only the status, More and Disconnect stay on the bar, so nothing
        # overlaps in a small window. Same layout as the browser viewer.
        Chip(toolbar, "Disconnect", self._close).pack(side="right", padx=(0, 14))
        self.more_chip = Chip(toolbar, "More", self._show_more)
        self.more_chip.pack(side="right", padx=(0, 8))
        self.zoom_var = tk.StringVar(value=self._settings.get("mode", "Fit"))
        self.display_var = tk.StringVar(value="")
        self.more_menu = tk.Menu(self.root, tearoff=False)
        size = tk.Menu(self.more_menu, tearoff=False)
        for label in ("Fit", "Fill", "1:1", "50%", "75%", "100%", "125%", "150%"):
            size.add_radiobutton(label=label, value=label, variable=self.zoom_var,
                                 command=self._on_mode_change)
        self.more_menu.add_cascade(label="Size", menu=size)
        self.display_menu = tk.Menu(self.more_menu, tearoff=False)
        self.more_menu.add_command(label="Match window", command=self._match_window)
        self.more_menu.add_command(label="Full screen", command=self._toggle_fullscreen)
        self.more_menu.add_separator()
        self.more_menu.add_command(label="Send a file…", command=self._upload_file)
        self.more_menu.add_command(label="Get a file…", command=self._download_file)
        self.more_menu.add_command(label="Remote audio on or off", command=self._toggle_audio)
        self.more_menu.add_command(label="Devices and files", command=self._open_devices)

        brand = tk.Frame(toolbar, bg=SURFACE)
        brand.pack(side="left", padx=(16, 0), pady=8)
        self._logo = tk.PhotoImage(data=LOGO_PNG).subsample(4)
        tk.Label(brand, image=self._logo, bg=SURFACE).pack(side="left", padx=(0, 8))
        tk.Label(brand, text="Remote", bg=SURFACE, fg=TEXT,
                 font=("TkDefaultFont", 15, "bold")).pack(side="left")
        tk.Label(brand, text="Setu", bg=SURFACE, fg=ACCENT,
                 font=("TkDefaultFont", 15, "bold")).pack(side="left")

        self.status = tk.Label(toolbar, text="Connecting…", bg=WARN_SOFT,
                               fg=WARN_TEXT, padx=10, pady=3,
                               font=("TkDefaultFont", 10))
        self.status.pack(side="left", padx=(16, 0))

        stage = tk.Frame(self.root, bg=CANVAS_BG)
        stage.pack(fill="both", expand=True)
        stage.rowconfigure(0, weight=1)
        stage.columnconfigure(0, weight=1)
        self.canvas = tk.Canvas(stage, bg=CANVAS_BG, highlightthickness=0)
        self.vbar = ttk.Scrollbar(stage, orient="vertical", command=self.canvas.yview)
        self.hbar = ttk.Scrollbar(stage, orient="horizontal", command=self.canvas.xview)
        self.canvas.configure(yscrollcommand=self.vbar.set,
                              xscrollcommand=self.hbar.set)
        self.canvas.grid(row=0, column=0, sticky="nsew")
        self.canvas.bind("<Configure>", self._on_configure)
        self.canvas.focus_set()

        self.photo = None
        self._pil_image = None
        self._frame_size = (0, 0)
        self._offset = (0, 0)
        self._scale = 1.0
        self._last_clip = ""
        self._last_remote = ""
        self._stop = False
        self._token = ""
        self._token_expiry = 0
        self._drag_active = False
        self._resize_after = None
        self._move_after = None
        self._pending_move = None
        self._sender_stop = threading.Event()
        # Nothing is sent until the device has accepted the password.
        self._ready = threading.Event()
        self._asking = False
        self._conn = None
        self._slot = None
        self._slot_lock = threading.Lock()
        self._delay = 0.0
        self._sharp_after = None
        self._sender = InputSender(self.host_url, self.password,
                                   self._sender_stop)
        self._sender.start()
        self._frame_path = "/frame.jpg" if HAVE_PIL else "/frame.png"
        self._delta = framedelta.Picture() if HAVE_PIL else None
        self._tmp = tempfile.NamedTemporaryFile(
            suffix=".jpg" if HAVE_PIL else ".png", delete=False)
        self._tmp.close()
        self._frame_count = 0
        self._fps_started = time.time()

        self.canvas.bind("<Motion>", self._on_move)
        self.canvas.bind("<ButtonPress-1>", self._on_press)
        self.canvas.bind("<ButtonRelease-1>", self._on_release)
        self.canvas.bind("<Button-3>", self._on_right_click)
        self.canvas.bind("<MouseWheel>", self._on_wheel)
        self.canvas.bind("<Button-4>", lambda e: self._on_wheel(e, 1))
        self.canvas.bind("<Button-5>", lambda e: self._on_wheel(e, -1))
        self.root.bind("<Key>", self._on_key)
        self.root.bind("<F11>", self._toggle_fullscreen)
        self.root.protocol("WM_DELETE_WINDOW", self._close)

        threading.Thread(target=self._loop, daemon=True).start()
        threading.Thread(target=self._clip_loop, daemon=True).start()

    # -- devices -------------------------------------------------------------
    def _show_more(self):
        self.more_menu.tk_popup(
            self.more_chip.winfo_rootx(),
            self.more_chip.winfo_rooty() + self.more_chip.winfo_height() + 4)

    def _update_scrollbars(self):
        """Scrollbars are shown only when the picture is larger than the window."""
        scaled = self.zoom_var.get() not in ("Fit", "Fill")
        width, height = (n * self._scale for n in self._frame_size)
        for bar, on, where in (
                (self.vbar, scaled and height > self.canvas.winfo_height() + 1,
                 {"row": 0, "column": 1, "sticky": "ns"}),
                (self.hbar, scaled and width > self.canvas.winfo_width() + 1,
                 {"row": 1, "column": 0, "sticky": "ew"})):
            if on and not bar.winfo_ismapped():
                bar.grid(**where)
            elif not on and bar.winfo_ismapped():
                bar.grid_remove()

    def _open_devices(self):
        """Open the control panel, which hosts audio/camera/serial/ports."""
        # The control panel asks for the password itself and exchanges it for
        # a session cookie. Do not put the credential in a browser URL.
        webbrowser.open(self.host_url + "/ui")
        self._set_status("Opened device panel in the browser", "connecting")

    def _toggle_audio(self):
        if getattr(self, "_audio_proc", None) is not None:
            self._audio_proc.terminate()
            self._audio_proc = None
            self._set_status("Remote audio stopped", "connecting")
            return
        player = shutil.which("ffplay")
        if not player:
            self._set_status("ffplay is not installed on this device", "error")
            return
        try:
            self._audio_proc = subprocess.Popen(
                [player, "-nodisp", "-autoexit", "-loglevel", "quiet",
                 self._media_url("/audio")])
            self._set_status("Playing remote audio", "live")
        except Exception as exc:
            self._set_status(f"Audio failed: {exc}", "error")

    # -- rendering -----------------------------------------------------------
    def _zoom_scale(self, canvas_w, canvas_h, image_w, image_h):
        mode = self.zoom_var.get() if hasattr(self, "zoom_var") else "Fit"
        if mode == "Fit":
            return min(canvas_w / image_w, canvas_h / image_h)  # may upscale
        if mode == "Fill":
            return max(canvas_w / image_w, canvas_h / image_h)
        if mode == "1:1":
            return 1.0
        try:
            return int(mode.rstrip("%")) / 100.0
        except ValueError:
            return 1.0

    def _on_mode_change(self):
        self._settings["mode"] = self.zoom_var.get()
        _save_viewer_settings(self._given_url, self._settings)
        self._render_current()

    def _match_window(self):
        if not self._frame_size[0]:
            return
        iw, ih = self._frame_size
        sw = self.root.winfo_screenwidth()
        sh = self.root.winfo_screenheight()
        scale = min(sw * 0.8 / iw, sh * 0.8 / ih, 1.5)
        width = max(int(iw * scale), 640)
        height = max(int(ih * scale) + 56, 480)  # toolbar
        self.root.geometry(f"{width}x{height}+80+60")
        self.root.after(120, self._render_current)

    def _load_displays(self):
        try:
            request = urllib.request.Request(
                self.host_url + "/displays", headers=self._auth_headers())
            with urllib.request.urlopen(request, timeout=4) as response:
                data = json.load(response)
            items = data.get("displays") or []
            if len(items) < 2:
                return
            values = []
            for item in items:
                size = f"{item.get('width')}×{item.get('height')}" if item.get("width") else ""
                values.append(f"Display {item['index'] + 1} {size}".strip())
            active = int(data.get("active", 0))
            if 0 <= active < len(values):
                self.display_var.set(values[active])
            first = not getattr(self, "_displays", None)
            self._displays, self._display_names = items, values
            self.display_menu.delete(0, "end")
            for value in values:
                self.display_menu.add_radiobutton(
                    label=value, value=value, variable=self.display_var,
                    command=self._switch_display)
            if first:
                self.more_menu.insert_cascade(1, label="Display", menu=self.display_menu)
        except Exception:
            pass

    def _switch_display(self, _event=None):
        try:
            index = self._display_names.index(self.display_var.get())
        except (AttributeError, ValueError):
            return
        try:
            body = json.dumps({"index": index}).encode()
            req = urllib.request.Request(
                self._auth_url("/display"), data=body, method="POST",
                headers=self._auth_headers({"Content-Type": "application/json"}))
            with urllib.request.urlopen(req, timeout=5):
                pass
            self._set_status(f"Switched to display {index + 1}", "connecting")
        except Exception as exc:
            self._set_status(f"Display switch failed: {exc}", "error")

    def _on_configure(self, _event=None):
        # Resizing fires dozens of events per second. Re-render once the
        # window settles instead of on every intermediate size.
        if self._resize_after is not None:
            try:
                self.root.after_cancel(self._resize_after)
            except Exception:
                pass
        self._resize_after = self.root.after(60, self._render_resized)

    def _render_resized(self):
        self._resize_after = None
        self._render_current()

    def _render_current(self):
        if getattr(self, "_pil_image", None) is None and getattr(self, "photo", None) is None:
            return
        if HAVE_PIL and self._pil_image is not None:
            self._render_pil()
        else:
            self._render_plain()

    # -- status --------------------------------------------------------------
    def _set_status(self, text, kind="live"):
        palette = {
            "live": (OK_SOFT, OK_TEXT),
            "connecting": (WARN_SOFT, WARN_TEXT),
            "error": (ERROR_SOFT, ERROR_TEXT),
        }
        bg, fg = palette.get(kind, (ACCENT_SOFT, ACCENT))
        self.status.configure(text=text, bg=bg, fg=fg)

    # -- networking ----------------------------------------------------------
    def _auth_url(self, path, first=True):
        """Build a URL for a request that carries the password as a header."""
        return self.host_url + path

    def _session_token(self):
        """Exchange the password for a short-lived media token.

        Media players such as ffplay cannot send headers, so they get a
        purpose-scoped token in the URL instead of the password or a full
        session. The token expires after two minutes and only works on
        read-only media paths.
        """
        if self._token and time.time() < self._token_expiry:
            return self._token
        if not self.password:
            return ""
        try:
            request = urllib.request.Request(
                self.host_url + "/media-token", method="POST", data=b"{}",
                headers=self._auth_headers(
                    {"Content-Type": "application/json"}))
            with urllib.request.urlopen(request, timeout=5) as response:
                data = json.load(response)
            self._token = data.get("token") or ""
            expires = int(data.get("expiresIn") or 120)
            # Refresh a little before the server-side expiry.
            self._token_expiry = time.time() + max(30, expires - 15)
        except Exception:
            self._token = ""
            self._token_expiry = 0
        return self._token

    def _media_url(self, path):
        """URL for a media element, authenticated with a media token."""
        token = self._session_token()
        if not token:
            return self.host_url + path
        sep = "&" if "?" in path else "?"
        return self.host_url + path + sep + "token=" + urllib.parse.quote(token)

    def _auth_headers(self, extra=None):
        # A challenge-response session: the password itself is not sent.
        return hostauth.auth_for(self.host_url, self.password).headers(extra)

    def _fetch(self, path, headers=None):
        request = urllib.request.Request(self._auth_url(path),
                                         headers=self._auth_headers(headers))
        with urllib.request.urlopen(request, timeout=3) as response:
            return response.read(), dict(response.headers)

    def _fetch_bytes(self, path, headers=None):
        return self._fetch(path, headers)[0]

    def _post(self, payload):
        """Queue an input event; the sender thread does the network work."""
        if self._ready.is_set():
            self._sender.send(payload)

    def _post_clip(self, text):
        try:
            request = urllib.request.Request(
                self._auth_url("/clipboard"),
                data=json.dumps({"text": text}).encode(),
                headers=self._auth_headers({"Content-Type": "application/json"}),
            )
            urllib.request.urlopen(request, timeout=3)
        except Exception:
            pass

    # -- frame loop ----------------------------------------------------------
    def _on_tk(self, func, *args):
        """Run `func` on the Tk thread, unless the window is closing."""
        try:
            self.root.after(0, func, *args)
        except Exception:
            pass

    def _wait(self, seconds):
        self._sender_stop.wait(seconds)

    def _settle_link(self):
        """Switch to the encrypted address when the host has one."""
        try:
            secure = hostauth.secure_base(self.host_url, timeout=5)
        except Exception:
            return                       # offline: tried again after a pause
        if secure != self.host_url:
            self._drop_connection()
            self._sender.set_host(secure)
            self.host_url = secure

    def _sign_in_problem(self):
        """Why no request may be sent yet: "" when signed in."""
        if not self.password:
            return "password"
        auth = hostauth.auth_for(self.host_url, self.password)
        headers = auth.headers()
        if headers:
            return ""
        return auth.problem or "offline"

    def _handle_problem(self, problem):
        self._ready.clear()
        if problem == "password":
            if not self._asking:
                self._asking = True
                self._on_tk(self._ask_password)
            while self._asking and not self._stop:
                self._wait(0.2)
        elif problem == "code":
            if not self._asking:
                self._asking = True
                self._on_tk(self._ask_code)
            while self._asking and not self._stop:
                self._wait(0.2)
        elif problem == "impostor":
            self._on_tk(self._set_status, "Stopped: this is not the device it "
                        "claims to be, or someone is intercepting the connection",
                        "error")
            self._wait(15)
        elif problem == "busy":
            self._on_tk(self._set_status, "Too many attempts. Trying again soon…", "error")
            self._wait(20)
        else:
            self._on_tk(self._set_status, "Can't reach the device. Retrying…", "error")
            self._wait(2)
            self._settle_link()

    def _ask_password(self):
        tried = bool(self.password)
        self._set_status("Wrong password" if tried else "Password needed", "error")
        value = code_entry.ask(
            self.root, message="Wrong password. Try again:" if tried
            else "Access password on the other device:")
        if not value:
            self._close()
            return
        hostauth.forget(self.host_url, self.password)
        self.password = value.strip()
        hostauth.forget(self.host_url, self.password)
        self._sender.password = self.password
        self._set_status("Connecting…", "connecting")
        self._asking = False

    def _ask_code(self):
        auth = hostauth.auth_for(self.host_url, self.password)
        self._set_status("Sign-in code needed", "connecting")
        value = code_entry.ask_sign_in_code(
            self.root, again=auth.code_refused)
        if not value:
            self._close()
            return
        auth.give_code(value)
        self._set_status("Connecting…", "connecting")
        self._asking = False

    def _loop(self):
        etag = ""
        self._settle_link()
        while not self._stop:
            problem = self._sign_in_problem()
            if problem:
                self._handle_problem(problem)
                continue
            try:
                status, reply, data, spent = self._get_frame(etag)
                if status == 404 and self._delta is not None:
                    self._delta = None       # an older host: whole pictures
                    continue
                if status in (204, 304):
                    self._signed_in()
                    if spent < 0.1:      # an older host that does not wait
                        self._wait(POLL_MS / 1000.0)
                    continue
                if status == 401:
                    auth = hostauth.auth_for(self.host_url, self.password)
                    if auth.uses_password:
                        self._handle_problem("password")
                    else:
                        auth.invalidate()   # expired: sign in again
                        self._wait(0.5)
                    continue
                if status == 429:
                    self._handle_problem("busy")
                    continue
                if status == 503:
                    self._signed_in()
                    self._on_tk(self._set_status, "Waiting for the picture…", "connecting")
                    self._wait(1)
                    continue
                if status != 200:
                    raise OSError(f"HTTP {status}")
                etag = reply.get("ETag") or ""
                self._signed_in()
                got = time.time()
                try:
                    age = float(reply.get("X-Frame-Age") or 0) / 1000.0
                except ValueError:
                    age = 0.0
                if HAVE_PIL:
                    # Decode off the Tk thread; only drawing stays on it.
                    if (self._delta is not None and "octet-stream"
                            in (reply.get("Content-Type") or "")):
                        data = self._delta.apply(data)
                    else:
                        self._delta = None
                        data = Image.open(io.BytesIO(data)).convert("RGB")
                self._offer(data, got - age)
            except Exception:
                self._drop_connection()
                self._handle_problem("offline")
        self._drop_connection()

    # One connection is kept open: a new one per picture adds a delay.
    def _drop_connection(self):
        conn, self._conn = self._conn, None
        if self._delta is not None:
            self._delta.reset()
        if conn is not None:
            try:
                conn.close()
            except Exception:
                pass

    def _get_frame(self, etag):
        headers = self._auth_headers({"If-None-Match": etag} if etag else {})
        parts = urllib.parse.urlsplit(self.host_url)
        for attempt in (0, 1):
            reused = self._conn is not None
            try:
                if not reused:
                    if parts.scheme == "https":
                        self._conn = http.client.HTTPSConnection(
                            parts.hostname, parts.port or 443, timeout=5,
                            context=hostauth.connection_context(self.host_url))
                    else:
                        self._conn = http.client.HTTPConnection(
                            parts.hostname, parts.port or 80, timeout=5)
                started = time.time()
                path = self._frame_path + "?wait=1"
                if self._delta is not None:
                    path = "/frame.delta?wait=1&since=" + self._delta.tag
                self._conn.request("GET", parts.path.rstrip("/") + path,
                                   headers=headers)
                response = self._conn.getresponse()
                return (response.status, response.headers, response.read(),
                        time.time() - started)
            except Exception:
                self._drop_connection()
                if attempt or not reused:
                    raise

    # Only the newest picture is kept. Queueing every picture made the window
    # fall further and further behind whenever drawing was slower than the link.
    def _offer(self, data, taken):
        with self._slot_lock:
            waiting = self._slot is not None
            self._slot = (data, taken)
        if not waiting:
            self._on_tk(self._draw_newest)

    def _draw_newest(self):
        with self._slot_lock:
            item, self._slot = self._slot, None
        if item is None or self._stop:
            return
        data, taken = item
        if HAVE_PIL:
            self._update_image(data)
        else:
            with open(self._tmp.name, "wb") as fh:
                fh.write(data)
            self._update(self._tmp.name)
        self.root.update_idletasks()
        self._delay = time.time() - taken

    def _signed_in(self):
        if not self._ready.is_set():
            self._ready.set()
            self._on_tk(self._load_displays)

    def _update_image(self, image):
        try:
            self._frame_size = image.size
            self._pil_image = image
            self._render_pil(fast=True)
            # Redraw with better quality once the picture stops changing.
            if self._sharp_after is not None:
                self.root.after_cancel(self._sharp_after)
            self._sharp_after = self.root.after(250, self._sharpen)
            self._tick_fps()
        except Exception as exc:
            self._set_status(f"Decode error: {exc}", "error")

    def _sharpen(self):
        self._sharp_after = None
        self._render_current()

    def _tick_fps(self):
        self._frame_count += 1
        elapsed = max(time.time() - self._fps_started, 0.001)
        if elapsed >= 1.0:
            fps = self._frame_count / elapsed
            self._frame_count = 0
            self._fps_started = time.time()
            self._set_status(
                f"{self._frame_size[0]}×{self._frame_size[1]} · {fps:.0f} fps"
                f" · {self._delay * 1000:.0f} ms")

    def _update(self, path):
        try:
            if HAVE_PIL:
                image = Image.open(path)
                self._frame_size = image.size
                image = image.convert("RGB")
                self._pil_image = image
                self._render_pil()
            else:
                self.photo = tk.PhotoImage(file=path)
                self._frame_size = (self.photo.width(), self.photo.height())
                self._render_plain()
            self._tick_fps()
        except Exception as exc:
            self._set_status(f"Decode error: {exc}", "error")

    def _render_pil(self, fast=False):
        quality = Image.BILINEAR if fast else Image.LANCZOS
        canvas_w = max(self.canvas.winfo_width(), 1)
        canvas_h = max(self.canvas.winfo_height(), 1)
        image_w, image_h = self._frame_size
        mode = self.zoom_var.get() if hasattr(self, "zoom_var") else "Fit"

        if mode == "Fill":
            target = canvas_w / canvas_h
            if image_w / image_h > target:
                crop_w = max(int(image_h * target), 1)
                crop_h = image_h
                left, top = (image_w - crop_w) // 2, 0
            else:
                crop_w = image_w
                crop_h = max(int(image_w / target), 1)
                left, top = 0, (image_h - crop_h) // 2
            resized = self._pil_image.crop(
                (left, top, left + crop_w, top + crop_h)).resize(
                    (canvas_w, canvas_h), quality)
            self.photo = ImageTk.PhotoImage(resized)
            self._scale = canvas_w / crop_w
            # The crop origin, in canvas pixels, so pointer positions map
            # back to the full remote frame and not to the cropped one.
            self._offset = (-left * self._scale, -top * self._scale)
            self.canvas.delete("frame")
            self.canvas.create_image(0, 0, anchor="nw", image=self.photo, tags="frame")
            self.canvas.configure(scrollregion=(0, 0, canvas_w, canvas_h))
            self._update_scrollbars()
            return

        scale = self._zoom_scale(canvas_w, canvas_h, image_w, image_h)
        width = max(int(image_w * scale), 1)
        height = max(int(image_h * scale), 1)
        resized = self._pil_image.resize((width, height), quality)
        self.photo = ImageTk.PhotoImage(resized)
        self._scale = scale
        self._offset = (max((canvas_w - width) // 2, 0),
                        max((canvas_h - height) // 2, 0))
        self.canvas.delete("frame")
        self.canvas.create_image(self._offset[0], self._offset[1], anchor="nw",
                                 image=self.photo, tags="frame")
        self.canvas.configure(scrollregion=(0, 0, max(width, canvas_w),
                                            max(height, canvas_h)))
        self._update_scrollbars()

    def _render_plain(self):
        canvas_w = max(self.canvas.winfo_width(), 1)
        canvas_h = max(self.canvas.winfo_height(), 1)
        image_w, image_h = self._frame_size
        factor = 1
        while (image_w // factor > canvas_w or image_h // factor > canvas_h) and factor < 8:
            factor += 1
        shown = self.photo
        if factor > 1:
            shown = self.photo.subsample(factor, factor)
        self._scale = 1.0 / factor
        width, height = shown.width(), shown.height()
        self._offset = ((canvas_w - width) // 2, (canvas_h - height) // 2)
        self._shown = shown
        self.canvas.delete("frame")
        self.canvas.create_image(self._offset[0], self._offset[1], anchor="nw",
                                 image=shown, tags="frame")

    # -- input ---------------------------------------------------------------
    def _to_remote(self, x, y):
        rx = (self.canvas.canvasx(x) - self._offset[0]) / max(self._scale, 0.0001)
        ry = (self.canvas.canvasy(y) - self._offset[1]) / max(self._scale, 0.0001)
        return int(rx), int(ry)

    def _on_move(self, event):
        # Throttle the pointer: the browser viewer sends at most one move
        # every 40 ms, and the host cannot use more than that anyway.
        self._pending_move = self._to_remote(event.x, event.y)
        if self._move_after is not None:
            return
        self._move_after = self.root.after(40, self._flush_move)

    def _flush_move(self):
        self._move_after = None
        if self._pending_move is None:
            return
        x, y = self._pending_move
        self._pending_move = None
        self._post({"type": "move", "x": x, "y": y})

    def _on_press(self, event):
        x, y = self._to_remote(event.x, event.y)
        self._drag_active = True
        self._post({"type": "down", "x": x, "y": y, "button": 1})

    def _on_release(self, event):
        if not self._drag_active:
            return
        self._drag_active = False
        x, y = self._to_remote(event.x, event.y)
        self._post({"type": "up", "x": x, "y": y, "button": 1})

    def _on_click(self, event):
        x, y = self._to_remote(event.x, event.y)
        self._post({"type": "click", "x": x, "y": y, "button": 1})

    def _on_right_click(self, event):
        x, y = self._to_remote(event.x, event.y)
        self._post({"type": "click", "x": x, "y": y, "button": 3})

    def _on_wheel(self, event, direction=None):
        if direction is None:
            direction = 1 if getattr(event, "delta", 0) > 0 else -1
        self._post({"type": "wheel", "delta": direction})

    def _on_key(self, event):
        special = {
            "Return": "enter", "BackSpace": "backspace", "Escape": "escape",
            "Tab": "tab", "Home": "home", "Left": "left", "Right": "right",
            "Up": "up", "Down": "down", "Delete": "delete",
        }
        if event.keysym in special:
            self._post({"type": "key", "key": special[event.keysym]})
        elif event.char:
            self._post({"type": "text", "text": event.char})

    def _toggle_fullscreen(self, event=None):
        self.root.attributes("-fullscreen", not self.root.attributes("-fullscreen"))

    # -- clipboard -----------------------------------------------------------
    def _clip_loop(self):
        while not self._stop:
            if not self._ready.wait(1.0):
                continue
            try:
                remote = json.loads(self._fetch_bytes("/clipboard")).get("text", "")
                if remote != self._last_remote:
                    self._last_remote = remote
                    self.root.after(0, lambda t=remote: self._set_local_clip(t))
                try:
                    local = self.root.clipboard_get()
                except Exception:
                    local = ""
                if local != self._last_clip and local != self._last_remote:
                    self._last_clip = local
                    self._post_clip(local)
            except Exception:
                pass
            time.sleep(1.0)

    def _set_local_clip(self, text):
        try:
            self.root.clipboard_clear()
            self.root.clipboard_append(text)
        except Exception:
            pass

    # -- files ---------------------------------------------------------------
    def _upload_file(self):
        path = filedialog.askopenfilename()
        if not path:
            return
        try:
            with open(path, "rb") as fh:
                boundary = "----office-rdp"
                parts = [
                    ("--" + boundary).encode(),
                    ('Content-Disposition: form-data; name="file"; filename="%s"'
                     % os.path.basename(path)).encode(),
                    b"Content-Type: application/octet-stream",
                    b"",
                    fh.read(),
                    ("--" + boundary + "--").encode(),
                ]
                body = b"\r\n".join(parts)
                # The name is passed explicitly so hosts that do not read
                # the multipart filename still store it correctly.
                request = urllib.request.Request(
                    self._auth_url("/upload?name=" +
                                   urllib.parse.quote(os.path.basename(path))),
                    data=body,
                    headers=self._auth_headers(
                        {"Content-Type": "multipart/form-data; boundary=" + boundary}),
                )
                urllib.request.urlopen(request, timeout=30)
                messagebox.showinfo("Remote Setu", "Upload complete")
        except Exception as exc:
            messagebox.showerror("Remote Setu", str(exc))

    def _download_file(self):
        name = simpledialog.askstring("Remote Setu", "File name on the remote device:")
        if not name:
            return
        try:
            request = urllib.request.Request(
                self._auth_url("/download?name=" + urllib.parse.quote(name)),
                headers=self._auth_headers())
            with urllib.request.urlopen(request, timeout=30) as response:
                data = response.read()
            path = filedialog.asksaveasfilename(initialfile=name)
            if path:
                with open(path, "wb") as fh:
                    fh.write(data)
                messagebox.showinfo("Remote Setu", "Download complete")
        except Exception as exc:
            messagebox.showerror("Remote Setu", str(exc))

    def _close(self):
        self._stop = True
        self._ready.clear()
        self._sender_stop.set()
        if self._move_after is not None:
            try:
                self.root.after_cancel(self._move_after)
            except Exception:
                pass
        for pending in (self._resize_after, self._sharp_after):
            if pending is not None:
                try:
                    self.root.after_cancel(pending)
                except Exception:
                    pass
        proc = getattr(self, "_audio_proc", None)
        if proc is not None:
            proc.terminate()
            self._audio_proc = None
        try:
            self._settings["geometry"] = self.root.geometry()
            self._settings["mode"] = self.zoom_var.get()
            _save_viewer_settings(self._given_url, self._settings)
        except Exception:
            pass
        try:
            os.unlink(self._tmp.name)
        except OSError:
            pass
        self.root.destroy()

    def run(self):
        self.canvas.focus_set()
        self.root.mainloop()


def read_password_file(path):
    """Read a password from a private file and remove it."""
    try:
        with open(path) as fh:
            value = fh.read().strip()
    except OSError:
        return None
    try:
        os.unlink(path)
    except OSError:
        pass
    return value or None


def probe(host_url, password=None):
    """Fetch one frame without opening a window (used by CI/validation)."""
    if not host_url:
        print("probe: host URL required", file=sys.stderr)
        return 2
    base = host_url.rstrip("/")
    if not base.startswith("http"):
        base = "http://" + base
    try:
        hostauth.install_pin(base, os.environ.get("RDPLINK_TLS_FINGERPRINT", ""))
        base = hostauth.secure_base(base)
    except Exception as exc:
        print(f"probe: {exc}", file=sys.stderr)
        return 1
    request = urllib.request.Request(
        base + "/frame.jpg", headers=hostauth.auth_for(base, password).headers())
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            data = response.read()
    except Exception as exc:
        print(f"probe: {exc}", file=sys.stderr)
        return 1
    size = ""
    try:
        from PIL import Image
        with Image.open(io.BytesIO(data)) as image:
            size = f"{image.width}x{image.height}"
    except Exception:
        pass
    print(f"probe: OK {len(data)} bytes {size}".rstrip())
    return 0


def main():
    import argparse

    parser = argparse.ArgumentParser()
    parser.add_argument("host_url", nargs="?")
    parser.add_argument("--password", default=None)
    parser.add_argument("--password-file", default=None,
                        help="read the access password from a private file")
    parser.add_argument("--probe", action="store_true",
                        help="fetch one frame, print its size, then exit")
    parser.add_argument("--tk-probe", action="store_true",
                        help="verify that Tk can initialise; print TK_OK/TK_FAIL and exit")
    parser.add_argument("--scale", default=None,
                        help="startup scale: Fit, Fill, 1:1, or 50, 75, 125, 150")
    args = parser.parse_args()
    password = args.password
    if not password and args.password_file:
        password = read_password_file(args.password_file)
    if getattr(args, "tk_probe", False):
        try:
            import tkinter as _tk
            _r = _tk.Tk()
            _r.withdraw()
            _r.destroy()
            print("TK_OK")
            sys.exit(0)
        except Exception as exc:
            print(f"TK_FAIL: {exc}", file=sys.stderr)
            sys.exit(1)
    if args.probe:
        sys.exit(probe(args.host_url, password=password))
    viewer = Viewer(args.host_url, password=password)
    if args.scale:
        viewer.zoom_var.set(args.scale)
        viewer._on_mode_change()
    viewer.run()


if __name__ == "__main__":
    main()
