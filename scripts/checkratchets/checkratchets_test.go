package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
}

func TestWallclockSleepDetectionAndExemptions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"pkg/basic_test.go": `package pkg

import (
	"testing"
	"time"
)

func TestBasic(t *testing.T) {
	// time.Sleep(time.Second) inside comment must be ignored
	_ = "time.Sleep(time.Second)" // string literal must be ignored
	time.Sleep(time.Millisecond)  // line 11: unexempt
	time.Sleep(time.Millisecond)  // wallclock-sleep: wait for OS timer
	// wallclock-sleep: preceding line exemption
	time.Sleep(time.Millisecond)
	// wallclock-sleep:
	time.Sleep(time.Millisecond) // line 16: empty reason must NOT exempt
	// wallclock-sleep:   
	time.Sleep(time.Millisecond) // line 18: whitespace-only reason must NOT exempt
	// wallclock-sleep: separated by blank line must NOT exempt

	time.Sleep(time.Millisecond) // line 21: unexempt
	_ = 1 // wallclock-sleep: trailing comment on previous statement must NOT exempt
	time.Sleep(time.Millisecond) // line 23: unexempt
}
`,
		"pkg/alias_test.go": `package pkg

import (
	"testing"
	tm "time"
)

func TestAlias(t *testing.T) {
	tm.Sleep(tm.Millisecond) // line 9: aliased import must be caught
}
`,
		"pkg/notime_test.go": `package pkg

import "testing"

type fakeTime struct{}

func (fakeTime) Sleep(int) {}

func TestNoTimeImport(t *testing.T) {
	var time fakeTime
	time.Sleep(1) // no "time" import -> must not flag
}
`,
		"pkg/synctest_test.go": `package pkg

import (
	"testing"
	st "testing/synctest"
	"time"
)

func TestSynctestExempt(t *testing.T) {
	st.Run(func() {
		time.Sleep(time.Second) // exempt inside synctest.Run
	})
	st.Test(t, func(t *testing.T) {
		time.Sleep(time.Second) // exempt inside synctest.Test
	})
	time.Sleep(time.Millisecond) // line 16: outside synctest MUST be caught
}

func helperOutsideSynctest() {
	time.Sleep(time.Millisecond) // line 20: outside synctest MUST be caught
}
`,
		"pkg/synctest_default_test.go": `package pkg

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestSynctestDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Second)
	})
	synctest.Run(func() {
		time.Sleep(time.Second)
	})
}
`,
		// Skipped directories must not be scanned.
		"testdata/ignored_test.go": `package td
import "time"
func f() { time.Sleep(time.Second) }
`,
		"flutter/ignored_test.go": `package fl
import "time"
func f() { time.Sleep(time.Second) }
`,
		"vendor/ignored_test.go": `package vn
import "time"
func f() { time.Sleep(time.Second) }
`,
		"node_modules/ignored_test.go": `package nm
import "time"
func f() { time.Sleep(time.Second) }
`,
	})

	res, err := scanRepo(root, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("scanRepo: %v", err)
	}

	got := res.Violations[RuleWallclockSleep]
	want := map[string][]int{
		"pkg/basic_test.go":    {11, 16, 18, 21, 23},
		"pkg/alias_test.go":    {9},
		"pkg/synctest_test.go": {16, 20},
	}

	if len(got) != len(want) {
		t.Fatalf("wallclock_sleep files = %v, want %v", got, want)
	}
	for f, wantLines := range want {
		gotLines := got[f]
		if len(gotLines) != len(wantLines) {
			t.Errorf("%s: lines = %v, want %v", f, gotLines, wantLines)
			continue
		}
		for i := range wantLines {
			if gotLines[i] != wantLines[i] {
				t.Errorf("%s[%d]: line = %d, want %d (all=%v)", f, i, gotLines[i], wantLines[i], gotLines)
			}
		}
	}
}

