# iOS release — App Store Connect setup and `make release-ios`

Status: the release *script* has landed (`scripts/release-ios.sh`, the
`release-ios` target). The **one-time account setup below is not done yet**: the
app record for `sh.tunn.ios-app` still has to be created in the App Store
Connect UI, and the external-testing path is still open (section 5). Everything
the operator has to export, and every command, is in this file.

This is the operator runbook for `make release-ios`. The source of truth is
`scripts/release-ios.sh` and the `release-ios` target in the `Makefile`; where
this file lists variables it quotes that script's `--help` output.

## Prerequisites (one-time, in App Store Connect)

None of this can be scripted. Two different Apple objects are involved and they
are easy to conflate:

- The **registered bundle id** `sh.tunn.ios-app` — resource id `CFMXF226G2`.
  This is just the identifier; it does not accept builds.
- The **app record** — a separate object in App Store Connect, addressed by an
  app id (currently `6841248594` for the tunn.sh record). TestFlight cannot
  receive a build until this object exists.

Create the app record once, in the UI:

> App Store Connect → **Apps** → **+** → **New App** — platform **iOS**, name
> `tunn.sh`, primary language, an SKU of your choosing, and the bundle id
> `sh.tunn.ios-app`.

This step is **UI-only**. The App Manager API key cannot create an app: a
2026-12-01 attempt with it returned

```
403 FORBIDDEN_ERROR: The resource 'apps' does not allow 'CREATE'. Allowed operations are: GET_COLLECTION, GET_INSTANCE, UPDATE
```

App creation is Admin / Account Holder only, and that key is App Manager.

The rest of the account side, in short:

- **Team id** — `8TV34LSJW3` (TabbyML, Inc). This is the `DEVELOPMENT_TEAM` in
  the gitignored `flutter/ios/Flutter/Signing.xcconfig`.
- **API key** — App Store Connect → **Users and Access** → **Integrations** →
  **App Store Connect API**, role **Admin** or **App Manager**. Download the
  `AuthKey_<KEY_ID>.p8` (the first download is one-shot) and record the
  **Issuer ID** shown above the key list. The `.p8` is used for **upload** and
  for cloud-managed signing; it is not a signing certificate.
- **The Developer ID p12 is not used here.** `make sign-clients` signs the macOS
  client with a **Developer ID Application** certificate (plus its p12 key).
  That certificate **cannot sign an iOS App Store build** — it is for
  distributing a Mac app outside the App Store. If you hold that p12, it does
  not cover iOS.
- **What signs the archive** — the team already holds an **Apple Distribution**
  certificate (`97N53KTJC4`). What does not exist yet is an **App Store
  provisioning profile**; Xcode's automatic signing creates it on the first
  archive. So the archive pass depends on this Mac's Xcode being signed in to
  team `8TV34LSJW3`, not on any file the operator exports.

## Environment

`scripts/release-ios.sh --help` is the frozen contract. Verbatim:

```
Environment:
  TUNN_ASC_KEY_FILE      path to the App Store Connect API private key
                         (AuthKey_<KEY_ID>.p8). Required; never its contents.
  TUNN_ASC_KEY_ID        the API key id. Required.
  TUNN_ASC_KEY_ISSUER    the API issuer UUID. Required.
  TUNN_IOS_UPLOADER      uploader to use, one of:
                           altool  (default) xcrun altool --upload-app, the
                                   command Flutter's own `build ipa` output
                                   points at, now deprecated upstream.
                           itms    xcrun iTMSTransporter -m upload, the forward
                                   path.
  TUNN_IOS_BUILD_NAME    build name override (default: flutter/pubspec.yaml's
                         `version:` before '+', e.g. 1.4.14). Must be numeric.
  TUNN_IOS_BUILD_NUMBER  build number override (default: `git rev-list --count
                         HEAD`). Must be numeric and unique per upload.
  TUNN_IOS_SKIP_DIAL=1   skip `make dial-lib-ios` (use an already-built
                         flutter/ios/Frameworks/TunnDial.xcframework).
  TUNN_IOS_APP_ID        App Store Connect app *record* id for the TestFlight URL
                         printed at the end (default: 6841248594). This is not
                         the bundle-id resource id (CFMXF226G2, the registered
                         identifier's own object) — the web UI addresses apps by
                         the app record id.
  DRY_RUN=1              print every command without running it.

  FLUTTER, XCRUN, MAKE, GIT, UNAME  override the tools taken from PATH.
```

`TUNN_ASC_KEY_FILE` is a **path**, never the bytes — the key never enters the
tree. The script stages a `0600` copy at
`~/.appstoreconnect/private_keys/AuthKey_<KEY_ID>.p8` if it is not already in
one of the uploader's search paths.

Keep the three values in a file outside the tree and source it before the
release, so the secret is never typed into a shell history or a committed file:

```sh
# ~/.config/tunn/release-ios.env   (outside the tree, chmod 600)
export TUNN_ASC_KEY_FILE="$HOME/keys/AuthKey_ABCDEFGHIJ.p8"
export TUNN_ASC_KEY_ID=ABCDEFGHIJ
export TUNN_ASC_KEY_ISSUER=00000000-0000-0000-0000-000000000000

# then, in the repo checkout:
. ~/.config/tunn/release-ios.env
```

