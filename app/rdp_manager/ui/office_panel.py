"""AnyDesk-style Remote Setu panel.

One card for this device (id, addresses, password, sharing controls) and one
for connecting to a remote device. Kept independent of the RDP profile list so
the two features can evolve separately.
"""

import json
import os
import shutil
import socket
import subprocess
import sys
import threading
import tkinter as tk
import urllib.parse
import urllib.request
from tkinter import messagebox, simpledialog, ttk

from .. import devices, hostauth, hostproc, secrets
from . import code_entry, run_async
from ..viewer_launch import open_viewer

CONFIG_DIR = os.path.join(os.path.expanduser("~"), ".config", "office-rdp")
GUI_CONFIG = os.path.join(CONFIG_DIR, "gui.json")
DEFAULT_PORT = 8088


def find_office_binary():
    # An installed app must use the agent it shipped with: another copy on
    # PATH may be older and not know the options used here.
    if getattr(sys, "frozen", False):
        for name in ("office-rdp", "office-rdp.exe"):
            path = os.path.join(os.path.dirname(sys.executable), name)
            if os.path.exists(path):
                return path
    for name in ("office-rdp", "office-rdp.exe"):
        path = shutil.which(name)
        if path:
            return path
    here = os.path.dirname(os.path.abspath(__file__))
    app_root = os.path.dirname(os.path.dirname(here))
    repo_root = os.path.dirname(app_root)
    # Only probe the build tree for the platform we are running on: the repo
    # may also hold Windows/ Linux artifacts that cannot execute here.
    candidates = []
    if sys.platform == "win32":
        candidates.append(os.path.join(repo_root, "dist", "windows", "office-rdp.exe"))
    elif sys.platform == "darwin":
        candidates.append(os.path.join(
            repo_root, "dist", "macos", "Remote Setu.app", "Contents", "MacOS", "office-rdp"))
    else:
        candidates.append(os.path.join(repo_root, "dist", "linux", "bin", "office-rdp-linux"))
    candidates += [
        os.path.join(repo_root, "office-rdp"),
    ]
    for candidate in candidates:
        if os.path.exists(candidate):
            return candidate
    return None


def _load_config():
    try:
        with open(GUI_CONFIG) as fh:
            return json.load(fh)
    except Exception:
        return {}


def write_password_file(password):
    """Store the access password in a 0600 file and return its path."""
    os.makedirs(CONFIG_DIR, mode=0o700, exist_ok=True)
    try:
        os.chmod(CONFIG_DIR, 0o700)
    except OSError:
        pass
    path = os.path.join(CONFIG_DIR, "host-password")
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as fh:
        fh.write(password + "\n")
    try:
        os.chmod(path, 0o600)
    except OSError:
        pass
    return path


def _save_config(data):
    os.makedirs(CONFIG_DIR, mode=0o700, exist_ok=True)
    try:
        # Passwords belong in the private password file, never in the general
        # launcher settings JSON. Migrate a legacy key out if one remains.
        safe_data = dict(data)
        safe_data.pop("password", None)
        temp = GUI_CONFIG + ".tmp"
        fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w") as fh:
            json.dump(safe_data, fh)
        os.replace(temp, GUI_CONFIG)
        try:
            os.chmod(GUI_CONFIG, 0o600)
        except OSError:
            pass
    except Exception:
        pass


