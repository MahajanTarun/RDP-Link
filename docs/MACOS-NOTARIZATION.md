# macOS code signing & Apple notarization

## Ad-hoc (default)

- `packaging/build-macos.sh` signs ad-hoc (`codesign -`) when no identity is set.
- The app runs locally, but Gatekeeper warns on other Macs and privacy grants
  (Screen Recording, Accessibility) reset on every update.
- `codesign --verify --deep "dist/macos/Remote Setu.app"` validates the signature.

## Developer ID signing + notarization

Set these before building (CI reads the same names from repository secrets):

```sh
export CODESIGN_IDENTITY="Developer ID Application: Your Name (TEAMID)"
export APPLE_ID="you@example.com"
export APPLE_APP_SPECIFIC_PASSWORD="xxxx-xxxx-xxxx-xxxx"
export APPLE_TEAM_ID="TEAMID"
```

Then build, package and notarize:

```sh
packaging/build-macos.sh                                  # builds and signs the app + DMG
packaging/mac-notarize.sh dist/macos/RDPLink-macos.dmg    # submits to Apple and staples
packaging/build-macos-pkg.sh                              # optional .pkg installer
```

`packaging/mac-sign.sh` re-signs and submits an already built `Remote Setu.app`.

## Notes

- Notarization uploads the DMG to Apple. Without the variables above the build
  skips it.
- The `.pkg` must be signed with a **Developer ID Installer** identity, which is
  a different certificate from the Application identity used for the app.
