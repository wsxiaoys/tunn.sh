# Third-party notices

Conduit's own source code is licensed under Apache-2.0. This file covers the
third-party assets redistributed with this build.

## Bundled assets

| Asset | Source | License |
| --- | --- | --- |
| `assets/fonts/AtkynsonMonoNerdFontMono-Regular.otf` | [Atkinson Hyperlegible Mono](https://www.brailleinstitute.org/freefont/) Nerd Font patched build | SIL Open Font License 1.1 — see [`assets/fonts/LICENSE-AtkynsonMono.txt`](assets/fonts/LICENSE-AtkynsonMono.txt) |
| `assets/icon/*` | Conduit project artwork | Apache-2.0 |

This macOS build bundles no GPL/LGPL binaries. Upstream Conduit's Android local
shell (proot/Arch Linux) and its corresponding-source offer were removed on
import; see the repository history and issue #102 for details.

Source dependencies fetched at build time (`dartssh2_conduit`, `conduit_vt`) are
Apache-2.0; see each package's own license.
