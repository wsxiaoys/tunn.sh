# 002 — kitty-keyboard

**Question:** Given the same `VtTerminal`, when it receives `CSI ? u` and
`CSI > 5 u`, then does the engine reply on the pty channel and does
`kittyKeyboardFlags` reflect the negotiated flags? And when `KeyEncoder` encodes
a chord (Ctrl+Shift+X) and an arrow key, do the bytes differ between kitty flags
off and on?

## How

`002-kitty-keyboard/bin/probe.dart` reuses the **same Dart project/pubspec** as
001 (run it from `spikes/ghostty-vt/`, package resolution walks up to the shared
`pubspec.yaml`):

```sh
export PATH=/opt/data/flutter-sdk/flutter/bin:$PATH PUB_CACHE=/opt/data/flutter-pub-cache
cd spikes/ghostty-vt && dart pub get && dart run 002-kitty-keyboard/bin/probe.dart
```

The probe:

1. writes `ESC [ ? u` and drains `onWritePty`,
2. writes `ESC [ > 5 u` (push flags 5 = `disambiguate | reportAlternates`) and
   re-reads `terminal.kittyKeyboardFlags`,
3. syncs a `KeyEncoder` from the terminal (`setFromTerminal`) and encodes the
   same events under flags off / on / all(31).

## Evidence — real stdout

```
== 1. flags query: CSI ? u ==
flags before query: KittyKeyboardFlags() (value 0)
pty reply bytes: [0x1b 0x5b 0x3f 0x30 0x75]
pty reply as text: ESC[?0u
reply is non-empty: true

== 2. push flags: CSI > 5 u ==
kittyKeyboardFlags after push: KittyKeyboardFlags(disambiguate | reportAlternates) (value 5)
push reply bytes: [] (a push has no reply)
  disambiguate: true
  reportEvents: false
  reportAlternates: true
  reportAll: false

== 3. KeyEncoder: same events under flags off vs on ==
flags OFF kittyKeyboardFlags=0  flags ON kittyKeyboardFlags=5

event            | flags OFF (0)        | flags ON (5)          | flags ALL (31)        | OFF!=ON
Ctrl+Shift+X     | ESC[120;6u [0x1b 0x5b 0x31 0x32 0x30 0x3b 0x36 0x75] | ESC[120:88;6u [0x1b 0x5b 0x31 0x32 0x30 0x3a 0x38 0x38 0x3b 0x36 0x75] | ESC[120:88;6u [0x1b 0x5b 0x31 0x32 0x30 0x3a 0x38 0x38 0x3b 0x36 0x75] | DIFFER
ArrowUp          | ESC[A [0x1b 0x5b 0x41] | ESC[A [0x1b 0x5b 0x41] | ESC[1;1:1A [0x1b 0x5b 0x31 0x3b 0x31 0x3a 0x31 0x41] | same
Ctrl+ArrowUp     | ESC[1;5A [0x1b 0x5b 0x31 0x3b 0x35 0x41] | ESC[1;5A [0x1b 0x5b 0x31 0x3b 0x35 0x41] | ESC[1;5:1A [0x1b 0x5b 0x31 0x3b 0x35 0x3a 0x31 0x41] | same
Escape           | ESC [0x1b]           | ESC[27u [0x1b 0x5b 0x32 0x37 0x75] | ESC[27u [0x1b 0x5b 0x32 0x37 0x75] | DIFFER
'a' (text)       | a [0x61]             | a [0x61]              | ESC[97;;97u [0x1b 0x5b 0x39 0x37 0x3b 0x3b 0x39 0x37 0x75] | same

== assertions ==
flags query replied: true
push reflected flags 5: true
Ctrl+Shift+X differs between flags OFF and ON: true
002 kitty-keyboard PASS (chord encoding changes with the flags)
```

Reading the three required facts:

- **`CSI ? u` reply:** pty bytes `[0x1b 0x5b 0x3f 0x30 0x75]` = `ESC [ ? 0 u`
  (flags currently 0 — the protocol reply, not silence). Reply channel is
  `onWritePty`, exactly as the card expected.
- **`CSI > 5 u` push:** `kittyKeyboardFlags` becomes value **5**
  (`disambiguate | reportAlternates`); a push correctly produces no reply.
- **Byte pairs:**
  - Ctrl+Shift+X — flags OFF `ESC[120;6u` vs flags ON `ESC[120:88;6u`, i.e.
    `1b 5b 31 32 30 3b 36 75` vs `1b 5b 31 32 30 3a 38 38 3b 36 75`. They
    **DIFFER**: the kitty "report alternates" flag adds the `:88` ("X") after
    the `120` ("x") key code. Kitty encoding is demonstrably active.
  - Escape — `ESC` (0x1b) vs `ESC[27u`, also **DIFFER**.

## Surprises (the honest part)

- A **plain arrow key** does *not* differ between flags off and on
  (`ESC[A` in both). That is protocol-correct, not a bug: an unmodified arrow is
  already unambiguous, so Kitty flags 1/4 leave it as `CSI A`. It only changes
  under `reportAll` (flag 8), where it becomes `ESC[1;1:1A`. The probe therefore
  also prints the flags-ALL column so the difference is visible somewhere.
- So handing the client a plain arrow as the "proof" would have been misleading;
  the chord (which the kitty protocol actually changes) is the real signal.

## Verdict: VALIDATED

The query is answered on the pty channel, the pushed flags are reflected in
`kittyKeyboardFlags`, and the same chord encodes to **different bytes** with the
flags off vs on. Kitty keyboard encoding is live.

### What worked
- `CSI ? u` reply, `CSI > 5 u` push reflected, `KeyEncoder.encode` changing with
  the negotiated flags (chord and Escape differ; arrow differs under `reportAll`).

### What didn't
- Nothing. The only surprise is protocol-correct (arrows are unchanged until
  `reportAll`).

### Recommendation for the real build
- Drive `KeyEncoder` from `setFromTerminal(terminal)` after every write, as the
  docs require, so a program's flag pushes are picked up.
