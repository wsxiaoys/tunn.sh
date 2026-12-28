# App Store Connect Prerequisites, Signing & Keychain Setup

One-time setup and operator environment reference for `make release-ios`. All
values named below are operator-local and must **never** be committed.

---

## 1. Prerequisites (Once, in App Store Connect)

Two distinct Apple objects:
- **Registered bundle id:** identifier only; accepts no builds.
- **App record:** separate object addressed by an app record id; TestFlight
  cannot receive a build until it exists.

Create the app record in the UI: App Store Connect → **Apps** → **+** → **New
App** (platform **iOS**, name, primary language, SKU, bundle id). This is
**UI-only** — an App Manager API key receives `403 FORBIDDEN_ERROR` on
`POST /v1/apps` (Admin / Account Holder only).

Also required:
- **App Store Connect API key** (Users and Access → **Integrations** → **App
  Store Connect API**, role **Admin** or **App Manager**): download
  `AuthKey_<KEY_ID>.p8` (one-shot download) and note the **Issuer ID**.
  Authenticates upload and cloud-managed profile fetching (not a signing
  certificate).
- **Team & signing identity:** `DEVELOPMENT_TEAM` set in gitignored
  `flutter/ios/Flutter/Signing.xcconfig`, plus a signing identity for that team
  in the login keychain.
  - On the automatic path, `archive` signs with Xcode's automatic signing
    (often `Apple Development` + cached team profile) and `export` re-signs
    with **Apple Distribution** + an **App Store** provisioning profile.
  - Setting `TUNN_IOS_PROFILE_NAME` forces **both** halves to manual signing
    using the **Apple Distribution** identity in the keychain and the
    resolved-or-created App Store profile (removing the Apple-ID login, not the
    keychain signing identity).
- **Not** the macOS client's **Developer ID Application** certificate
  (`make sign-clients`): that signs non-App-Store Mac apps and cannot sign iOS
  App Store builds.
- **App Store version record:** its version string must match the uploaded
  build version when submitting for App Store release (TestFlight itself does
  not require a match).

---

## 2. Operator Environment

If any of `TUNN_ASC_KEY_FILE`, `TUNN_ASC_KEY_ID`, or `TUNN_ASC_KEY_ISSUER` is
unset, `scripts/release-ios.sh` prints a notice and **exits 0** (pipeline-safe).

`TUNN_ASC_KEY_FILE` is a **path**, never raw key bytes. Keep the values outside
the tree (`chmod 600`) and source before releasing:

```sh
# e.g. ~/.config/tunn/release-ios.env (chmod 600)
export TUNN_ASC_KEY_FILE="$HOME/keys/AuthKey_<KEY_ID>.p8"
export TUNN_ASC_KEY_ID=<KEY_ID>
export TUNN_ASC_KEY_ISSUER=<ISSUER_ID>

. ~/.config/tunn/release-ios.env
```

- The script stages a `0600` copy of the `.p8` at
  `~/.appstoreconnect/private_keys/AuthKey_<KEY_ID>.p8` if not already on the
  uploader search path; `scripts/release-ios.sh`'s `EXIT` cleanup trap
  automatically removes that staged copy when the run finishes (leaving any
  pre-existing file at that path untouched).
- `TUNN_IOS_APP_ID` (optional) prints a direct TestFlight link.
- `TUNN_IOS_UPLOADER` selects `altool` (default) or `itms`.

### Manual Signing Without Xcode Login

Set `TUNN_IOS_PROFILE_NAME` to an App Store provisioning profile name so
`scripts/release-ios.sh` resolves or creates the profile via the API key,
installs it under `~/Library/MobileDevice/Provisioning Profiles/`, writes a
temporary gitignored `flutter/ios/Flutter/ReleaseSigning.xcconfig` (included by
`Debug.xcconfig` and `Release.xcconfig`, deleted after the run) pinning
`CODE_SIGN_STYLE` / specifier per target (`project.pbxproj` uses
`$(TUNN_CODE_SIGN_STYLE)` and `$(TUNN_{NSE,LA,SE,PT}_CODE_SIGN_STYLE)` because
plain xcconfig assignments lose to pbxproj settings), and exports with a
generated `signingStyle=manual` plist in `flutter/build/ios/` (leaving
`flutter/ios/ExportOptions.plist` untouched).

Optional `TUNN_IOS_PROFILE_UUID` verifies an already-installed profile UUID
against the name. To also sign the four app extensions manually, set their
corresponding env vars (omitting an extension leaves it on automatic signing,
never Manual with an empty specifier):

- `TUNN_IOS_NSE_PROFILE_NAME` / `TUNN_IOS_NSE_PROFILE_UUID` — `NotificationService` (`<bundle>.NotificationService`)
- `TUNN_IOS_LA_PROFILE_NAME` / `TUNN_IOS_LA_PROFILE_UUID` — `TunnLiveActivity` (`<bundle>.LiveActivity`)
- `TUNN_IOS_SE_PROFILE_NAME` / `TUNN_IOS_SE_PROFILE_UUID` — `TunnShareExtension` (`<bundle>.ShareExtension`)
- `TUNN_IOS_PT_PROFILE_NAME` / `TUNN_IOS_PT_PROFILE_UUID` — `PacketTunnel` (`<bundle>.PacketTunnel`)

---

## 3. Non-Interactive Keychain Authorization

Removing Xcode Apple-ID login does not remove macOS per-key keychain prompts
(*"codesign wants to use the key …"*). Over non-interactive `ssh`, a prompt
hangs instead of erroring. Authorize once on a dedicated release Mac:

```sh
security set-key-partition-list -S apple-tool:,apple: -s ~/Library/Keychains/login.keychain-db
```

*(Alternative: Keychain Access → key → Get Info → Access Control → Always Allow
for `codesign`. Both allow any local process to sign with those keys, so prefer
only on a dedicated release Mac.)*

Verify non-interactively against each identity returned by
`security find-identity -v -p codesigning`:

```sh
printf 'x' > /tmp/probe
for id in "<Apple Development: …>" "<Apple Distribution: …>"; do
  codesign -f -s "$id" /tmp/probe && echo "no prompt: $id"
done
```

Both lines printing confirms unattended releases will not hang on a dialog.
