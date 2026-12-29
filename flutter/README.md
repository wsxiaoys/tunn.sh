# tunn.sh native client

A native client for [tunn.sh](https://tunn.sh): reach the machines in your room
from a native SSH terminal, SFTP browser, and loopback web browser, with no
account and no cloud sync. It runs on **iOS**, **macOS**, and **Android**, and
lives in the tunn.sh monorepo under `./flutter` so its protocol changes
(`info --json`, `tunn dial`) stay in lockstep with the Go server.

## What's here

- Room-backed **3-tab shell**: **Inbox** (live agent stream across nodes),
  **Room** (node → agent hierarchy with pinned nodes and room management), and
  **Web** (in-app loopback browser for `<node>.tunn:<port>` with Bookmarks).
- Direct QUIC + resumable SSH terminal sessions via the embedded `tunn dial`
  engine (with automatic relay fallback), multiplexer tab/pane switching, and
  OSC 7501 agent status for `herdr`, `zellij`, `tuios`, `hc`, and `rex`.
- SFTP browser for navigating, downloading, uploading, renaming, and deleting
  files, plus **Git Changes** diffs (with inline comments) and **Docs** views.
- Optional **Exit Node / System VPN** (`NEPacketTunnelProvider` on iOS,
  `VpnService` on Android).
- End-to-end encrypted **Push notifications** and opt-in **Live Activities /
  Live Status** for coding-agent alerts.
- Hardware-backed on-device NIST P-256 key identity (Apple Secure Enclave on
  iOS/macOS, Android StrongBox/TEE on Android 12+ / API 31+) with automatic
  software Ed25519 fallback in the platform Keychain/Keystore (create a room
  directly or pair with an existing room via QR code / link).
- Trusted host-key management with explicit fingerprint review.
- Built-in terminal themes, font sizing, palette choices, and on-screen key row.

## Build & run

Prerequisites: Flutter (stable), a Go toolchain — the `tunn dial` engine is
embedded from the Go tree in this repo — plus Xcode (for macOS/iOS) or the
Android SDK & NDK (for Android).

The app links an embedded Go `tunn dial` engine that differs per platform:

| Platform | Engine | Make target | Where it lands |
| --- | --- | --- | --- |
| macOS | `libtunn.dylib` (dynamic, `c-shared`) | `make dial-lib` | `flutter/macos/Frameworks/libtunn.dylib` |
| iOS | `TunnDial.xcframework` (static, `c-archive`) | `make dial-lib-ios` | `flutter/ios/Frameworks/TunnDial.xcframework` |
| Android | `libtunn.so` (dynamic, `c-shared`, `arm64-v8a` + `x86_64`) | `make dial-lib-android` | `flutter/android/app/src/main/jniLibs/<abi>/libtunn.so` |

All build outputs are generated and gitignored — build the matching one before
compiling the app. `make dial-lib` and `make dial-lib-ios` must run on macOS.

### macOS

```sh
make dial-lib        # build the embedded dial engine
cd flutter
flutter pub get
flutter analyze
flutter test
flutter run -d macos
```

### Physical iPhone

The user-facing target is a real device, not the iOS Simulator. A signed device
build needs your own Apple Developer team.

```sh
# 1. Build the embedded dial engine (device + simulator slices).
make dial-lib-ios

# 2. Configure signing — once, per machine (see "Signing" below).
cd flutter
cp ios/Flutter/Signing.xcconfig.example ios/Flutter/Signing.xcconfig
$EDITOR ios/Flutter/Signing.xcconfig   # set DEVELOPMENT_TEAM

# 3. Confirm the phone is visible, then run on it.
flutter devices                        # or: xcrun devicectl list devices
flutter run -d <device-id>
```

To install without `flutter run`'s debug attach:

```sh
flutter build ios --release            # prints the Runner.app path
```

To build an installable App Store archive and upload it to TestFlight, run
`make release-ios` (backed by `scripts/release-ios.sh`, which is a no-op that
exits 0 when `TUNN_ASC_*` is unset). See `.agents/skills/ios-release/SKILL.md`
and `scripts/release-ios.sh --help` for the release procedure and signing modes
(automatic via Xcode or manual via `TUNN_IOS_PROFILE_NAME`).

A build with no signing set up at all still compiles the binary and is useful for
CI — `flutter build ios --no-codesign` — but it cannot be installed on a device.

### Android

Requires the Android SDK and NDK (`ANDROID_HOME` / `ANDROID_NDK_HOME`).

```sh
make dial-lib-android   # cross-compile libtunn.so (arm64-v8a + x86_64)
cd flutter
flutter pub get
flutter test
flutter build apk --debug
# or run directly on a connected device / emulator:
flutter run -d <device-id>
```

For signed release APKs and Firebase/FCM push notifications, configure
`flutter/android/key.properties` and `flutter/android/app/google-services.json`
(see "Signing" below) before running `flutter build apk --release`.

## Signing

### iOS / macOS

No team id or bundle id override is committed. `ios/Flutter/Signing.xcconfig` is untracked
(gitignored) and included by the checked-in `Debug.xcconfig` / `Release.xcconfig`
*after* the defaults, so whatever it sets wins:

```
flutter/ios/Flutter/SigningDefaults.xcconfig     # committed: default bundle id
flutter/ios/Flutter/Signing.xcconfig.example     # committed: template to copy
flutter/ios/Flutter/Signing.xcconfig             # yours, gitignored
```

Set these in `Signing.xcconfig`:

- `DEVELOPMENT_TEAM` — your 10-character Apple Developer Team ID (required to run
  on a device). Find it with `security find-identity -v -p codesigning`; an
  `Apple Development: … (XXXXXXXXXX)` line carries it in parentheses, or read it
  from Xcode → Settings → Accounts → Team ID.
- `TUNN_BUNDLE_ID` — optional. Overrides the default `sh.tunn.ios-app` when
  that identifier is not available in your team (`Runner.xcodeproj` feeds
  `PRODUCT_BUNDLE_IDENTIFIER` from this variable). Use a reverse-DNS id you
  control. Automatic signing registers it under your team on first build.

Signing defaults to Xcode's automatic signing (`CODE_SIGN_STYLE = "$(TUNN_CODE_SIGN_STYLE)"`,
set to `Automatic` in `SigningDefaults.xcconfig` and overridden to `Manual` by
`scripts/release-ios.sh` when `TUNN_IOS_PROFILE_NAME` is set).
`ios/Runner/Runner.entitlements` (referenced by `CODE_SIGN_ENTITLEMENTS`)
declares `aps-environment` (`$(APS_ENVIRONMENT)`),
`com.apple.developer.associated-domains`,
`com.apple.developer.networking.networkextension`,
`com.apple.security.application-groups`, and `keychain-access-groups`
(`$(AppIdentifierPrefix)$(TUNN_BUNDLE_ID)` and
`$(AppIdentifierPrefix)$(TUNN_BUNDLE_ID).shared`).

