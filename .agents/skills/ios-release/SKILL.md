---
name: ios-release
description: >-
  Release the tunn.sh iOS client: archive it, upload it to App Store Connect
  with `make release-ios`, and drive TestFlight (internal, then external). Use
  when asked to build, upload or ship the iOS app, when setting up or fixing its
  App Store Connect path, or when an iOS archive/upload/review step fails.
---

# Releasing the tunn.sh iOS client

`make release-ios` is the release entry point — runnable locally on macOS or
through the manual GitHub Actions workflow `.github/workflows/ios.yml`
(`ios-testflight`, `workflow_dispatch`). The command line's source of truth is
`scripts/release-ios.sh` and the `release-ios` target in the `Makefile`. Run
`scripts/release-ios.sh --help` before trusting any paraphrase, including this
one.

**No operator values belong in this tree** — see "Nothing unpublished" in the
`dev` skill. The team id, app record id, API key id and issuer, and
key/certificate/profile names stay in the operator's own environment, never in
a commit.

## Module Router

Read only the reference file needed beyond a routine release:

| Task | Read |
| :--- | :--- |
| First-time App Store Connect setup, API key & manual signing env vars (`TUNN_IOS_*PROFILE*`), or macOS Keychain non-interactive codesign setup | [references/signing-setup.md](references/signing-setup.md) |
| Build, archive, export, symbol-strip (`STRIP_STYLE`), profile, `altool`, or homebrew `rsync` failures | [references/troubleshooting.md](references/troubleshooting.md) |

## 1. Where the gate runs vs. the Mac's artifact checks

The PR/merge gate does not depend on the operator release Mac. In
`.github/workflows/build.yml`, PRs run `lint` on `ubuntu-latest`, and master
pushes run path-filtered jobs across `ubuntu-latest` (Go, Flutter analyze/test,
Android Kotlin, script, web), `macos-latest` (Go, `project.pbxproj` lint, iOS
Swift Simulator tests), and `windows-latest`. Locally on Linux, run
`flutter analyze` (0 errors, 0 warnings), `flutter test`, and (when touching
Go) `go test ./... -count=1`.

The Mac is for artifacts, not for the merge gate — `make dial-lib-ios`,
`flutter build ipa`, export, and upload.

- **The transport is not a verdict.** `ssh <mac-node>.tunn` can fail briefly while
  re-registering (`no path to <mac-node>.tunn`); retry the transport instead of
  reporting a failed gate.
- **What the Linux gate cannot see, so the release run checks:** the
  archive-time strip emptying the export trie (`xcrun dyld_info -exports` on
  the archived binary) and `flutter build ipa`'s `App Icon and Launch Image
  Assets Validation`.

## 2. Releasing

### Option A: GitHub Actions (`ios-testflight`)

Trigger `.github/workflows/ios.yml` manually (`workflow_dispatch`, optional
`build_number` input; serialized via the `ios-testflight` concurrency group):

```sh
gh workflow run ios.yml --ref master
# optional build number override:
gh workflow run ios.yml --ref master -f build_number=<n>
```

The `ios-testflight` job runs on `xcode-27` and:
1. checks `scripts/require-proven-commit.sh` (requiring a green `release.yml`
   run on `master`, or a green `build.yml`/`release.yml` run on other refs);
2. asserts the iOS SDK is 27+, runs `make dial-lib-ios`, imports the Apple
   Distribution certificate into a temporary keychain, and writes
   `flutter/ios/Flutter/Signing.xcconfig` from the certificate's team ID;
3. runs `make release-ios` with manual signing (`TUNN_IOS_*PROFILE_NAME`),
   `TUNN_IOS_SKIP_DIAL=1` (since `make dial-lib-ios` already ran), and
   `/usr/bin` first on `PATH`, then asserts the upload-confirmation line in the
   log;
4. uploads `ios-dsym-<build_number>` artifacts (`Runner.xcarchive/dSYMs/`,
   90-day retention) for crash symbolication and deletes the temporary keychain
   and staged secret files.

### Option B: Local macOS (`make release-ios`)

Run on macOS with Xcode (after sourcing your operator-local env file; see
[references/signing-setup.md](references/signing-setup.md)):

```sh
make dial-lib-ios             # macOS only: builds flutter/ios/Frameworks/TunnDial.xcframework
DRY_RUN=1 make release-ios    # print every command, run nothing
make release-ios              # build, export the .ipa, upload to TestFlight
```

`scripts/release-ios.sh`:
1. builds the embedded dial engine (`make dial-lib-ios`) unless
   `TUNN_IOS_SKIP_DIAL=1`;
2. runs `flutter build ipa --release` with `--build-name` / `--build-number`
   (archiving and exporting without uploading);
3. uploads the exported `.ipa` with the App Store Connect API key.

- **Version policy:** build **name** comes from `flutter/pubspec.yaml` before
  `+`; build **number** is `git rev-list --count HEAD` (monotonic and unique
  per TestFlight upload). `TUNN_IOS_BUILD_NAME` / `TUNN_IOS_BUILD_NUMBER`
  override both (numeric).
- **Artifacts:** `flutter/build/ios/archive/Runner.xcarchive` and
  `flutter/build/ios/ipa/*.ipa` (plus `ios-dsym-<build_number>` in CI).
- **Signing split:** with `TUNN_IOS_PROFILE_NAME` unset, signing uses Xcode's
  signed-in team account and the API key only authenticates upload. With
  `TUNN_IOS_PROFILE_NAME` (and optional extension `*_PROFILE_NAME` vars) set,
  both archive and export use manual signing with zero Xcode login needed.

## 3. TestFlight & App Review Notes

- Builds show as **Processing** before becoming testable and expire after
  **90 days**.
- **Internal group first** (up to 100 App Store Connect users, no review) to
  confirm the upload and app on device.
- **External group** requires a beta app description and feedback email; the
  **first build of a version goes through Beta App Review** (later builds of
  that version normally do not).
- **Export compliance:** `ITSAppUsesNonExemptEncryption=false` in
  `flutter/ios/Runner/Info.plist` prevents builds landing in *Missing
  Compliance*.
- **Reviewer notes:** keep `docs/dev/app-review-notes.md` (in-app demo path and
  optional System VPN explanation) in sync whenever the review path changes.
