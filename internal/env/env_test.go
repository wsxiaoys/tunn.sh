package env

import (
	"reflect"
	"strings"
	"testing"
)

// TestBool pins the semantics every client toggle relies on: the recognized
// true/false words (any case, surrounding whitespace ignored), and the default
// for an unset, empty or unrecognized value.
func TestBool(t *testing.T) {
	// neverSet is deliberately absent from the environment.
	const neverSet = "TUNN_ENVBOOL_NEVER_SET"
	const testVar = "TUNN_ENVBOOL_TEST"

	cases := []struct {
		name string
		val  string
		set  bool
		def  bool
		want bool
	}{
		// unset → default
		{neverSet, "", false, true, true},
		{neverSet, "", false, false, false},
		// empty and whitespace-only → default
		{testVar, "", true, true, true},
		{testVar, "", true, false, false},
		{testVar, "   ", true, true, true},
		{testVar, "\t\n ", true, false, false},
		// true words, case-insensitive, whitespace tolerated
		{testVar, "1", true, false, true},
		{testVar, "true", true, false, true},
		{testVar, "yes", true, false, true},
		{testVar, "on", true, false, true},
		{testVar, "TRUE", true, false, true},
		{testVar, "Yes", true, false, true},
		{testVar, " On ", true, false, true},
		// false words, case-insensitive, whitespace tolerated
		{testVar, "0", true, true, false},
		{testVar, "false", true, true, false},
		{testVar, "no", true, true, false},
		{testVar, "off", true, true, false},
		{testVar, "FALSE", true, true, false},
		{testVar, "OFF", true, true, false},
		{testVar, "\tNo\n", true, true, false},
		// unrecognized → default
		{testVar, "maybe", true, true, true},
		{testVar, "maybe", true, false, false},
		{testVar, "2", true, true, true},
	}

	for _, c := range cases {
		if c.set {
			t.Setenv(c.name, c.val)
		}
		if got := Bool(c.name, c.def); got != c.want {
			t.Errorf("Bool(%s=%q, def=%v) = %v, want %v", c.name, c.val, c.def, got, c.want)
		}
	}
}

func TestCleanSubprocessEnv(t *testing.T) {
	t.Parallel()
	in := []string{
		"PATH=/usr/bin:/bin",
		"SSH_AUTH_SOCK=/tmp/agent.sock",
		"1234567890ABCDEF_POSIX_FD_STATE=00000001",
		"deadbeef_posix_fd_state=00000002",
		"MixedCase_Posix_Fd_State=00000003",
		"_POSIX_FD_STATE=bare",
		"POSIX_FD_STATE_EXTRA=keep-me",
		"OTHER=value_with_POSIX_FD_STATE_in_value",
		"HOME=/tmp/home",
	}
	want := []string{
		"PATH=/usr/bin:/bin",
		"SSH_AUTH_SOCK=/tmp/agent.sock",
		"POSIX_FD_STATE_EXTRA=keep-me",
		"OTHER=value_with_POSIX_FD_STATE_in_value",
		"HOME=/tmp/home",
	}
	got := CleanSubprocessEnv(in)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CleanSubprocessEnv =\n%#v\nwant:\n%#v", got, want)
	}
	if empty := CleanSubprocessEnv(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("CleanSubprocessEnv(nil) = %#v, want non-nil empty slice", empty)
	}
}

func TestSubprocessEnvStripsFDState(t *testing.T) {
	const fdKey = "A1B2C3D4_POSIX_FD_STATE"
	const keepKey = "TUNN_TEST_KEEP_ENV"
	t.Setenv(fdKey, "01020304")
	t.Setenv(keepKey, "present")

	env := SubprocessEnv()
	var sawKeep bool
	for _, entry := range env {
		k, v, _ := strings.Cut(entry, "=")
		if strings.EqualFold(k, fdKey) {
			t.Fatalf("SubprocessEnv leaked %q", entry)
		}
		if k == keepKey && v == "present" {
			sawKeep = true
		}
	}
	if !sawKeep {
		t.Fatalf("SubprocessEnv dropped unrelated %s", keepKey)
	}
}
