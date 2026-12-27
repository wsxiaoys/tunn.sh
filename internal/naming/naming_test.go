package naming

import (
	"strings"
	"testing"
)

func TestNormalizeName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"dev@Workstation-A.local":      "workstation-a",
		"Box-1.example.com":            "box-1",
		"laptop":                       "laptop",
		"":                             "",
		"me@my host":                   "my-host",
		"a__b--c":                      "a-b-c",
		"--x--":                        "x",
		"me@":                          "",
		"user@a@b.c":                   "b",
		"Ünïcode box":                  "n-code-box",
		strings.Repeat("ab", 20):       strings.Repeat("ab", 16),
		strings.Repeat("a", 31) + "-b": strings.Repeat("a", 31),
	} {
		if got := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
		if got := NormalizeName(in); got != "" && !ValidName(got) {
			t.Errorf("NormalizeName(%q) = %q is not a valid name", in, got)
		}
	}
}

// TestValidName pins the boundary the client-side host parser relies on:
// `<name>.tunn` is only a target when <name> is a single lowercase DNS label.
func TestValidName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"laptop":                true,
		"box-1":                 true,
		"a":                     true,
		"9lives":                true,
		strings.Repeat("a", 32): true,
		strings.Repeat("a", 33): false,
		"-box":                  false,
		"box-":                  false,
		"Box":                   false,
		"box.1":                 false,
		"box_1":                 false,
		"box+1":                 false,
		"tunn.sh+box":           false,
		"":                      false,
	} {
		if got := ValidName(name); got != want {
			t.Errorf("ValidName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestValidDNSLabel(t *testing.T) {
	t.Parallel()
	for label, want := range map[string]bool{
		"a":                                   true,
		"0":                                   true,
		"web":                                 true,
		"api-v2":                              true,
		strings.Repeat("a", MaxDNSLabelLen):   true,
		strings.Repeat("a", MaxDNSLabelLen+1): false,
		"":                                    false,
		"-":                                   false,
		"-web":                                false,
		"web-":                                false,
		"Web":                                 false,
		"web_1":                               false,
		"a.b":                                 false,
		"web app":                             false,
		"w\u00e9b":                            false,
	} {
		if got := ValidDNSLabel(label); got != want {
			t.Errorf("ValidDNSLabel(%q) = %v, want %v", label, got, want)
		}
	}
}
