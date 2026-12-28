# iOS Release Troubleshooting

Common build, archive, signing, export, and upload failures for
`make release-ios`.

---

## Browser Says "Browsing is unavailable" on a Release Build

The Go engine is linked but not **exported from the archived binary**. iOS
resolves `tunn_dial_*` / `tunn_socks_*` through `DynamicLibrary.process()`
(`dlsym` against the process image's **export trie**), requiring two invariants:

1. **Symbols in the export trie:** the Runner target passes
   `-Wl,-exported_symbols_list,…/Runner/tunn-exports.txt` alongside
   `-force_load` + `-Wl,-u,<sym>` (`-Wl,-u` only roots a symbol so the linker
   keeps it; the list declares what the binary exports).
2. **Archive must not strip them:** Xcode's default Release strip style (`all`)
   runs a full `strip` after linking during archive/Install, emptying the
   export trie regardless of linker flags. `STRIP_STYLE = non-global` on the
   Runner target fixes the archive (plain `flutter build ios --release` never
   strips, which is why local device/simulator runs can appear healthy while
   the archived IPA ships broken).

`scripts/release-ios.sh` refuses to upload if the archived binary misses any
symbol listed by `scripts/list-ffi-exports.sh` (matching
`flutter/ios/Runner/tunn-exports.txt`). Verify manually against the **archived**
binary under `build/ios/archive/` (not `build/ios/iphoneos/`):

```sh
xcrun dyld_info -exports <Runner.app>/Runner | grep -c ' _tunn_'
scripts/list-ffi-exports.sh | wc -l
```

---

## Archive Aborts: `No Accounts` / Missing `Push Notifications` or `aps-environment`

The App ID gained a capability (e.g. Push Notifications) and automatic signing
on a Mac without a signed-in Xcode account fell back to a stale cached team
profile.

**Fix:** set `TUNN_IOS_PROFILE_NAME` (plus extension `*_PROFILE_NAME` vars as
needed — see [signing-setup.md](signing-setup.md)) to force manual signing via
`ReleaseSigning.xcconfig`. If an existing App Store profile went `INVALID`
after the capability change, re-create and install it first.

---

## Archive Fails With No Signing Identity

Nothing in the login keychain can sign for the team in `Signing.xcconfig`. Add
a development/distribution identity via Xcode → Settings → Accounts or import
into the login keychain (the API key only authenticates upload and fetches
profiles).

---

## `TunnDial.xcframework` Missing

Run `make dial-lib-ios` on macOS. Only set `TUNN_IOS_SKIP_DIAL=1` when the
framework is already built.

---

## `Invalid Signature` / Profile Mismatch on Upload

The exported `.ipa` must carry an **Apple Distribution** certificate and an
**App Store** provisioning profile (not the macOS client's Developer ID
Application p12). Inspect what actually landed:

```sh
security cms -D -i Payload/Runner.app/embedded.mobileprovision | plutil -extract Name raw -
codesign -dvvv Payload/Runner.app
```

---

## `altool --upload-app` Is Deprecated

Switch to `TUNN_IOS_UPLOADER=itms` (`xcrun iTMSTransporter -m upload`), or
deliver the `.ipa` manually with the Transporter app.

---

## Build Number Already Used

TestFlight rejects reused build numbers. The default (`git rev-list --count
HEAD`) is monotonic; this only hits when `TUNN_IOS_BUILD_NUMBER` is pinned or a
commit is re-uploaded — bump `TUNN_IOS_BUILD_NUMBER`.

---

## Export Fails: `No Accounts`, `No profiles for '…' were found`, or `Copy failed`

- **`No Accounts` / `No profiles …` / `Cloud signing permission error`:**
  automatic signing has no signed-in Apple ID, and cloud-managed distribution
  certificates require an **Admin**-scoped API key (the release key is App
  Manager). Fix: set `TUNN_IOS_PROFILE_NAME` for manual signing.
- **`Copy failed` (`rsync error: syntax or usage error (code 1) … [server=3.5.2]`
  in `Runner_*.xcdistributionlogs/IDEDistribution*.log`):** a Homebrew `rsync`
  (3.5.x) ahead of `/usr/bin/rsync` on `PATH` breaks Xcode's IPA copy step.
  `scripts/release-ios.sh` prepends `/usr/bin` to `PATH`; when invoking
  `xcodebuild` by hand, do the same.
