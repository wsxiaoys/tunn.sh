package env

import "testing"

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
