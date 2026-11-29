# tunnels.sh macOS client (Conduit fork)

A native macOS client for [tunn.sh](https://tunn.sh): reach the machines in your
room from a desktop SSH terminal and SFTP browser, with no account and no cloud
sync. This is a stripped fork of [`gwitko/Conduit`](https://github.com/gwitko/Conduit)
(Apache-2.0) kept in the tunn.sh monorepo under `./flutter` so its protocol
changes (`info --json`, `tunn dial`) stay in lockstep with the Go server.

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

To keep `./flutter` pure Apache-2.0 and macOS-focused, this fork removes the
upstream Android `proot`/Arch local shell (and its GPL/LGPL bundled binaries and
`third_party/` source-offer tree), Mosh sessions (`dart_mosh`), the
backup/export feature, and the upstream website/fastlane release tooling. The
Android platform target is deferred to a later milestone; iOS will be added in a
follow-up. See tunn.sh issue #102 for the roadmap.

## Build

```sh
flutter pub get
flutter analyze
flutter test
flutter build macos
```

## License

Conduit's own source code is licensed [Apache-2.0](LICENSE). Bundled third-party
assets are noted in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md). The
terminal is [conduit_vt](https://github.com/gwitko/conduit_vt), a fork of
xterm.dart, and SSH is handled by
[dartssh2_conduit](https://github.com/gwitko/dartssh2_conduit).

## Contributors

Conduit is improved by community contributions. See
[CONTRIBUTORS.md](CONTRIBUTORS.md) for the upstream acknowledgements.
