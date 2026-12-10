# Flutter testing — shared doubles and shared harnesses

This document states the norm for writing and reviewing Flutter tests under
`flutter/test/`. Read it before adding a new feature test, and enforce it in
review.

## Why this norm exists

In the Round 6 test-reduction audit, Flutter accounted for **76% of the
audit's actionable LOC** (3,715 / 4,877), and **41 test files exceed 800 LOC**
(up from 32 → 39 → 41 across audit rounds).

Most of that bloat is duplicated test doubles and repeated widget-pump
scaffolding, even though `flutter/test/support/test_doubles.dart` already
carries 25 shared double classes — including:

- `ImmediateTerminalRepository` (`flutter/test/support/test_doubles.dart:252`)
- `FakeSftpSession` (`flutter/test/support/test_doubles.dart:359`)
- `ControllableAuxSession` (`flutter/test/support/test_doubles.dart:677`)

## Rules

### 1. Reuse a double from `flutter/test/support/test_doubles.dart` before writing one

If the shape you need does not exist, extend
`flutter/test/support/test_doubles.dart` with a named class and use it in the
test. A private `_Fake…` class inside a test file is rejected in review.

**Why:** a private fake cannot be reused, cannot be fixed once for every
caller, and silently diverges from the production interface it implements,
while `test_doubles.dart` is the one place a change to that interface needs
updating.

### 2. Prefer a fake that records and asserts over a bespoke stub

Use recording fakes such as `ControllableAuxSession` and `FakeSftpSession`
rather than a one-off stub that only returns a canned value.

**Why:** a recording fake lets a later test assert on calls and ordering
without replacing or duplicating the double.

### 3. Do not sleep on wall time in a widget test

Use `package:fake_async` (`FakeAsync`), a completion seam, or an injected
clock. A `Future<void>.delayed(...)` inside `tester.runAsync` is a flake, not
a wait. The one exception is a deliberate failure injector, labelled as such in
a comment.

**Why:** wall-clock sleeps race with host load and CI scheduling, turning
deterministic widget tests into intermittent flakes and slowing the suite.

### 4. Build the `TerminalPage` shell once and parameterise the session

Use the shared harness rather than pasting a 25-line pump block per test:
`flutter/test/support/terminal_page_harness.dart` exposing
`pumpTerminalPage(...)`.

This module is being landed by the in-flight terminal-suite test-migration
card. Until `terminal_page_harness.dart` exists, a test keeps its own helper,
and the **second** caller promotes it to `flutter/test/support/` — never a
third copy.

**Why:** repeated pump blocks duplicate provider and route wiring, so any
change to `TerminalPage` construction breaks every copy.

### 5. Keep one `pump…`/`settle` helper per file

Define a single file-level `pump…`/`settle` helper and call it from every
`testWidgets` in that file.

**Why:** inline pump/settle boilerplate inflates test files and buries the
inputs each test actually varies.

## Worked example — what Rule 1 forbids

This is recent, brand-new code (not legacy) that duplicates three doubles
already present in `flutter/test/support/test_doubles.dart` — 109 LOC on day
one:

- `flutter/test/features/terminal/terminal_viewer_comments_test.dart:40`:
  `class _FakeSftp implements SftpSession {`
  (already exists as `FakeSftpSession` at `test_doubles.dart:359`)
- `flutter/test/features/terminal/terminal_viewer_comments_test.dart:90`:
  `class _AuxTerminalSession extends TrackableTerminalSession`
  (already exists as `ControllableAuxSession` at `test_doubles.dart:677`)
- `flutter/test/features/terminal/terminal_viewer_comments_test.dart:136`:
  `class _MapTerminalRepository implements SshTerminalRepository`
  (already exists as `ImmediateTerminalRepository` at `test_doubles.dart:252`)

A sibling file repeats the same pattern — 149 LOC beside the shared doubles:

- `flutter/test/features/terminal/terminal_files_cache_test.dart:24`:
  `class _FakeAuxSession implements SshTerminalSession, SshSessionAux {`
- `flutter/test/features/terminal/terminal_files_cache_test.dart:96`:
  `class _FakeSftp implements SftpSession {`

In both files, any missing hook belongs on the shared class in
`flutter/test/support/test_doubles.dart`, not in a private `_Fake…` copy.
