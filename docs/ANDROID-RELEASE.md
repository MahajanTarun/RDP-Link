# Android release artifacts

## Current outputs
Published in [`../releases/`](../releases/) and listed in its `SHA256SUMS`:
- `RDPLink-android-release.apk`: signed with the release key, for direct install.
- `RDPLink-android-release.aab`: bundle for Google Play.

Build both with `bash packaging/build-android-release.sh`.

## Real store readiness
For a real Play/F-Droid release set:
```sh
OFFICERDP_KEYSTORE_FILE=path/to/officerdp.keystore
OFFICERDP_KEYSTORE_PASSWORD=...
OFFICERDP_KEY_ALIAS=...
OFFICERDP_KEY_PASSWORD=...
```
Then `gradle bundleRelease` (`gradle` locally) or `./gradlew bundleRelease`.

Without these variables the build falls back to the debug key. Do not publish
that APK: Android refuses to update it with a release-signed one.