func TestExecNoCtxDetectionAndExemptions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"cmd/app/main.go": `package main

import (
	"context"
	"os/exec"
)

func run(ctx context.Context) {
	_ = exec.CommandContext(ctx, "echo", "ok") // allowed
	_ = exec.Command("echo", "bad")            // line 10: unexempt
	_ = exec.Command("echo", "ok")             // exec-detached: spawns background helper
	// exec-detached: detached child outlives parent
	_ = exec.Command("echo", "ok")
	// exec-detached:
	_ = exec.Command("echo", "empty-reason")   // line 15: unexempt
}
`,
		"internal/worker/alias.go": `package worker

import osexec "os/exec"

func run() {
	_ = osexec.Command("ls") // line 6: aliased import must be caught
}
`,
		"internal/worker/worker_test.go": `package worker

import "os/exec"

func helper() {
	_ = exec.Command("ls") // *_test.go must be ignored by exec_no_ctx
}
`,
		"internal/gen/codegen.go": `//go:build ignore

package main

import "os/exec"

func main() {
	_ = exec.Command("go", "version") // standalone codegen skipped
}
`,
		"scripts/helper/main.go": `package main

import "os/exec"

func main() {
	_ = exec.Command("ls") // outside cmd/ and internal/ -> ignored
}
`,
	})

	res, err := scanRepo(root, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("scanRepo: %v", err)
	}

	got := res.Violations[RuleExecNoCtx]
	want := map[string][]int{
		"cmd/app/main.go":          {10, 15},
		"internal/worker/alias.go": {6},
	}

	if len(got) != len(want) {
		t.Fatalf("exec_no_ctx files = %v, want %v", got, want)
	}
	for f, wantLines := range want {
		gotLines := got[f]
		if len(gotLines) != len(wantLines) {
			t.Errorf("%s: lines = %v, want %v", f, gotLines, wantLines)
			continue
		}
		for i := range wantLines {
			if gotLines[i] != wantLines[i] {
				t.Errorf("%s[%d]: line = %d, want %d", f, i, gotLines[i], wantLines[i])
			}
		}
	}
}

