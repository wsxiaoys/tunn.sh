# spikes/ghostty-vt — Kitty keyboard + graphics viability

One-off spike for card **t_6f467b9b**. Question: can we get **Kitty
correctness** — the **Kitty keyboard protocol** and **Kitty graphics** — in the
terminal, and at what cost? `conduit_vt` (our `xterm.dart` fork) has neither
(`git grep -rn -iE 'kitty|graphic|sixel|apc' -- flutter/packages/conduit_vt/lib`
→ 0 hits).

**No production code is touched.** This PR only adds `spikes/ghostty-vt/`
(probes + READMEs) and one throwaway Go test
(`internal/muxer/kittygraphics_transport_test.go`). Nothing here is a dependency
of the app.

## The four questions

| # | Spike | Given / When / Then | Verdict |
|---|-------|---------------------|---------|
| 001 | graphics-surface (discriminating) | Given `ghostty_dart` on linux x64, when fed a raw-RGBA Kitty graphics APC (`f=32,s=2,v=2,a=T`), then the image, its pixels, the placements and a drawable `RenderState.imagePlacements()` entry are readable | **VALIDATED** |
| 002 | kitty-keyboard | Given the same terminal, when fed `CSI ? u` and `CSI > 5 u`, then the engine replies on the pty channel and `kittyKeyboardFlags` reflects the push; a chord encodes to different bytes with flags off vs on | **VALIDATED** |
| 003 | e2e-transport | Given a chunked APC burst (`m=1` … `m=0`, payload > one chunk), when it crosses our mux, then it arrives byte-for-byte and does not block | **VALIDATED** |
| 004 | fork-cost | Given our fork vs upstream `xterm` 4.0.0, then what is the upper bound on the re-paste work | **VALIDATED (analysis)** |

See each directory's `README.md` for the raw evidence.

## Which package / do we package it ourselves

The candidate set collapses to **one** family:

- **`ghostty_dart` 0.1.1 + `ghostty_dart_flutter` 0.1.3 + `ghostty_dart_xterm`
  0.1.1** (bindings / widgets / xterm-4.0.0 API adapter) over upstream
  **libghostty-vt**.
- **Excluded — `ghostty_vte` (kingwill101):** `ghostty_vte_bindings_generated`
  has zero hits for `image|graphic|kitty|sixel|placement` and exports no
  graphics type → **no graphics**, out. (It does cover keyboard.)
- **Excluded — `libghostty` 0.0.13 + `flterm` 0.0.6:** bound to a pre-1.0
  libghostty-vt commit.

`ghostty_dart` is a **thin FFI binding + widget**, not a re-implementation: the
engine is upstream libghostty-vt (stable C ABI, MIT). 001/002/003 are real
public-API results on that engine, so the capability is not "a three-week-old
project"'s UX, it is libghostty-vt's.

**Recommendation:** treat **libghostty-vt via `ghostty_dart`** as the target
core, and plan the move as **a re-fork of `ghostty_dart_xterm` plus a re-paste of
our local deltas** (004: ~2,573 local lines across 44 files + 4 new files, with
two structural gaps), **not** as a dependency bump on `conduit_vt`.

## Pin + vendor fallback (the accepted risk)

The risk is real and is *not* covered by "the upstream will keep being
maintained". What covers it:

- **Pin, don't float.** `pubspec.yaml` pins `ghostty_dart: 0.1.1` exactly (no
  caret). `pubspec.lock` is committed so the exact build-hook download is
  recorded. The engine revision is pinned by the build hook's `native-v1.0.0-r1`
  release, and is observable at runtime (`libghosttyVtVersion` = `1.0.0` here).
- **Version-drift note.** The Dart package is generated from the **1.0.2**
  headers; the prebuilt native it downloads is **1.0.0** `releaseFast`. Pin them
  together (or build the native from a chosen commit) before relying on 1.0.2-only
  behaviour.
- **Vendor fallback.** If the thin binding stalls, the engine is still upstream
  libghostty-vt with a stable 1.0 C ABI and an MIT license — fork/vendor the
  binding (or write our own `dart:ffi` surface) and keep the pinned native. Cost
  is bounded because the binding is thin.
- **Accepted risk, stated plainly:** single author, 2-star, weeks-old repo
  (created 2026-11-09, last push ~2026-11-15), no maintenance guarantee. We
  accept it **only** with the pins above, our own regression tests, and a
  willingness to vendor the binding. That is the condition; "it'll be fine" is
  not.

## Known residuals

- **iOS unverified.** Probes ran on **linux x64** only. iOS is a known residual
  and is **not** listed as a blocker (per the card).
- The re-paste upper bound in 004 is an *analysis*, not an implementation; the
  escape-layer and zmodem gaps are the parts that make it weeks, not days.

## Layout

```
spikes/ghostty-vt/
├── README.md                 # this page
├── pubspec.yaml              # the single Dart probe project (001 + 002)
├── pubspec.lock              # pinned dependency set
├── .gitignore                # ignores .dart_tool/ and build/
├── 001-graphics-surface/{README.md, bin/probe.dart}
├── 002-kitty-keyboard/{README.md, bin/probe.dart}   # shares the pubspec above
├── 003-e2e-transport/README.md                      # + internal/muxer test
└── 004-fork-cost/README.md
```

001 and 002 are one Dart project with a shared `pubspec.yaml` at this level
(the card's "001/002 一个 Dart 项目"); run both from here:

```sh
export PATH=/opt/data/flutter-sdk/flutter/bin:$PATH PUB_CACHE=/opt/data/flutter-pub-cache
cd spikes/ghostty-vt && dart pub get
dart run 001-graphics-surface/bin/probe.dart
dart run 002-kitty-keyboard/bin/probe.dart
```

`dart analyze .` reports **no issues**; the Go test lives next to the muxer it
exercises and `go test ./internal/muxer -count=1` is green.

## Head-to-head (comparison)

| Dimension | `ghostty_dart` + libghostty-vt | `ghostty_vte` | `libghostty` 0.0.13 + `flterm` |
|---|---|---|---|
| Kitty graphics | ✅ (001, real API results) | ❌ none exported | ❌ pre-1.0 engine |
| Kitty keyboard | ✅ (002) | ◑ keyboard only | ❌ pre-1.0 engine |
| Engine | libghostty-vt 1.0.0 (stable 1.0 C ABI, MIT) | libghostty-vt (pre-1.0 commit) | pre-1.0 commit |
| API-for-xterm-4.0.0 adapter | ✅ `ghostty_dart_xterm` | — | — |
| Transport safe for APC bursts | ✅ (003, byte-exact) | — | — |
| Re-paste cost | 004: ~2.6k local lines, 2 structural gaps | — | — |

**Winner:** `ghostty_dart` over libghostty-vt — it is the only candidate that
provides Kitty graphics *and* keyboard, and 001–003 prove it works and survives
our transports.
