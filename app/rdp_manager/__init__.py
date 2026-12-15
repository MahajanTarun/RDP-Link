"""Ubuntu RDP → Remote Setu — lightweight RDP launcher with device redirection.

Design principles:
- stdlib-only core (tkinter GUI, no third-party runtime deps)
- the connect path never blocks on probes; bridges launch in parallel
- FreeRDP is the engine; this app is a thin, fast launcher around it
"""

__version__ = "0.3.1"
APP_NAME = "Remote Setu"
BUNDLE_ID = "io.github.mahajantarun.rdplink"

# Keychain service name for saved passwords (macOS). Invisible to users;
# see docs/SECURITY.md.
SECRET_SERVICE = "io.github.mahajantarun.rdplink.passwords"
# Names used by earlier releases (0.2.1 and before). Passwords found there
# are moved to SECRET_SERVICE the first time they are read.
LEGACY_SECRET_SERVICES = ("com.eminentailabs.UbuntuRDPManager",)