class OfficePanel(ttk.Frame):
    def __init__(self, parent, status_callback=None):
        super().__init__(parent)
        self.status_callback = status_callback or (lambda *a, **k: None)
        self.config_data = _load_config()
        self.host_proc = None
        self._starting = False   # pre-flight checks for sharing are running
        legacy_password = self.config_data.pop("password", None)
        password_file = os.path.join(CONFIG_DIR, "host-password")
        try:
            with open(password_file) as fh:
                saved_password = fh.read().strip()
        except OSError:
            saved_password = ""
        if not saved_password and legacy_password:
            saved_password = str(legacy_password)
            write_password_file(saved_password)
        if legacy_password is not None:
            # Remove a password left in an older plaintext gui.json.
            _save_config(self.config_data)
        try:
            saved_port = int(self.config_data.get("port", DEFAULT_PORT))
        except (TypeError, ValueError):
            saved_port = DEFAULT_PORT
        if not 1 <= saved_port <= 65535:
            saved_port = DEFAULT_PORT
        self.port = tk.IntVar(value=saved_port)
        self.peer_id = tk.StringVar(value="—")
        self.lan_addr = tk.StringVar(value="Not sharing")
        self.wan_addr = tk.StringVar(value="—")
        self.password = tk.StringVar(value=saved_password or self._random_password())
        self.display = tk.StringVar(value="0")
        self.rendezvous = tk.StringVar(value=self.config_data.get("rendezvous", ""))
        self.target = tk.StringVar(value="")
        self.state_text = tk.StringVar(value="Not sharing")
        self.devices = devices.clean(self.config_data.get("devices"))
        if "devices" not in self.config_data:
            # Up to 0.2 only addresses were remembered, without a password.
            self.devices = [devices.new(str(a).split("://")[-1], str(a))
                            for a in self.config_data.pop("recent", []) if a]
        self.save_device = tk.BooleanVar(value=True)
        self.device_name = tk.StringVar(value="")
        self.allow_plain = tk.BooleanVar(value=bool(self.config_data.get("allowPlain")))
        self.two_factor_text = tk.StringVar(value="")
        self._finding = False
        self._style()
        self._build()
        self.refresh_identity()
        self.refresh_displays()
        self.after(800, self._offer_stop_leftovers)

    # -- styling -------------------------------------------------------------
    def _style(self):
        style = ttk.Style(self)
        style.configure("Card.TFrame", background="#ffffff")
        style.configure("Card.TLabel", background="#ffffff", foreground="#1f1f1f")
        style.configure("CardMuted.TLabel", background="#ffffff", foreground="#595959",
                        font=("TkDefaultFont", 11))
        style.configure("CardTitle.TLabel", background="#ffffff", foreground="#1f1f1f",
                        font=("TkDefaultFont", 13, "bold"))
        style.configure("Peer.TLabel", background="#ffffff", foreground="#1f1f1f",
                        font=("TkFixedFont", 26, "bold"))
        style.configure("Primary.TButton", padding=(15, 6),
                        background="#1677ff", foreground="#ffffff",
                        bordercolor="#1677ff", relief="solid", borderwidth=1)
        style.map("Primary.TButton",
                  background=[("disabled", "#f5f5f5"), ("pressed", "#0958d9"),
                              ("active", "#4096ff")],
                  foreground=[("disabled", "#bfbfbf")],
                  bordercolor=[("disabled", "#d9d9d9")])
        style.configure("Ghost.TButton", padding=(11, 4), relief="solid",
                        borderwidth=1, background="#ffffff", foreground="#1f1f1f",
                        bordercolor="#d9d9d9")
        style.map("Ghost.TButton",
                  foreground=[("active", "#1677ff")],
                  bordercolor=[("active", "#4096ff")],
                  background=[("pressed", "#f5f5f5"), ("active", "#ffffff")])

    def _card(self, parent, title):
        outer = tk.Frame(parent, bg="#ffffff", highlightbackground="#f0f0f0",
                         highlightthickness=1)
        inner = ttk.Frame(outer, style="Card.TFrame", padding=(20, 16))
        inner.pack(fill="both", expand=True)
        ttk.Label(inner, text=title, style="CardTitle.TLabel").pack(anchor="w")
        return outer, inner

    # -- layout --------------------------------------------------------------
    def _build(self):
        self.notebook = ttk.Notebook(self)
        self.notebook.pack(fill="both", expand=True)

        share_frame = ttk.Frame(self.notebook, padding=(4, 8))
        connect_frame = ttk.Frame(self.notebook, padding=(4, 8))
        settings_frame = ttk.Frame(self.notebook, padding=(4, 8))

        self.notebook.add(share_frame, text="Share")
        self.notebook.add(connect_frame, text="Connect")
        self.notebook.add(settings_frame, text="Settings")

        self._build_share(share_frame)
        self._build_connect(connect_frame)
        self._build_settings(settings_frame)

    def _build_share(self, parent):
        card, body = self._card(parent, "Share this screen")
        card.pack(fill="both", expand=True)

        ttk.Label(body, text="Remote Setu ID", style="CardMuted.TLabel").pack(anchor="w", pady=(8, 0))
        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x")
        ttk.Label(row, textvariable=self.peer_id, style="Peer.TLabel").pack(side="left")
        ttk.Button(row, text="Copy", style="Ghost.TButton",
                   command=lambda: self._copy(self.peer_id.get(), "Remote Setu ID")).pack(side="right")

        ttk.Label(body, text="Same network", style="CardMuted.TLabel").pack(anchor="w", pady=(8, 0))
        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x")
        ttk.Label(row, textvariable=self.lan_addr, style="Card.TLabel").pack(side="left")
        ttk.Button(row, text="Copy", style="Ghost.TButton",
                   command=lambda: self._copy(self.lan_addr.get(), "Address")).pack(side="right")

        ttk.Label(body, text="Internet", style="CardMuted.TLabel").pack(anchor="w", pady=(6, 0))
        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x")
        ttk.Label(row, textvariable=self.wan_addr, style="Card.TLabel").pack(side="left")
        ttk.Button(row, text="Copy", style="Ghost.TButton",
                   command=lambda: self._copy(self.wan_addr.get(), "Address")).pack(side="right")

        tk.Frame(body, bg="#f0f0f0", height=1).pack(fill="x", pady=12)

        ttk.Label(body, text="Access password", style="CardMuted.TLabel").pack(anchor="w")
        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x", pady=(2, 0))
        self.password_entry = ttk.Entry(row, textvariable=self.password, show="•")
        self.password_entry.pack(side="left", fill="x", expand=True)
        self.show_btn = ttk.Button(row, text="Show", style="Ghost.TButton",
                                   command=self._toggle_password)
        self.show_btn.pack(side="left", padx=(6, 0))
        ttk.Button(row, text="Copy", style="Ghost.TButton",
                   command=lambda: self._copy(self.password.get(), "Password")
                   ).pack(side="left", padx=(6, 0))
        self.new_btn = ttk.Button(row, text="New", style="Ghost.TButton",
                                  command=lambda: self.password.set(self._random_password()))
        self.new_btn.pack(side="left", padx=(6, 0))

        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x", pady=(10, 0))
        self.start_btn = ttk.Button(row, text="Start sharing", style="Primary.TButton",
                                    command=self.start_host)
        self.start_btn.pack(side="left")
        self.stop_btn = ttk.Button(row, text="Stop", style="Ghost.TButton", command=self.stop_host)
        self.allow_btn = ttk.Button(row, text="Allow screen recording",
                                    style="Primary.TButton", command=self._allow_screen)
        self.control_btn = ttk.Button(row, text="Allow control",
                                      style="Primary.TButton", command=self._allow_control)
        self._set_buttons("idle")

        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x", pady=(8, 0))
        self.dot = tk.Canvas(row, width=10, height=10, highlightthickness=0, bg="#ffffff")
        self.dot.pack(side="left")
        self.dot_id = self.dot.create_oval(1, 1, 9, 9, fill="#8c8c8c", outline="")
        ttk.Label(row, textvariable=self.state_text, style="CardMuted.TLabel",
                  wraplength=640, justify="left").pack(side="left", padx=(6, 0))

    def _build_connect(self, parent):
        card, body = self._card(parent, "Connect to a device")
        card.pack(fill="both", expand=True)

        ttk.Label(body, text="Address or Remote Setu ID", style="CardMuted.TLabel").pack(anchor="w", pady=(8, 0))
        ttk.Entry(body, textvariable=self.target).pack(fill="x", pady=(2, 0))
        ttk.Label(body, text="Access password", style="CardMuted.TLabel").pack(anchor="w", pady=(8, 0))
        self.connect_password = code_entry.CodeEntry(body, on_submit=self.connect)
        self.connect_password.pack(anchor="w", pady=(2, 0))
        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x", pady=(10, 0))
        ttk.Button(row, text="Connect", style="Primary.TButton",
                   command=self.connect).pack(side="left")
        tk.Checkbutton(row, text="Save as", variable=self.save_device,
                       bg="#ffffff", fg="#1f1f1f", activebackground="#ffffff",
                       selectcolor="#ffffff", highlightthickness=0
                       ).pack(side="left", padx=(12, 4))
        ttk.Entry(row, textvariable=self.device_name, width=22).pack(side="left")

        ttk.Label(body, text="Saved devices (double-click to connect)",
                  style="CardMuted.TLabel").pack(anchor="w", pady=(12, 0))
        self.device_box = tk.Listbox(body, height=5, activestyle="none",
                                     borderwidth=0, highlightthickness=1,
                                     highlightbackground="#d9d9d9",
                                     background="#ffffff", foreground="#1f1f1f",
                                     selectbackground="#e6f4ff",
                                     selectforeground="#1f1f1f",
                                     exportselection=False,
                                     font=("TkDefaultFont", 12))
        self.device_box.pack(fill="both", expand=True, pady=(2, 0))
        for event in ("<Double-1>", "<Return>"):
            self.device_box.bind(event, lambda _e: self.connect_saved())
        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x", pady=(6, 0))
        for text, command in (("Connect", self.connect_saved),
                              ("Rename", self.rename_saved),
                              ("Remove", self.remove_saved)):
            ttk.Button(row, text=text, style="Ghost.TButton",
                       command=command).pack(side="left", padx=(0, 6))
        self._refresh_devices()

        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x", pady=(8, 0))
        ttk.Button(row, text="Pairing code", style="Ghost.TButton",
                   command=self.show_pairing_code).pack(side="left")
        ttk.Button(row, text="Wake on LAN…", style="Ghost.TButton",
                   command=self.wake_on_lan).pack(side="left", padx=(6, 0))
        ttk.Button(row, text="Unattended…", style="Ghost.TButton",
                   command=self.unattended_access).pack(side="left", padx=(6, 0))

    def _build_settings(self, parent):
        card, body = self._card(parent, "Settings")
        card.pack(fill="both", expand=True)
        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x", pady=(8, 0))
        ttk.Label(row, text="Port", style="CardMuted.TLabel").pack(side="left")
        ttk.Entry(row, textvariable=self.port, width=7).pack(side="left", padx=(6, 12))
        ttk.Label(row, text="Display", style="CardMuted.TLabel").pack(side="left")
        self.display_box = ttk.Combobox(row, textvariable=self.display, width=3, state="readonly")
        self.display_box.pack(side="left", padx=(6, 0))
        ttk.Label(body, text="Relay address (for internet)",
                  style="CardMuted.TLabel").pack(anchor="w", pady=(8, 0))
        ttk.Entry(body, textvariable=self.rendezvous).pack(fill="x", pady=(2, 0))
        ttk.Label(body, text="Sign-in codes", style="CardMuted.TLabel"
                  ).pack(anchor="w", pady=(12, 0))
        row = ttk.Frame(body, style="Card.TFrame")
        row.pack(fill="x", pady=(2, 0))
        self.two_factor_btn = ttk.Button(row, text="…", style="Ghost.TButton",
                                         command=self.change_two_factor)
        self.two_factor_btn.pack(side="left")
        ttk.Label(row, textvariable=self.two_factor_text, style="CardMuted.TLabel",
                  wraplength=420, justify="left").pack(side="left", padx=(8, 0))
        self._show_two_factor()
        tk.Checkbutton(body, text="Also allow unencrypted connections "
                       "(only for networks you trust)", variable=self.allow_plain,
                       command=self._save_allow_plain, bg="#ffffff", fg="#1f1f1f",
                       activebackground="#ffffff", selectcolor="#ffffff",
                       highlightthickness=0).pack(anchor="w", pady=(10, 0))
        ttk.Button(body, text="Devices and files", style="Ghost.TButton",
                   command=lambda: __import__("webbrowser").open(
                       self._viewer_base() + "/ui")).pack(anchor="w", pady=(10, 0))
        ttk.Label(body, text="Start sharing first. Devices and files are also in the remote "
                  "screen under More.", style="CardMuted.TLabel",
                  wraplength=420).pack(anchor="w", pady=(4, 0))

    def _save_allow_plain(self):
        self.config_data["allowPlain"] = self.allow_plain.get()
        _save_config(self.config_data)
        if self.host_proc is not None:
            self.status_callback("Stop and start sharing to apply this.")

    def _show_two_factor(self):
        on = os.path.exists(hostauth.TWO_FACTOR_FILE)
        self.two_factor_btn.configure(text="Turn off" if on else "Set up…")
        self.two_factor_text.set(
            "On. Guests need the password and a code from your authenticator app."
            if on else "Off. Add a code from your phone to the password.")

    def change_two_factor(self):
        binp = find_office_binary()
        if not binp:
            messagebox.showerror("Remote Setu", "office-rdp binary not found. Build it first.")
            return
        try:
            if os.path.exists(hostauth.TWO_FACTOR_FILE):
                if messagebox.askyesno("Remote Setu", "Turn off sign-in codes? The "
                                       "password alone will then be enough."):
                    subprocess.run([binp, "--two-factor", "off"], check=True,
                                   capture_output=True, timeout=10)
            else:
                from . import two_factor
                two_factor.set_up(self.winfo_toplevel(), binp)
        except (OSError, ValueError, subprocess.SubprocessError) as exc:
            messagebox.showerror("Remote Setu", f"Could not change sign-in codes: {exc}")
        self._show_two_factor()

    def _viewer_base(self):
        return "http://127.0.0.1:" + str(self.port.get())

    # -- identity / displays --------------------------------------------------
    def refresh_identity(self):
        binp = find_office_binary()
        if not binp:
            self.peer_id.set("office-rdp not found")
            return

        def done(out, error):
            if error is not None:
                self.peer_id.set("unavailable")
            elif out:
                self.peer_id.set(out.splitlines()[-1])

        # The agent is a separate process: never wait for it on the Tk thread.
        run_async(self, lambda: subprocess.check_output(
            [binp, "--id"], text=True, timeout=5).strip(), done)

    def refresh_displays(self):
        binp = find_office_binary()
        if not binp:
            return

        def done(values, _error):
            values = values or ["0"]
            self.display_box.configure(values=values)
            if self.display.get() not in values:
                self.display.set(values[0])

        run_async(self, lambda: subprocess.check_output(
            [binp, "--displays"], text=True, timeout=5).split(), done)

    # -- host ----------------------------------------------------------------
    def start_host(self):
        binp = find_office_binary()
        if not binp:
            messagebox.showerror("Remote Setu", "office-rdp binary not found. Build it first.")
            return
        if self.host_proc is not None and self.host_proc.poll() is None:
            self._set_state("Already sharing", "#fAAD14")
            return
        password = self.password.get().strip()
        if not password:
            messagebox.showerror("Remote Setu", "Set an access password before sharing.")
            return
        try:
            port = int(self.port.get())
        except (ValueError, tk.TclError):
            messagebox.showerror("Remote Setu", "Port must be a number from 1 to 65535.")
            return
        if not 1 <= port <= 65535:
            messagebox.showerror("Remote Setu", "Port must be between 1 and 65535.")
            return
        self.config_data.update({
            "port": port,
            "rendezvous": self.rendezvous.get().strip(),
        })
        _save_config(self.config_data)
        if self._starting:
            return                       # a second click while checks run
        self._starting = True
        self._set_state("Checking…", "#fAAD14")
        own_pid = self._own_pid()

        # The process scan and the screen-permission check each start a
        # helper and can take seconds, so they run off the Tk thread. The
        # window stays responsive and the launch continues in the callbacks.
        def after_scan(leftovers, error):
            if error is None and leftovers and \
                    not self._offer_stop_leftovers(leftovers):
                self._starting = False
                self._set_state("Not sharing", "#8c8c8c")
                return
            run_async(self, lambda: self._screen_access(binp, "--check-screen"),
                      after_screen)

        def after_screen(access, error):
            self._starting = False
            if error is None and access == "missing":
                self._fail("Screen Recording is off, so others would see a blank screen.")
                self._set_buttons("blocked")
                return
            self._launch_host(binp, password, port)

        run_async(self, lambda: hostproc.find_leftovers(own_pid), after_scan)

    def _launch_host(self, binp, password, port):
        """Start the agent once the pre-flight checks have passed."""
        if self.host_proc is not None and self.host_proc.poll() is None:
            return
        # The password goes into a 0600 file instead of the command line, so
        # it does not show up in the process list.
        password_file = write_password_file(password)
        args = [binp, "--host", "--port", str(port),
                "--display", str(self.display.get() or "0"),
                "--parent-pid", str(os.getpid()),
                "--password-file", password_file]
        if self.allow_plain.get():
            args.append("--no-tls")
        if self.rendezvous.get().strip():
            args += ["--rendezvous", self.rendezvous.get().strip()]
        try:
            # Log to a private file instead of an undrained pipe; a pipe that
            # nobody reads would eventually block the host process.
            log_path = os.path.join(CONFIG_DIR, "host.log")
            log_start = os.path.getsize(log_path) if os.path.exists(log_path) else 0
            log_fd = os.open(log_path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
            try:
                self.host_proc = subprocess.Popen(
                    args, stdout=log_fd, stderr=subprocess.STDOUT)
            finally:
                os.close(log_fd)
        except Exception as exc:
            messagebox.showerror("Remote Setu", str(exc))
            return
        self._set_buttons("running")
        self._set_state("Starting…", "#fAAD14")
        threading.Thread(target=self._watch_host,
                         args=(self.host_proc, port, log_path, log_start),
                         daemon=True).start()
        threading.Thread(target=self._probe_host,
                         args=(port, password, self.host_proc),
                         daemon=True).start()

    def _probe_host(self, port, password, host_proc):
        import time

        for _ in range(20):
            time.sleep(0.4)
            if host_proc is None or host_proc.poll() is not None:
                return                   # _watch_host reports the reason
            try:
                base = f"http://127.0.0.1:{port}"
                request = urllib.request.Request(
                    base + "/info",
                    headers=hostauth.auth_for(base, password).headers())
                with urllib.request.urlopen(request, timeout=2) as response:
                    info = json.load(response)
                lan = f"{info.get('lanIp', '')}:{info.get('port', port)}"
                wan = f"{info.get('wanIp', '')}:{info.get('port', port)}"
                self.after(0, lambda: self._host_ready(
                    lan, wan, host_proc, info.get("input", True)))
                return
            except Exception:
                continue
        self.after(0, lambda: self.host_proc is host_proc and self._set_state(
            "Started, but not answering yet", "#fAAD14"))

    def _watch_host(self, proc, port, log_path, log_start):
        """Report why the host ended, at start-up or any time later."""
        proc.wait()
        try:
            with open(log_path, encoding="utf-8", errors="replace") as fh:
                fh.seek(log_start)
                text = fh.read()[-8000:]
        except OSError:
            text = ""
        reason = hostproc.failure_reason(text, port)
        self.after(0, lambda: self._host_ended(proc, reason))

    def _host_ended(self, proc, reason):
        if self.host_proc is not proc:
            return                           # stopped on purpose
        self.host_proc = None
        self.lan_addr.set("Not sharing")
        self.wan_addr.set("—")
        self._fail(reason)

    def _fail(self, reason):
        self._set_buttons("failed")
        self._set_state(reason, "#ff4d4f")
        self.status_callback(reason, error=True)

    def _set_buttons(self, state):
        """Show only the action that applies now."""
        for button in (self.start_btn, self.stop_btn, self.allow_btn,
                       self.control_btn):
            button.pack_forget()
        if state == "running":
            self.stop_btn.configure(text="Stop sharing")
            self.stop_btn.pack(side="left")
        else:
            if state == "blocked":
                self.allow_btn.pack(side="left", padx=(0, 6))
            self.start_btn.configure(
                text="Start sharing" if state == "idle" else "Try again")
            self.start_btn.pack(side="left")
        # The password is fixed while a host is using it.
        locked = state == "running"
        self.password_entry.state(["readonly" if locked else "!readonly"])
        self.new_btn.state(["disabled" if locked else "!disabled"])

    def _toggle_password(self):
        hidden = bool(str(self.password_entry.cget("show")))
        self.password_entry.configure(show="" if hidden else "•")
        self.show_btn.configure(text="Hide" if hidden else "Show")

    def _own_pid(self):
        if self.host_proc is not None and self.host_proc.poll() is None:
            return self.host_proc.pid
        return None

    def _offer_stop_leftovers(self, leftovers=None):
        """Ask to stop hosts an earlier window left running."""
        if leftovers is None:
            leftovers = hostproc.find_leftovers(self._own_pid())
        if not leftovers:
            return True
        if not messagebox.askyesno(
                "Remote Setu",
                "Your screen is still being shared by an earlier Remote Setu "
                "window.\n\nStop that sharing now?", icon="warning"):
            return False
        if hostproc.stop(leftovers):
            self.status_callback("Stopped the earlier sharing")
            return True
        self._fail("The earlier sharing could not be stopped.")
        return False

    def _screen_access(self, binp, flag):
        if sys.platform != "darwin":
            return "granted"
        try:
            return subprocess.run([binp, flag], capture_output=True, text=True,
                                  timeout=10).stdout.strip()
        except (OSError, subprocess.SubprocessError):
            return "unknown"

    def _allow_screen(self):
        binp = find_office_binary()
        if not binp:
            return
        if self._screen_access(binp, "--request-screen") == "granted":
            self.start_host()
            return
        subprocess.Popen(["open", "x-apple.systempreferences:com.apple."
                          "preference.security?Privacy_ScreenCapture"])
        self._set_state("Turn on Remote Setu in System Settings, then Try again. "
                        "Reopen Remote Setu if macOS asks.", "#fAAD14")

    def _allow_control(self):
        from .. import setupcheck
        setupcheck._tcc("request-accessibility")
        setupcheck._tcc("open-accessibility")
        self._set_state("Turn on Remote Setu under Accessibility, then stop and "
                        "start sharing again.", "#fAAD14")

    def _host_ready(self, lan, wan, proc, can_control=True):
        if self.host_proc is not proc:
            return
        self.lan_addr.set(lan)
        self.wan_addr.set(wan)
        if can_control:
            self._set_state("Sharing this screen", "#52c41a")
        else:
            self._set_state("Sharing, view only",
                            "#fAAD14")
            if sys.platform == "darwin":
                self.control_btn.pack(side="left", padx=(6, 0))
        self.status_callback(f"Remote Setu sharing on {lan}")

    def stop_host(self):
        proc, self.host_proc = self.host_proc, None
        if proc is not None and proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except Exception:
                proc.kill()
        self.lan_addr.set("Not sharing")
        self.wan_addr.set("—")
        self._set_buttons("idle")
        self._set_state("Not sharing", "#8c8c8c")
        self.status_callback("Remote Setu sharing stopped")

    def _set_state(self, text, color):
        self.state_text.set(text)
        self.dot.itemconfigure(self.dot_id, fill=color)

    # -- guest ---------------------------------------------------------------
    def connect(self):
        target = self.target.get().strip()
        if not target:
            if self.device_box.curselection():
                self.connect_saved()
                return
            messagebox.showerror("Remote Setu", "Enter an address or Remote Setu ID.")
            return
        # Never fall back to this device's own sharing password: the remote
        # host has a different credential, and sending the wrong one only
        # produces a confusing 401.
        password = self.connect_password.get()
        if self.connect_password.incomplete():
            messagebox.showerror("Remote Setu", "Fill in the whole password.")
            return
        if not password:
            password = code_entry.ask(self.winfo_toplevel()) or ""
            if not password:
                return
        peer_id = target.replace(" ", "")
        is_id = peer_id.isdigit() and len(peer_id) == 9
        if not self.save_device.get():
            if is_id:
                self._resolve_peer(target, lambda found: self._connect_to(found, password))
            else:
                self._connect_to(target, password)
            return
        if is_id and not self.rendezvous.get().strip():
            # On the local network the ID is enough; a relay is only needed
            # for other places.
            self.status_callback("Looking for the device on this network…")
        device = devices.new(self.device_name.get() or target,
                             "" if is_id else target, peer_id if is_id else "",
                             self.rendezvous.get())
        self._find_and_open(device, password, first_time=True)

    def _connect_to(self, target, password):
        if not target.startswith("http"):
            target = "http://" + target
        self._open_viewer(target, password)

    # -- saved devices -------------------------------------------------------
    def _selected_device(self):
        selection = self.device_box.curselection()
        return self.devices[selection[0]] if selection else None

    def connect_saved(self):
        device = self._selected_device()
        if device is None:
            messagebox.showinfo("Remote Setu", "Choose a saved device first.")
            return
        password = devices.load_password(device)
        if not password:
            password = code_entry.ask(self.winfo_toplevel()) or ""
            if not password:
                return
        self._find_and_open(device, password)

    def _find_and_open(self, device, password, first_time=False):
        """Find the device wherever it is now, then open the viewer."""
        if self._finding:
            return
        self._finding = True
        found = dict(device, addresses=list(device["addresses"]))

        def done(base, error):
            self._finding = False
            if error is not None:
                self._not_found(device, password, error, first_time)
                return
            device.update(found)
            self._store_device(device, password)
            self._open_viewer(base, password)

        self.status_callback(f"Connecting to {device['name']}…")
        run_async(self, lambda: devices.find(found, password, find_office_binary()), done)

    def _not_found(self, device, password, error, first_time):
        self.status_callback(f"Could not connect to {device['name']}")
        if not isinstance(error, devices.NotFound):
            messagebox.showerror("Remote Setu", str(error))
            return
        where = ("Check the address and the password, and that it is sharing."
                 if first_time else
                 "Check that it is on and sharing. If its password was changed, "
                 "enter the new one.")
        if first_time:
            messagebox.showerror("Remote Setu", f"Could not connect to {device['name']}. {where}")
        elif messagebox.askyesno("Remote Setu", f"Could not connect to {device['name']}. "
                                 f"{where}\n\nEnter a new password?"):
            fresh = code_entry.ask(self.winfo_toplevel()) or ""
            if fresh:
                self._find_and_open(device, fresh)

    def _store_device(self, device, password):
        known = next((d for d in self.devices if d["id"] == device["id"]
                      or (d["peerId"] and d["peerId"] == device["peerId"])), None)
        if known is None:
            self.devices.append(device)
        elif known is not device:        # the same device was entered again
            for address in reversed(device["addresses"]):
                devices.remember_address(known, address)
            if self.device_name.get().strip():
                known["name"] = self.device_name.get().strip()
            known["relay"] = device["relay"] or known["relay"]
            device = known
        if devices.load_password(device) != password:
            if devices.save_password(device, password) == secrets.STORED_FILE:
                self.status_callback(
                    "No system keyring: the password is in a private, "
                    "unencrypted file (" + secrets.secrets_file() + ")")
        self._save_devices()
        self.device_name.set("")
        self.target.set("")

    def _save_devices(self):
        self.config_data["devices"] = self.devices
        _save_config(self.config_data)
        self._refresh_devices()

    def rename_saved(self):
        device = self._selected_device()
        if device is None:
            return
        name = simpledialog.askstring("Remote Setu", "Name for this device:",
                                      initialvalue=device["name"], parent=self)
        if name and name.strip():
            device["name"] = name.strip()
            self._save_devices()

    def remove_saved(self):
        device = self._selected_device()
        if device is None or not messagebox.askyesno(
                "Remote Setu", f"Remove {device['name']} and its saved password?"):
            return
        self.devices.remove(device)
        devices.forget(device)
        self._save_devices()

    def _refresh_devices(self):
        self.device_box.delete(0, tk.END)
        for device in self.devices:
            where = device["addresses"][0] if device["addresses"] else "via relay"
            self.device_box.insert(tk.END, f"  {device['name']}  —  {where}")

    def _resolve_peer(self, peer_id, on_found):
        """Find a peer's address through the relay, off the Tk thread."""
        rendezvous = self.rendezvous.get().strip()
        if not rendezvous:
            rendezvous = simpledialog.askstring(
                "Remote Setu", "Relay address to find this Remote Setu ID:", parent=self
            )
            if not rendezvous:
                return
            self.rendezvous.set(rendezvous)

        def done(found, error):
            if error is not None:
                messagebox.showerror("Remote Setu", f"Could not resolve peer: {error}")
            elif not found:
                messagebox.showerror("Remote Setu", "The relay could not find this device.")
            else:
                on_found(found)

        self.status_callback("Looking up the Remote Setu ID…")
        run_async(self, lambda: self._lookup_peer(rendezvous, peer_id), done)

    @staticmethod
    def _lookup_peer(rendezvous, peer_id):
        """Blocking part of _resolve_peer; returns an address or None."""
        url = rendezvous.rstrip("/") + "/resolve?peerId=" + urllib.parse.quote(peer_id.replace(" ", ""))
        with urllib.request.urlopen(url, timeout=5) as response:
            info = json.load(response)
        addr = info.get("addr") or info.get("lanIp") or ""
        relay = info.get("url") or ""

        def reachable(value):
            if not value:
                return False
            host, _, port = value.partition(":")
            try:
                port = int(port or 80)
            except ValueError:
                return False
            if host in ("", "0.0.0.0"):
                return False
            try:
                with socket.create_connection((host, port), timeout=0.6):
                    return True
            except OSError:
                return False

        # Same LAN is always faster; fall back to the relay for WAN and
        # changing public IPs.
        if reachable(addr):
            return addr
        if relay:
            return relay
        return addr or None

    def _open_viewer(self, address, password):
        def done(result, error):
            used_browser, argv = result if error is None else (False, None)
            if argv is None and not used_browser:
                messagebox.showerror("Remote Setu", "Could not open viewer")
            elif used_browser:
                # The password is not handed to a browser in a URL.
                self.status_callback(f"Opened {address} in the browser — "
                                     "enter the access password there")

        self.status_callback(f"Opening viewer for {address}")
        # The Tk preflight starts a process; keep it off the Tk thread.
        run_async(self, lambda: open_viewer(address, password), done)

    # -- extra actions -------------------------------------------------------
    def show_pairing_code(self):
        binp = find_office_binary()
        if not binp:
            return
        def done(out, error):
            if error is not None:
                messagebox.showerror("Remote Setu", str(error))
            else:
                messagebox.showinfo("Remote Setu pairing code", out or "No code returned")
        run_async(self, lambda: subprocess.check_output(
            [binp, "--pair-code"], text=True, timeout=5).strip(), done)

    def wake_on_lan(self):
        mac = simpledialog.askstring("Remote Setu", "MAC address (aa:bb:cc:dd:ee:ff):", parent=self)
        if not mac:
            return
        binp = find_office_binary()
        if not binp:
            return
        try:
            proc = subprocess.Popen([binp, "--wake", mac])
            run_async(self, proc.wait)               # reap it
            self.status_callback(f"Wake packet sent to {mac}")
        except Exception as exc:
            messagebox.showerror("Remote Setu", str(exc))

    def unattended_access(self):
        binp = find_office_binary()
        if not binp:
            return
        if not messagebox.askyesno(
            "Remote Setu",
            "Install the host agent as a background service so this device can be "
            "reached without the app open?",
        ):
            return
        def done(out, error):
            if error is not None:
                messagebox.showerror("Remote Setu", str(error))
            else:
                messagebox.showinfo("Remote Setu", out or "Service installed.")
        self.status_callback("Installing the background service…")
        run_async(self, lambda: subprocess.check_output(
            [binp, "--install-service"], text=True,
            stderr=subprocess.STDOUT, timeout=30), done)

    # -- helpers -------------------------------------------------------------
    def _copy(self, value, label):
        if not value or value in ("—", "Not sharing"):
            return
        self.clipboard_clear()
        self.clipboard_append(value)
        self.status_callback(f"Copied {label}")

    def _random_password(self):
        return hostproc.random_password()
