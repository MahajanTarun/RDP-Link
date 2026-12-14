# Contributing

Issues and pull requests are welcome.

## Repository map

| Path | What lives there | Language |
| --- | --- | --- |
| `cmd/` | Binaries: `office-rdp` (host agent + CLI), `rendezvous` (relay server) | Go |
| `core/` | Host HTTP API, capture, input, clipboard, identity, relay client | Go |
| `rendezvous/` | Registry, signed auth and reverse-tunnel proxy | Go |
| `mobile/` | gomobile bindings used by the Android app | Go |
| `app/` | Desktop launcher, viewer and headless CLI | Python (stdlib + Tk) |
| `android/` | Android host service and viewer | Kotlin |
| `macos/` | TCC permission helper | Swift |
| `packaging/` | Per-platform build and installer scripts | shell / PowerShell / NSIS |
| `scripts/` | Test, security-scan and maintenance scripts | shell |
| `tools/` | Operational tools (relay monitor) | Python |
| `docs/` | Architecture, security, setup and release docs | Markdown |
| `releases/` | Published installers and `SHA256SUMS` | binaries |

## Before you open a pull request

```sh
bash scripts/test-all.sh        # go vet/test/build, asset sync, pyflakes, pytest
bash scripts/security-scan.sh   # gosec, govulncheck, shellcheck, license audit
```

CI runs the same checks on Linux and macOS.

1. Fork the repository and create a topic branch from `main`.
2. Keep Go code formatted (`gofmt`) and platform-specific code behind build tags.
3. Add a test for every behaviour change.
4. After editing `core/host/viewer.html`, run `scripts/sync-android-assets.sh`
   so the Android app ships the same viewer.
5. Update the relevant file in `docs/` when a flow, port or flag changes.
6. Say which platforms you tested on in the pull request.

## Ground rules

- **Go core:** no new dependency without a clear reason; every handler that
  changes host state must be covered by the read-only gate in `core/host`.
- **Python app (`app/`):** standard library only at runtime. External tools
  (`ffmpeg`, FreeRDP, `ssh`) are invoked, never bundled, and always with an
  argument list, never through a shell string built from user input.
- **Nothing blocking on the connect path**, and new failure modes must surface
  in the status line and session log, never silently.
- **Protocol stability:** the receiver handshake (`RDPCTL1`) and its port map
  (7272-7275) are a contract between the desktop app and `app/receiver/*.sh`.
  Change both sides and `app/tests/test_bridges.py` together.

## Releasing

Version numbers are declared in several files; bump them together (see
[`docs/RELEASING.md`](docs/RELEASING.md)).

Never include real passwords, private keys or screen captures in issues.