If you prefer the Xcode UI instead of an xcconfig, open
`ios/Runner.xcworkspace`, select the **Runner** target → **Signing &
Capabilities**, pick your team, and change the bundle identifier there (note that
this writes the team into the tracked `project.pbxproj`, which is why the
xcconfig route is preferred).

### Android

No keystore or Firebase config is committed. Both files are gitignored and
picked up automatically by `flutter/android/app/build.gradle.kts` when present:

```
flutter/android/key.properties.example           # committed: signing template
flutter/android/key.properties                   # yours, gitignored (beside build.gradle.kts)
flutter/android/app/google-services.json.example # committed: Firebase template
flutter/android/app/google-services.json         # yours, gitignored
```

- **Release signing** — copy `flutter/android/key.properties.example` to
  `flutter/android/key.properties` and place your release `.jks` keystore
  beside `flutter/android/build.gradle.kts` (or at any operator-local path).
  Set `storeFile` to an **absolute** path (Gradle resolves relative paths
  against `flutter/android/app/`), along with `storePassword`, `keyAlias`, and
  `keyPassword`. Without `key.properties`, `flutter build apk --release` falls
  back to the debug key.
- **Firebase / FCM** — copy your Firebase Console `google-services.json` to
  `flutter/android/app/google-services.json`. The `com.google.gms.google-services`
  plugin is applied only when that file exists.

## Verify on a physical iPhone

Tick these on the device after `flutter run -d <device-id>`:

- [ ] **Enrollment** — first launch generates the room identity key in the device
      Keychain (or, for tunn.sh, imports your existing one) and the key is usable.
- [ ] **Room list** — `info --json` returns your machines; the room list renders
      in the app and refreshes.
- [ ] **Wi-Fi direct** — on the same LAN as a node, a session connects over the
      direct (`tunn dial`) path.
- [ ] **Cellular relay fallback** — with Wi-Fi off (carrier CGNAT), the same
      session still connects via the relay.
- [ ] **SFTP browse** — open the SFTP browser on a machine and list a directory.
- [ ] **Background/foreground** — lock the phone, unlock, and confirm an open
      session reattaches (background reconnect) with scrollback intact.

## Testing

- Reuse or extend shared doubles and helpers from `test/support/` (`core_doubles.dart`, `feedback_doubles.dart`, `push_doubles.dart`, `room_doubles.dart`, `sftp_doubles.dart`, `terminal_doubles.dart`, `vpn_doubles.dart`, `mock_room_management_service.dart`, `pump_helpers.dart`, `terminal_test_harness.dart`, `native_test_helpers.dart`, `golden_vectors.dart`, `test_ssh_key.dart`) instead of writing a private `_Fake…` or bespoke harness in the test file.
- Do not sleep on wall time in a widget test — use `package:fake_async`, a completion seam, or an injected clock.
- Keep one `pump…`/`settle` helper per test file and call it from every `testWidgets` in that file.

## License

Apache-2.0 — see [LICENSE](LICENSE).

The `./flutter` directory originated as a stripped Apache-2.0 fork of
[`gwitko/Conduit`](https://github.com/gwitko/Conduit). Third-party packages and
bundled assets (including `dartssh2_conduit`) are listed in
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
