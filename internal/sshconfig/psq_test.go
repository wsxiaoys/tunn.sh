package sshconfig

import "testing"

func TestPSQEscapesUnicodeSmartSingleQuotes(t *testing.T) {
	t.Parallel()
	in := "a'\u2018\u2019\u201A\u201Bb"
	want := "'a''\u2018\u2018\u2019\u2019\u201A\u201A\u201B\u201Bb'"
	if got := psq(in); got != want {
		t.Fatalf("psq(%q) = %q, want %q", in, got, want)
	}
}
