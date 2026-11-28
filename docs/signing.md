# Signing the macOS client

The `tunn` client installs at one stable path (`$cache/tunn`) and upgrades in
place, so macOS no longer sees a pile of `tunn-<sha256>` copies as separate
apps. But the binary was only **linker-signed ad-hoc** (`codesign -dvv`:
`Identifier=a.out`, `TeamIdentifier=not set`): its code identity (cdhash)
changes on every build, so TCC can read a fresh program at the same path as a
new app and drop folder access across an upgrade.

`scripts/sign-clients.sh` gives `tunn-darwin-arm64` a real **Developer ID
Application** signature — stable signing identifier `sh.tunn.client`, the
Team ID, and the hardened-runtime flag — so macOS treats every version as the
same app. It runs off-Mac with [`rcodesign`][rcodesign]; no macOS host is
needed.

[rcodesign]: https://github.com/indygreg/apple-platform-rs

## The certificate is operator-local

The `Developer ID Application` certificate and its private key never enter the
public tree or CI (this repo carries no production secrets), and they must
**never** be pasted into a chat or an issue. The one-off Apple-side step is to
export them from Keychain Access — *My Certificates* → `Developer ID
Application: <Name> (<TEAMID>)`, expanded so the private key is included →
Export — as a `.p12` plus a password, then drop **both files** (mode 0600) on
the machine that signs. The password travels as a file, never as text. An App
Store Connect API key (`*.p8` + key id + issuer id) would be needed only if we
notarized, which we do not (see below).

Nothing in this repo reads them at rest; the script takes only paths, never
secret values.

## Signing

```sh
make dist                       # the six release binaries -> dist/
CODESIGN_P12=/path/tunn-dev-id.p12 \
CODESIGN_P12_PASS=/path/p12.pass \
  scripts/sign-clients.sh       # default target: dist/tunn-darwin-arm64
```

`CODESIGN_P12_PASS` is the path to a file holding the `.p12` password; the
password itself is only ever handed to `rcodesign` as a file path. With
`CODESIGN_P12` unset the script prints a line and exits 0, so `make dist` and a
cert-less build stay green.

`rcodesign` is pinned to 0.29.0 and sha256-verified before use (downloaded to
`${XDG_CACHE_HOME:-~/.cache}/tunn.sh`; `RC_SIGN` overrides the binary). The
signature passes `--for-notarization`, which requires the Developer ID
certificate, uses a trusted timestamp server, and sets the hardened runtime; it
does **not** submit anything for notarization.

## Verifying

```sh
"$RC_SIGN" print-signature-info dist/tunn-darwin-arm64
```

Observed on a real signed build (`rcodesign` 0.29.0, certificate `Developer ID
Application: TabbyML, Inc (8TV34LSJW3)`):

```
flags:      CodeSignatureFlags(RUNTIME)
identifier: sh.tunn.client
team_name:  8TV34LSJW3
designated: (identifier "sh.tunn.client") and ((anchor apple generic) and
            (... (certificate leaf[subject.OU] = "8TV34LSJW3"))));
cms:        … signature_verifies: true
```

So: a stable `identifier`, a real Team ID, the hardened-runtime flag, and no
`ADHOC`. Two consecutive signed builds report the **same `identifier`** (the
cdhash differs — the trusted timestamp differs), which is the stable identity
TCC keys folder access to. Without the certificate the client stays
linker-signed ad-hoc (`identifier: a.out`, `ADHOC | LINKER_SIGNED`) and the
public/CI build still succeeds: signing is additive, never a hard failure.

## Notarization: not needed

The client is delivered by `ssh <host> download <platform> > "$tmp"`
(`internal/server/bootstrap.go`, `bootstrapScript`) — a shell redirect, so the
file never gets `com.apple.quarantine`. Gatekeeper's notarization gate only
applies to quarantined files, and the folder-access identity TCC needs comes
from the Developer ID signature alone. So there is no App Store Connect API
key, no submit-and-wait, no zip/staple step. Revisit only if the client ever
ships through a browser download, a `.pkg` or AirDrop.

## How the signed client reaches the image

`tunn.sh`'s image is package-only: it `COPY`s the prebuilt binaries from
`dist/` (see `Dockerfile`), so it ships the darwin client exactly as
`scripts/sign-clients.sh` left it — no separate injection step. The image's
`SHA256SUMS` is refreshed by the script; the server hashes the file it actually
serves, so nothing else needs to change. Because a signature covers the final
bytes, sign **after** `make dist` and never rebuild that file afterwards. A
release is then: `make dist` → sign → the operator's image build/deploy (deploy
specifics live outside this repo).

Related: `docs/BACKLOG.md`, `internal/server/bootstrap.go` (the install block).