**No-op without the key.** With any of `TUNN_ASC_KEY_FILE`, `TUNN_ASC_KEY_ID`
or `TUNN_ASC_KEY_ISSUER` unset the script prints a notice and **exits 0** —
a build without the key stays green. That is why `make release-ios` is safe to
leave in a pipeline: it only has an effect for an operator who has exported the
key.

## Releasing

Run it on macOS with Xcode. `TunnDial.xcframework` has to exist first:

```sh
make dial-lib-ios                     # macOS only: builds flutter/ios/Frameworks/TunnDial.xcframework
DRY_RUN=1 make release-ios            # print every command, run nothing
make release-ios                      # build, export the .ipa, upload to TestFlight
```

`make release-ios` runs `scripts/release-ios.sh`, which:

1. builds the embedded dial engine (`make dial-lib-ios`) unless
   `TUNN_IOS_SKIP_DIAL=1`;
2. runs `flutter build ipa --release` with `--build-name` / `--build-number`
   and `flutter/ios/ExportOptions.plist`, which archives (`xcodebuild archive`)
   and exports (`-exportArchive`) without uploading;
3. uploads the exported `.ipa` with the App Store Connect API key —
   `TUNN_IOS_UPLOADER=altool` (default) or `itms`.

**Version policy.** The build **name** is the part of `flutter/pubspec.yaml`'s
`version:` before `+` (e.g. `1.4.14`); the build **number** is
`git rev-list --count HEAD`, monotonic per upload. TestFlight needs the build
number unique per upload, which is why a plain `flutter build ipa` (that leaves
it to Xcode) is not enough. Both `TUNN_IOS_BUILD_NAME` and
`TUNN_IOS_BUILD_NUMBER` override them and must be numeric.

**Artifacts.** The archive and the exported ipa land under `flutter/build/ios/`:

- `flutter/build/ios/archive/Runner.xcarchive` — the archive
- `flutter/build/ios/ipa/*.ipa` — the exported ipa the script uploads

On success the script prints the TestFlight URL for the app record
(`https://appstoreconnect.apple.com/apps/<TUNN_IOS_APP_ID>/testflight/ios`).

## TestFlight

The build shows as **Processing** in App Store Connect before it is testable.

- **Internal group first.** Up to **100** App Store Connect users. No review:
  the build is available to the internal group as soon as processing finishes.
  Use this to confirm the upload and the app on a device.
- **External group.** Needs a **beta app description** and a **feedback email**
  set on the build/version, and the **first build of a version goes through
  Beta App Review** (subsequent builds of that version do not). External testing
  is where the reviewer notes in section 5 matter.
- **Expiry.** Builds expire after **90 days** in TestFlight.
- **Missing Compliance.** A build stuck in *Missing Compliance* means the
  export-compliance question is unanswered. `ITSAppUsesNonExemptEncryption` is
  already `false` in `flutter/ios/Runner/Info.plist`, which answers it up front
  and keeps the build out of that state.

## App Review notes for external testing

External testing needs a concrete testing path, and this is the **open item** —
do not use this runbook as if one exists. The reviewer cannot SSH to any
machine, so a submission cannot rely on "log into your own box". An external
submission needs either a **demo account/room** or an **in-app demo mode** that
works with no operator present; pick one and write it here when it is decided.

The note to the reviewer should explain the transport: the app's browser tab
loads `http://127.0.0.1:<port>` over the app's **own SSH forward**, which is a
plain-HTTP loopback load — not a remote cleartext fetch — and that is why
`NSAllowsArbitraryLoadsInWebContent` is set in `Info.plist`.

## Troubleshooting

- **Archive fails with no signing identity.** Xcode is not signed in to team
  `8TV34LSJW3`. Sign in under Xcode → Settings → Accounts. The App Store
  Connect API key authenticates the **upload**, not the archive pass; it cannot
  substitute for the Xcode login.
- **`TunnDial.xcframework` missing.** The script exits with
  `.../flutter/ios/Frameworks/TunnDial.xcframework: missing (run \`make
  dial-lib-ios\`)`. Run `make dial-lib-ios` — it needs macOS. Use
  `TUNN_IOS_SKIP_DIAL=1` only when the framework is already built.
- **`Invalid Signature` / profile mismatch on upload.** The uploaded ipa was not
  signed with an **Apple Distribution** certificate (`97N53KTJC4`) and an
  **App Store** provisioning profile — most often because the Developer ID p12
  was assumed to cover iOS. It does not. Let Xcode's automatic signing create
  the App Store profile on the archive.
- **`altool --upload-app` is deprecated.** Switch to `TUNN_IOS_UPLOADER=itms`
  (`xcrun iTMSTransporter -m upload`), or deliver the `.ipa` by hand with the
  Transporter app.
- **Build number already used.** TestFlight rejects a reused build number. The
  default (`git rev-list --count HEAD`) is monotonic, so this only bites when
  `TUNN_IOS_BUILD_NUMBER` is pinned or a build is re-uploaded; bump it.
