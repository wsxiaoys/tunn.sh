# tunn.sh client (Conduit fork)

A native client for [tunn.sh](https://tunn.sh): reach the machines in your room
from a desktop SSH terminal and SFTP browser, with no account and no cloud sync.
It runs on macOS and on a physical iPhone. This is a stripped fork of
[`gwitko/Conduit`](https://github.com/gwitko/Conduit) (Apache-2.0) kept in the
tunn.sh monorepo under `./flutter` so its protocol changes (`info --json`,
`tunn dial`) stay in lockstep with the Go server.

## What's here

- SSH terminal sessions with saved machine profiles, tag and search filters,
  sorting, and tabbed workspaces.
- Per-host tmux integration: attach or create a session on connect, choose the
  start directory, and expose tmux prefix, action, and scrollback controls.
- SFTP browser for navigating, downloading, uploading, renaming, and deleting files.
- OpenSSH private-key, password, hardware security key, and external
  (server-driven) authentication, including FIDO `ed25519-sk` / `ecdsa-sk`.
- SSH bastion/jump-host support (`ssh -J`-style two-hop connections).
- Import or generate an `ed25519` key on device, with optional passphrase
  encryption and one-tap public-key copy/export.
- Trusted host-key management with explicit fingerprint review.
- Optional device-auth app lock (Touch ID) for saved machines and credentials.
- Built-in terminal themes, font sizing, palette choices, and on-screen key row.

## What was stripped from upstream Conduit

To keep `./flutter` pure Apache-2.0 and focused on the two tunn.sh targets, this
fork removes the upstream Android `proot`/Arch local shell (and its GPL/LGPL
bundled binaries and `third_party/` source-offer tree), Mosh sessions
(`dart_mosh`), the backup/export feature, and the upstream website/fastlane
release tooling. The Android platform target is deferred to a later milestone.
See tunn.sh issue #102 for the roadmap.

## Build & run

Prerequisites: Flutter (stable), an Xcode toolchain, and a Go toolchain — the
`tunn dial` engine is embedded from the Go tree in this repo.

The app links an embedded Go `tunn dial` engine that differs per platform:

| Platform | Engine | Make target | Where it lands |
| --- | --- | --- | --- |
| macOS | `libtunn.dylib` (dynamic, `c-shared`) | `make dial-lib` | `flutter/macos/Frameworks/libtunn.dylib` |
| iOS | `TunnDial.xcframework` (static, `c-archive`) | `make dial-lib-ios` | `flutter/ios/Frameworks/TunnDial.xcframework` |

Both build outputs are generated and gitignored — build the matching one before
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

To build an installable App Store archive and upload it to TestFlight, use the
operator-local release target (macOS with Xcode signed in to the team in
`Signing.xcconfig`, plus the App Store Connect API key in the environment):

```sh
make release-ios                       # no-op that exits 0 when TUNN_ASC_* is unset
```

`make release-ios` runs `scripts/release-ios.sh`, which builds the embedded dial
engine, archives and exports an `.ipa` against `ios/ExportOptions.plist`, and
uploads it with the App Store Connect API key. See
`.agents/skills/ios-release/SKILL.md` for the release procedure.

A build with no signing set up at all still compiles the binary and is useful for
CI — `flutter build ios --no-codesign` — but it cannot be installed on a device.

Signing is separate from the upload: the *signing* half of `flutter build ipa`
relies on this Mac's Xcode being signed in to the team set as
`DEVELOPMENT_TEAM` in the gitignored `Signing.xcconfig`; the App Store Connect
API key only authenticates the *upload*.

## Signing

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

Signing uses Xcode's automatic signing (`CODE_SIGN_STYLE = Automatic`). The app
requests no special entitlements, so `ios/Runner/Runner.entitlements` is an
empty `<dict/>` — it is still referenced by `CODE_SIGN_ENTITLEMENTS`, which is
why the file exists.

If you prefer the Xcode UI instead of an xcconfig, open
`ios/Runner.xcworkspace`, select the **Runner** target → **Signing &
Capabilities**, pick your team, and change the bundle identifier there (note that
this writes the team into the tracked `project.pbxproj`, which is why the
xcconfig route is preferred).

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

## License

Conduit's own source code is licensed [Apache-2.0](LICENSE). Bundled third-party
assets are noted in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md). The
terminal is [conduit_vt](https://github.com/gwitko/conduit_vt), a fork of
xterm.dart, and SSH is handled by
[dartssh2_conduit](https://github.com/gwitko/dartssh2_conduit).

## Contributors

Conduit is improved by community contributions. See
[CONTRIBUTORS.md](CONTRIBUTORS.md) for the upstream acknowledgements.
