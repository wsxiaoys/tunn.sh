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
  `flutter/ios/Flutter/Signing.xcconfig`, and a signing identity for that team
  in the login keychain. On the automatic path, `archive` signs with whatever
  Xcode's automatic signing resolves there (often an `Apple Development`
  identity and a cached Xcode-managed team profile) and `export` re-signs with
  the team's **Apple Distribution** certificate and an **App Store**
  provisioning profile. Setting `TUNN_IOS_PROFILE_NAME` (see §1) forces **both**
  halves to manual signing: the archive signs manually with the **Apple
  Distribution** identity in the keychain and the resolved-or-created App Store
  profile, and the export uses a generated `signingStyle=manual` plist. The
  manual path removes the Apple-ID login, not the need for the signing identity
  in the keychain (the API key still only authenticates the upload and fetches
  the profile).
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
installs it into `~/Library/MobileDevice/Provisioning Profiles/`, and drives
**both** halves manually — it writes a gitignored
`flutter/ios/Flutter/ReleaseSigning.xcconfig` (included by `Debug.xcconfig` and
`Release.xcconfig`, removed when the run ends) that pins
`CODE_SIGN_STYLE`/specifier per target so `xcodebuild archive` signs manually
(`project.pbxproj` sets `CODE_SIGN_STYLE = "$(TUNN_CODE_SIGN_STYLE)"` for the app
and `"$(TUNN_NSE_CODE_SIGN_STYLE)"` / `"$(TUNN_LA_CODE_SIGN_STYLE)"` /
`"$(TUNN_SE_CODE_SIGN_STYLE)"` / `"$(TUNN_PT_CODE_SIGN_STYLE)"` for the four
app extensions, because a plain xcconfig assignment loses to the pbxproj's own
setting), and exports with a generated `signingStyle=manual` plist. The manual
plist is written at run time into `flutter/build/ios/`;
`flutter/ios/ExportOptions.plist` (automatic) is left untouched.
`TUNN_IOS_PROFILE_UUID` is optional: when set, the profile already installed
under that UUID is verified against the name instead of being resolved by name.
To also sign the four app extensions manually, set their corresponding profile
env vars (and optional `*_UUID` pins):

- `TUNN_IOS_NSE_PROFILE_NAME` / `TUNN_IOS_NSE_PROFILE_UUID` — `NotificationService` (`<bundle>.NotificationService`)
- `TUNN_IOS_LA_PROFILE_NAME` / `TUNN_IOS_LA_PROFILE_UUID` — `TunnLiveActivity` (`<bundle>.LiveActivity`)
- `TUNN_IOS_SE_PROFILE_NAME` / `TUNN_IOS_SE_PROFILE_UUID` — `TunnShareExtension` (`<bundle>.ShareExtension`)
- `TUNN_IOS_PT_PROFILE_NAME` / `TUNN_IOS_PT_PROFILE_UUID` — `PacketTunnel` (`<bundle>.PacketTunnel`)

For each extension whose `*_PROFILE_NAME` is set alongside
`TUNN_IOS_PROFILE_NAME`, the script resolves-or-creates that profile, writes its
specifier into `ReleaseSigning.xcconfig`, and adds its entry to the generated
manual plist. Each extension is only forced to manual signing when its profile
is given, so omitting it leaves that extension on Xcode automatic signing (and
never Manual with an empty specifier). All ten profile variables are operator
values — unset by default, never committed.

**No login, but the keychain still asks.** Removing the Apple-ID login does not
remove macOS's per-key authorization, and an operator *will* be prompted unless it
is handled once: the signing identities live in the login keychain, and the first
time a non-interactive process uses one, macOS shows *"codesign wants to use the
key …"* — the archive pass and the export both sign, so an attempted unattended run
can stop on a dialog per key (observed: several prompts for a single release).
Once, with the account that owns the keychain:

```sh
security set-key-partition-list -S apple-tool:,apple: -s ~/Library/Keychains/login.keychain-db
```

`man security` is explicit that `apple:` must be in the partition list "if you'd
like to run /usr/bin/codesign with the key"; `-s` selects the keys that can sign.
The alternative is Keychain Access → the key → Get Info → **Access Control** →
**Always Allow** for `codesign`. Both widen access to those private keys — any
process can then use them without asking — so make that trade deliberately and
prefer it only on a dedicated release Mac.

**Check that it took, from a non-interactive session** — the failure mode is a
dialog, so a run started over `ssh` hangs instead of erroring. Sign a throwaway
file with each identity the release uses (list them with
`security find-identity -v -p codesigning`: one development identity for the
archive, one distribution identity for the export):

```sh
printf 'x' > /tmp/probe
for id in "<Apple Development: …>" "<Apple Distribution: …>"; do
  codesign -f -s "$id" /tmp/probe && echo "no prompt: $id"
done
```

Both lines printing means a release can run without anyone at the keyboard.

## 2. Where the gate runs, and where the Mac's checks belong

The PR/merge gate for iOS work does not depend on the operator release Mac.
In `.github/workflows/build.yml`, pull requests run the `lint` job on
`ubuntu-latest`, and master pushes run path-filtered jobs across `ubuntu-latest`
(Go tests, Flutter analyze/test, Android Kotlin tests, script tests, web checks),
`macos-latest` (Go tests, `project.pbxproj` lint, and iOS Swift unit tests on
the Simulator), and `windows-latest` (Windows Go/PS1/node tests). Locally on
Linux, run `flutter analyze` (0 errors, 0 warnings), `flutter test`, and (when
touching Go) `go test ./... -count=1`.

