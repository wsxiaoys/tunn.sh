---
name: ios-release
description: >-
  Release the tunn.sh iOS client: archive it, upload it to App Store Connect
  with `make release-ios`, and drive TestFlight (internal, then external). Use
  when asked to build, upload or ship the iOS app, when setting up or fixing its
  App Store Connect path, or when an iOS archive/upload/review step fails.
---

# Releasing the tunn.sh iOS client

`make release-ios` is the whole release. This file is the procedure around it:
what has to exist in App Store Connect first, what the operator exports, how a
build reaches TestFlight, and what the usual failures mean.

The command line's source of truth is `scripts/release-ios.sh` and the
`release-ios` target in the `Makefile`. Run `scripts/release-ios.sh --help`
before trusting any paraphrase, including this one.

**No operator values belong in this tree** — see "Nothing unpublished" in the
`dev` skill. The team id, the app record id, the API key id and issuer, and the
key/certificate paths are operator-local: they live in the operator's own notes
and environment, outside the repo, never in a commit. This file names none of
them; where a value is needed it says which variable or file carries it.

## 0. Prerequisites (once, in App Store Connect)

Two different Apple objects, easy to conflate:

- the **registered bundle id** — an identifier only; it accepts no builds;
- the **app record** — a separate object in App Store Connect, addressed by an
  app record id. TestFlight cannot receive a build until it exists.

Create the app record in the UI: App Store Connect → **Apps** → **+** → **New
App** — platform **iOS**, a name, a primary language, an SKU, and the bundle id.
This step is **UI-only**: an App Manager API key cannot create an app —
`POST /v1/apps` answers

```
403 FORBIDDEN_ERROR: The resource 'apps' does not allow 'CREATE'. Allowed operations are: GET_COLLECTION, GET_INSTANCE, UPDATE
```

because app creation is Admin / Account Holder only.

Also needed:

- **App Store Connect API key** — Users and Access → **Integrations** → **App
  Store Connect API**, role **Admin** or **App Manager**. Download the
  `AuthKey_<KEY_ID>.p8` (the first download is one-shot) and note the **Issuer
  ID** shown above the key list. This key authenticates the **upload** and
  cloud-managed signing; it is not a signing certificate.
- **A team** whose `DEVELOPMENT_TEAM` is set in the gitignored
  `flutter/ios/Flutter/Signing.xcconfig`. The archive pass signs with Xcode's
  automatic signing and that team's **Apple Distribution** certificate; the
  **App Store provisioning profile** is created on the first archive — or, when
  `TUNN_IOS_PROFILE_NAME` is set (see §1), resolved-or-created through the API
  key instead.
- **Not** the macOS client's **Developer ID Application** certificate — the one
  `make sign-clients` uses, with its p12. That certificate signs a Mac app
  distributed outside the App Store and **cannot** sign an iOS App Store build;
  holding it does not cover iOS.

There is also an App Store **version record** per platform (App Store Connect
creates one when the app record is created). Its version string has to match the
uploaded build version when the app is submitted for release — TestFlight itself
does not require the match.

## 1. Environment

With any of `TUNN_ASC_KEY_FILE`, `TUNN_ASC_KEY_ID` or `TUNN_ASC_KEY_ISSUER`
unset, the script prints a notice and **exits 0**, so `make release-ios` is safe
to leave in a pipeline: it only has an effect for an operator who has exported
the key.

`TUNN_ASC_KEY_FILE` is a **path**, never the bytes. Keep the three values in a
file outside the tree and source it before releasing, so the secret never
reaches a shell history or a commit:

```sh
# outside the tree, chmod 600 — e.g. ~/.config/tunn/release-ios.env
export TUNN_ASC_KEY_FILE="$HOME/keys/AuthKey_<KEY_ID>.p8"
export TUNN_ASC_KEY_ID=<KEY_ID>
export TUNN_ASC_KEY_ISSUER=<ISSUER_ID>

# in the repo checkout:
. ~/.config/tunn/release-ios.env
```

The script stages a `0600` copy of the `.p8` at
`~/.appstoreconnect/private_keys/AuthKey_<KEY_ID>.p8` when it is not already in
one of the uploader's search paths. `TUNN_IOS_APP_ID` (the app record id) only
adds a direct TestFlight link to the output; the release works without it.
`TUNN_IOS_UPLOADER` picks the uploader: `altool` (default) or `itms`.

**Signing, and needing no Xcode login.** With `TUNN_IOS_PROFILE_NAME` unset,
`flutter build ipa` signs through this Mac's Xcode account — Xcode has to be
signed in to the team. Set it to an App Store provisioning profile name instead
and no Xcode login is needed: the script resolves that profile through the API
key (creating it with an Apple Distribution certificate if it does not exist),
installs it into `~/Library/MobileDevice/Provisioning Profiles/`, and exports
with a generated `signingStyle=manual` plist. The manual plist is written at run
time into `flutter/build/ios/`; `flutter/ios/ExportOptions.plist` (automatic) is
left untouched. `TUNN_IOS_PROFILE_UUID` is optional: when set, the profile
already installed under that UUID is verified against the name instead of being
resolved by name. Both variables are operator values — unset by default, never
committed.

## 2. Releasing

Run it on macOS with Xcode:

```sh
make dial-lib-ios             # macOS only: builds flutter/ios/Frameworks/TunnDial.xcframework
DRY_RUN=1 make release-ios    # print every command, run nothing
make release-ios              # build, export the .ipa, upload to TestFlight
```

`make release-ios` runs `scripts/release-ios.sh`, which

1. builds the embedded dial engine (`make dial-lib-ios`) unless
   `TUNN_IOS_SKIP_DIAL=1`;
2. runs `flutter build ipa --release` with `--build-name` / `--build-number` and
   `flutter/ios/ExportOptions.plist`, which archives (`xcodebuild archive`) and
   exports (`-exportArchive`) without uploading;
3. uploads the exported `.ipa` with the App Store Connect API key.

**Version policy.** The build **name** is the part of `flutter/pubspec.yaml`'s
`version:` before `+`; the build **number** is `git rev-list --count HEAD`,
monotonic per upload. TestFlight needs the build number unique per upload, which
is why a bare `flutter build ipa` (which leaves the number to Xcode) is not
enough. `TUNN_IOS_BUILD_NAME` and `TUNN_IOS_BUILD_NUMBER` override both and must
be numeric.

**Artifacts** land under `flutter/build/ios/`: `archive/Runner.xcarchive` (the
archive) and `ipa/*.ipa` (the file the script uploads).

Note the split inside `flutter build ipa`: its internal `xcodebuild archive` /
`-exportArchive` pass `-allowProvisioningUpdates` but no `-authenticationKey*`
flags, so on the default path **signing** relies on the Mac's Xcode being signed
in to the team, while the API key authenticates the **upload**. With
`TUNN_IOS_PROFILE_NAME` set the export half is driven by the manual plist and
the installed profile, so the login is not needed at all.

## 3. TestFlight

- The build shows as **Processing** before it is testable.
- **Internal group first** — up to 100 App Store Connect users, no review; the
  build is available as soon as processing finishes. Use it to confirm the upload
  and the app on a device.
- **External group** — needs a beta app description and a feedback email, and the
  **first build of a version goes through Beta App Review** (later builds of that
  version normally do not). External testers are where the review notes matter.
- Builds expire after **90 days**.
- **Missing Compliance** means the export-compliance question is unanswered.
  `ITSAppUsesNonExemptEncryption=false` in `flutter/ios/Runner/Info.plist`
  answers it up front and keeps builds out of that state.

## 4. Review notes for external testing

The reviewer cannot SSH to any machine, so a submission cannot rest on "log into
your own box": it needs a testing path that works with no operator present.
Write the concrete steps here **only once the app really has them** (an in-app
demo mode, or a demo room); never describe a path the shipped build does not
carry.

Explain the transport in the notes: the browser tab loads
`http://127.0.0.1:<port>` over the app's **own SSH forward** — a loopback
plain-HTTP load, not a remote cleartext fetch — which is why
`NSAllowsArbitraryLoadsInWebContent` is set in `Info.plist`.

## 5. Troubleshooting

- **Archive fails with no signing identity.** Xcode is not signed in to the team
  in `Signing.xcconfig`: Xcode → Settings → Accounts. The App Store Connect API
  key authenticates the **upload**, not the archive pass, and cannot substitute
  for the login.
- **`TunnDial.xcframework` missing.** Run `make dial-lib-ios` (it needs macOS).
  Use `TUNN_IOS_SKIP_DIAL=1` only when the framework is already built.
- **`Invalid Signature` / profile mismatch on upload.** The ipa was not signed
  with an **Apple Distribution** certificate and an **App Store** provisioning
  profile — most often because the Developer ID p12 was assumed to cover iOS. It
  does not; let Xcode's automatic signing create the profile on the archive.
- **`altool --upload-app` is deprecated.** Switch to `TUNN_IOS_UPLOADER=itms`
  (`xcrun iTMSTransporter -m upload`), or deliver the `.ipa` by hand with the
  Transporter app.
- **Build number already used.** TestFlight rejects a reused build number. The
  default is monotonic, so this bites only when `TUNN_IOS_BUILD_NUMBER` is
  pinned or a build is re-uploaded; bump it.
- **The export fails — `No Accounts`, `No profiles for '…' were found` or
  `Copy failed`.** Two environment traps, both handled by setting
  `TUNN_IOS_PROFILE_NAME`:
  - `No Accounts` / `No profiles …` / `Cloud signing permission error: You
    haven't been given access to cloud-managed distribution certificates` — the
    Mac's Xcode has no signed-in Apple ID, so automatic signing has nothing to
    fall back on, and cloud-managed signing needs an **Admin**-scoped key (the
    release key is App Manager). Sign manually instead: `TUNN_IOS_PROFILE_NAME`
    names an App Store profile that the API key resolves-or-creates and installs.
  - `Copy failed`, explained further down as `rsync error: syntax or usage error
    (code 1) … [server=3.5.2]` in the newest
    `Runner_*.xcdistributionlogs/IDEDistribution*.log` — a homebrew `rsync`
    (3.5.x) earlier on `PATH` shadows the `/usr/bin/rsync` Xcode's IPA copy step
    expects. The script runs every Xcode step with `/usr/bin` ahead on `PATH`;
    when driving `xcodebuild` by hand, do the same.

  On failure the script prints the tail of that newest `IDEDistribution*.log`
  next to `flutter`'s own output, so these lines are not buried.