func TestSunsetExpiryAndValidation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"cmd/a.go": `package a

// sunset(2027-01-26): expires after 2027-01-26
const s = "// sunset(2020-01-01): inside string must be ignored"
const raw = ` + "`" + `/* sunset(2020-01-01) inside raw string */` + "`" + `

/*
 * SUNSET(2027-01-25): multi-line block comment expired on 2027-01-26
 */
func sunset(x string) {}
`,
		"flutter/lib/a.dart": `// Sunset(2027-99-99): invalid calendar date
const s = '// sunset(2020-01-01)';
const r = r'// sunset(2020-01-01)';
/* sunset(2027-01-20): expired dart block comment */
`,
		"flutter/lib/a.g.dart": `// sunset(2020-01-01): generated dart must be skipped
`,
		"scripts/old.sh": `#!/bin/sh
echo "sunset(2020-01-01)"
echo '# sunset(2020-01-01)'
echo "${#var}"
# sunset(2027-01-25): expired shell workaround
`,
		"web/app/foo.ts": `const x = ` + "`// sunset(2020-01-01)`" + `;
// sunset(2027-01-26): valid on 2027-01-26
`,
		"scripts/checkratchets/fake_test.go": `package main
// sunset(2020-01-01): test files inside scripts/checkratchets must be skipped
`,
		"testdata/old.go": `package td
// sunset(2020-01-01): testdata skipped
`,
	})

	// On 2027-01-26: 2027-01-26 passes; 2027-01-25, 2027-01-20, and 2027-99-99 fail.
	resOnDate, err := scanRepo(root, time.Date(2027, 1, 26, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("scanRepo(2027-01-26): %v", err)
	}
	wantOn26 := []struct {
		file   string
		line   int
		substr string
	}{
		{"cmd/a.go", 8, "sunset expired on 2027-01-25"},
		{"flutter/lib/a.dart", 1, `invalid sunset date "2027-99-99"`},
		{"flutter/lib/a.dart", 4, "sunset expired on 2027-01-20"},
		{"scripts/old.sh", 5, "sunset expired on 2027-01-25"},
	}
	if len(resOnDate.SunsetErrors) != len(wantOn26) {
		t.Fatalf("sunset errors on 2027-01-26 = %+v, want %d errors", resOnDate.SunsetErrors, len(wantOn26))
	}
	for i, w := range wantOn26 {
		got := resOnDate.SunsetErrors[i]
		if got.File != w.file || got.Line != w.line || !strings.Contains(got.Message, w.substr) {
			t.Errorf("error[%d] = %+v, want file=%s line=%d substr=%q", i, got, w.file, w.line, w.substr)
		}
	}

	// On 2027-01-27: 2027-01-26 in cmd/a.go:3 and web/app/foo.ts:2 now also expire.
	resNextDay, err := scanRepo(root, time.Date(2027, 1, 27, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("scanRepo(2027-01-27): %v", err)
	}
	var sawCmdA3, sawWebTs2 bool
	for _, se := range resNextDay.SunsetErrors {
		if se.File == "cmd/a.go" && se.Line == 3 && strings.Contains(se.Message, "sunset expired on 2027-01-26") {
			sawCmdA3 = true
		}
		if se.File == "web/app/foo.ts" && se.Line == 2 && strings.Contains(se.Message, "sunset expired on 2027-01-26") {
			sawWebTs2 = true
		}
	}
	if !sawCmdA3 || !sawWebTs2 {
		t.Fatalf("expected cmd/a.go:3 and web/app/foo.ts:2 to expire on 2027-01-27; got %+v", resNextDay.SunsetErrors)
	}
}

func TestRatchetCheckMode(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("exact_match_passes_silently", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFiles(t, root, map[string]string{
			"scripts/checkratchets/ratchets.json": "{\n  \"exec_no_ctx\": {\n    \"internal/a/a.go\": 1\n  },\n  \"wallclock_sleep\": {\n    \"internal/a/a_test.go\": 1\n  }\n}\n",
			"internal/a/a.go": `package a
import "os/exec"
func f() { _ = exec.Command("ls") }
`,
			"internal/a/a_test.go": `package a
import "time"
func f() { time.Sleep(time.Millisecond) }
`,
		})
		var stdout, stderr bytes.Buffer
		code := run([]string{"-root", root}, &stdout, &stderr, now)
		if code != 0 {
			t.Fatalf("exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("expected silent pass; stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	t.Run("below_limit_and_deleted_file_pass_with_notice", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFiles(t, root, map[string]string{
			"scripts/checkratchets/ratchets.json": `{
  "exec_no_ctx": {
    "internal/a/a.go": 3,
    "internal/deleted/gone.go": 2
  },
  "wallclock_sleep": {}
}
`,
			"internal/a/a.go": `package a
import "os/exec"
func f() { _ = exec.Command("ls") }
`,
		})
		var stdout, stderr bytes.Buffer
		code := run([]string{"-root", root}, &stdout, &stderr, now)
		if code != 0 {
			t.Fatalf("exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "note: 2 ratchet entries can be tightened") {
			t.Fatalf("stdout = %q, want tighten notice for 2 entries", stdout.String())
		}
	})

	t.Run("exceeds_limit_and_unlisted_file_fail_with_annotations", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFiles(t, root, map[string]string{
			"scripts/checkratchets/ratchets.json": `{
  "exec_no_ctx": {
    "internal/a/a.go": 1
  },
  "wallclock_sleep": {}
}
`,
			"internal/a/a.go": `package a
import "os/exec"
func f() {
	_ = exec.Command("ls")
	_ = exec.Command("pwd")
}
`,
			"internal/new/new_test.go": `package n
import "time"
func f() {
	time.Sleep(time.Millisecond)
}
`,
		})
		var stdout, stderr bytes.Buffer
		code := run([]string{"-root", root}, &stdout, &stderr, now)
		if code == 0 {
			t.Fatalf("exit = 0, want non-zero")
		}
		out := stdout.String()
		for _, want := range []string{
			"::error file=internal/a/a.go,line=4::exec_no_ctx:",
			"::error file=internal/a/a.go,line=5::exec_no_ctx:",
			"::error file=internal/new/new_test.go,line=4::wallclock_sleep:",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout missing %q;\ngot:\n%s", want, out)
			}
		}
	})
}

func TestRatchetTightenMode(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("lowers_and_removes_entries_and_is_idempotent", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFiles(t, root, map[string]string{
			"scripts/checkratchets/ratchets.json": `{
  "exec_no_ctx": {
    "internal/a/a.go": 3,
    "internal/clean/clean.go": 2,
    "internal/deleted/gone.go": 1
  },
  "wallclock_sleep": {
    "internal/a/a_test.go": 2
  }
}
`,
			"internal/a/a.go": `package a
import "os/exec"
func f() { _ = exec.Command("ls") }
`,
			"internal/clean/clean.go": `package clean
func f() {}
`,
			"internal/a/a_test.go": `package a
import "time"
func f() {
	time.Sleep(time.Millisecond)
	time.Sleep(time.Millisecond)
}
`,
		})
		ratchetsFile := filepath.Join(root, "scripts", "checkratchets", "ratchets.json")

		var stdout, stderr bytes.Buffer
		code := run([]string{"-root", root, "-tighten"}, &stdout, &stderr, now)
		if code != 0 {
			t.Fatalf("first tighten exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}

		gotBytes, err := os.ReadFile(ratchetsFile)
		if err != nil {
			t.Fatal(err)
		}
		wantJSON := `{
  "exec_no_ctx": {
    "internal/a/a.go": 1
  },
  "wallclock_sleep": {
    "internal/a/a_test.go": 2
  }
}
`
		if string(gotBytes) != wantJSON {
			t.Fatalf("tightened json =\n%s\nwant:\n%s", string(gotBytes), wantJSON)
		}

		// Second tighten must be a clean no-op without rewriting the file.
		oldTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := os.Chtimes(ratchetsFile, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		code = run([]string{"-root", root, "-tighten"}, &stdout, &stderr, now)
		if code != 0 {
			t.Fatalf("second tighten exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		fi, err := os.Stat(ratchetsFile)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.ModTime().Equal(oldTime) {
			t.Fatalf("second tighten rewrote identical file (mtime %v != %v)", fi.ModTime(), oldTime)
		}
	})

	t.Run("refuses_to_modify_when_violation_present", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		orig := `{
  "exec_no_ctx": {
    "internal/a/a.go": 1,
    "internal/deleted/gone.go": 2
  },
  "wallclock_sleep": {}
}
`
		writeFiles(t, root, map[string]string{
			"scripts/checkratchets/ratchets.json": orig,
			"internal/a/a.go": `package a
import "os/exec"
func f() {
	_ = exec.Command("ls")
	_ = exec.Command("pwd")
}
`,
		})
		var stdout, stderr bytes.Buffer
		code := run([]string{"-root", root, "-tighten"}, &stdout, &stderr, now)
		if code == 0 {
			t.Fatalf("exit = 0, want non-zero when actual > limit")
		}
		gotBytes, err := os.ReadFile(filepath.Join(root, "scripts", "checkratchets", "ratchets.json"))
		if err != nil {
			t.Fatal(err)
		}
		if string(gotBytes) != orig {
			t.Fatalf("ratchets.json was modified despite failure:\n%s", string(gotBytes))
		}
	})

	t.Run("refuses_to_modify_when_sunset_expired", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		orig := `{
  "exec_no_ctx": {
    "internal/deleted/gone.go": 2
  },
  "wallclock_sleep": {}
}
`
		writeFiles(t, root, map[string]string{
			"scripts/checkratchets/ratchets.json": orig,
			"cmd/expired.go": `package main
// sunset(2026-12-31): expired
`,
		})
		var stdout, stderr bytes.Buffer
		code := run([]string{"-root", root, "-tighten", "-as-of", "2027-01-01"}, &stdout, &stderr, now)
		if code == 0 {
			t.Fatalf("exit = 0, want non-zero when sunset expired")
		}
		gotBytes, err := os.ReadFile(filepath.Join(root, "scripts", "checkratchets", "ratchets.json"))
		if err != nil {
			t.Fatal(err)
		}
		if string(gotBytes) != orig {
			t.Fatalf("ratchets.json was modified despite sunset failure:\n%s", string(gotBytes))
		}
	})
}

func TestSunsetAdditionalLanguagesAndDateValidation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"ios/App.swift": `/* outer /* nested sunset(2027-01-20) */ still comment sunset(2027-01-21) */
let s = """
// sunset(2020-01-01) inside swift multiline string
"""
`,
		"android/Main.kt": `// sunset(2027-1-5): non-zero-padded date is invalid
// sunset(): empty date is invalid
// sunset(2027-02-29): non-leap-year date is invalid
// sunset(2028-02-29): valid leap-year date in future
`,
		"web/App.tsx": `const x = "// sunset(2020-01-01)";
/* sunset(2027-01-19): expired tsx block comment */
`,
	})

	res, err := scanRepo(root, time.Date(2027, 1, 26, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("scanRepo: %v", err)
	}
	want := []struct {
		file   string
		line   int
		substr string
	}{
		{"android/Main.kt", 1, `invalid sunset date "2027-1-5"`},
		{"android/Main.kt", 2, `invalid sunset date ""`},
		{"android/Main.kt", 3, `invalid sunset date "2027-02-29"`},
		{"ios/App.swift", 1, "sunset expired on 2027-01-20"},
		{"ios/App.swift", 1, "sunset expired on 2027-01-21"},
		{"web/App.tsx", 2, "sunset expired on 2027-01-19"},
	}
	if len(res.SunsetErrors) != len(want) {
		t.Fatalf("got %d errors: %+v, want %d", len(res.SunsetErrors), res.SunsetErrors, len(want))
	}
	for i, w := range want {
		got := res.SunsetErrors[i]
		if got.File != w.file || got.Line != w.line || !strings.Contains(got.Message, w.substr) {
			t.Errorf("error[%d] = %+v, want file=%s line=%d substr=%q", i, got, w.file, w.line, w.substr)
		}
	}
}

func TestCLIAndRatchetValidationErrors(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("invalid_as_of", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		code := run([]string{"-root", t.TempDir(), "-as-of", "2027-99-99"}, &stdout, &stderr, now)
		if code != 2 {
			t.Fatalf("exit = %d, want 2; stderr=%q", code, stderr.String())
		}
	})

	t.Run("unknown_rule_in_ratchets_json", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFiles(t, root, map[string]string{
			"scripts/checkratchets/ratchets.json": `{"bogus_rule": {"a.go": 1}}` + "\n",
		})
		var stdout, stderr bytes.Buffer
		code := run([]string{"-root", root}, &stdout, &stderr, now)
		if code != 1 || !strings.Contains(stderr.String(), "unknown ratchet rule") {
			t.Fatalf("exit=%d stderr=%q, want exit 1 with unknown ratchet rule", code, stderr.String())
		}
	})

	t.Run("negative_limit_in_ratchets_json", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFiles(t, root, map[string]string{
			"scripts/checkratchets/ratchets.json": `{"exec_no_ctx": {"internal/a/a.go": -1}}` + "\n",
		})
		var stdout, stderr bytes.Buffer
		code := run([]string{"-root", root}, &stdout, &stderr, now)
		if code != 1 || !strings.Contains(stderr.String(), "negative ratchet limit") {
			t.Fatalf("exit=%d stderr=%q, want exit 1 with negative ratchet limit", code, stderr.String())
		}
	})
}