The Mac is for artifacts, not for the gate — `make dial-lib-ios`, `flutter build
ipa`, the export and the upload. The checks that ride with them belong to the
release run, not to every PR that happens to touch the client: the export count of
the **archived** binary (`xcrun dyld_info -exports`) and the `App Icon and Launch
Image Assets Validation` block. *Releasing* below is where that machinery runs.

**The transport is not a verdict.** `ssh laptop.tunn` fails for
seconds-to-minutes while the node re-registers on the relay
(`no path to laptop.tunn`), and a failed *dial* never says anything about the
tree. A step that must reach the Mac retries the transport; it does not report a
failed gate.

**What the Linux gate cannot see, so the release must.** `flutter analyze` and
`flutter test` read the iOS sources, not the archived artifact, so two classes
pass them and still ship broken: the archive-time strip empties the export trie
after linking, whatever the linker was told, and only `xcrun dyld_info -exports`
on the archive sees it; and the launch-image validation exists only inside
`flutter build ipa`. Anything that needs the real iOS runtime is the same shape.
None of it is visible to the merge gate — it is covered by a release run against
the artifact (see *Troubleshooting*).

## 3. Releasing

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
`TUNN_IOS_PROFILE_NAME` set, **both** halves are steered to manual signing —
the archive via the generated `ReleaseSigning.xcconfig` and the export via the
manual plist and installed profile — so the login is not needed at all.

## 4. TestFlight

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

## 5. Review notes for external testing

The reviewer-facing App Review / TestFlight submission notes (including the
in-app demo path and optional System VPN explanation) live in
`docs/dev/app-review-notes.md`. Keep that file in sync with the demo commands
and tree whenever the review path changes.

## 6. Troubleshooting

- **The Browser says "Browsing is unavailable" on a release build.** The engine
  is linked but not **exported from the artifact that ships**. iOS resolves
  `tunn_dial_*` / `tunn_socks_*` through `DynamicLibrary.process()` — `dlsym`
  against the process image's **export trie** — and two things have to hold.
  (1) The symbols must be in that trie in the **archived** binary: the Runner
  target passes `-Wl,-exported_symbols_list,…/Runner/tunn-exports.txt` alongside
  `-force_load` + `-Wl,-u,<sym>` (`-Wl,-u` only *roots* a symbol so the linker
  keeps it; the list states which set the binary exports). (2) The **archive must
  not strip them away** — this is the half that bit the shipped build: Xcode's
  Release strip style is `all`, and on the main executable the archive/Install
  step runs a full `strip` after linking, emptying the symbol table and the
  export trie whatever the linker was told. Measured on a clean checkout: an
  unstripped `flutter build ios --release` binary exports all `_tunn_*` symbols
  *without* the explicit list, and the archive of the same commit exports none —
  so `STRIP_STYLE = non-global` (which the Runner target sets) is what fixes the
  archive. The list is kept because it pins the contract in one place; whether it
  is still required on top of `non-global` was never isolated. This bites only
  the uploaded build: `flutter build ios --release` never strips, so a device or
  simulator run (and Debug's `ENABLE_TESTABILITY`) resolves the engine fine.
  `scripts/release-ios.sh` refuses the upload when the finished binary misses
  any symbol listed by `scripts/list-ffi-exports.sh` (which matches
  `flutter/ios/Runner/tunn-exports.txt`), and the Terminal falls back to the
  relay bastion silently for the same reason. Verify a build by comparing
  `xcrun dyld_info -exports <Runner.app>/Runner | grep -c ' _tunn_'` against
  `scripts/list-ffi-exports.sh | wc -l` (or
  `grep -c '^_tunn_' flutter/ios/Runner/tunn-exports.txt`) — run it on the
  **archived** binary under `build/ios/archive/` (the iphoneos build under
  `build/ios/iphoneos/` is unstripped and always shows the symbols).
- **Archive aborts with `No Accounts` / `Provisioning profile "iOS Team
  Provisioning Profile: <bundle>" doesn't include the Push Notifications
  capability` (or `doesn't include the aps-environment entitlement`).** The
  app's App ID gained a capability (Push Notifications) and automatic signing on
  a Mac with no signed-in Xcode account falls back to a cached Xcode-managed
  team profile whose entitlements lag. Fix: set `TUNN_IOS_PROFILE_NAME` (and the
  extension profile vars `TUNN_IOS_NSE_PROFILE_NAME`,
  `TUNN_IOS_LA_PROFILE_NAME`, `TUNN_IOS_SE_PROFILE_NAME`,
  `TUNN_IOS_PT_PROFILE_NAME` as needed), which forces the archive to manual
  signing via `ReleaseSigning.xcconfig`. If an existing App Store profile
  has gone `INVALID` after the capability change, re-create and install it
  before re-running.
- **Archive fails with no signing identity.** Nothing in the login keychain can
  sign for the team in `Signing.xcconfig`. Xcode → Settings → Accounts adds a
  development identity; the API key cannot substitute for this — it authenticates
  the **upload** and, on the manual path, fetches the profile. With a development
  identity present the archive succeeds even with no Xcode account, so check the
  export error below before assuming the archive is what broke.
- **`TunnDial.xcframework` missing.** Run `make dial-lib-ios` (it needs macOS).
  Use `TUNN_IOS_SKIP_DIAL=1` only when the framework is already built.
- **`Invalid Signature` / profile mismatch on upload.** The exported ipa must
  carry an **Apple Distribution** certificate and an **App Store** provisioning
  profile — on the manual path from the generated `signingStyle=manual` plist, on
  the automatic path from Xcode's export step. Most often the cause is assuming
  the macOS client's Developer ID p12 covers iOS; it does not. Check what actually
  landed rather than guessing: `security cms -D -i Payload/Runner.app/embedded.mobileprovision
  | plutil -extract Name raw -` names the profile, and
  `codesign -dvvv Payload/Runner.app` names the signing authority.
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
