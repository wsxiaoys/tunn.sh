package dial

import (
	"runtime"
	"testing"
)

func TestApplyAndroidGSOGuard(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		initial   string
		present   bool
		wantSet   bool
		wantValue string
	}{
		{name: "unset", present: false, wantSet: true, wantValue: "true"},
		{name: "empty", initial: "", present: true, wantSet: true, wantValue: "true"},
		{name: "false", initial: "false", present: true, wantSet: true, wantValue: "true"},
		{name: "zero", initial: "0", present: true, wantSet: true, wantValue: "true"},
		{name: "invalid", initial: "bogus", present: true, wantSet: true, wantValue: "true"},
		{name: "already-true", initial: "true", present: true, wantSet: false, wantValue: "true"},
		{name: "already-one", initial: "1", present: true, wantSet: false, wantValue: "1"},
		{name: "already-upper-true", initial: "TRUE", present: true, wantSet: false, wantValue: "TRUE"},
		{name: "whitespace-padded-true", initial: " TRUE ", present: true, wantSet: true, wantValue: "true"},
		{name: "whitespace-padded-one", initial: " 1 ", present: true, wantSet: true, wantValue: "true"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{}
			if tc.present {
				env[quicGoDisableGSOEnv] = tc.initial
			}
			var setCalls int
			gotSet := applyAndroidGSOGuard(
				func(k string) (string, bool) {
					v, ok := env[k]
					return v, ok
				},
				func(k, v string) error {
					setCalls++
					env[k] = v
					return nil
				},
			)
			if gotSet != tc.wantSet {
				t.Fatalf("applyAndroidGSOGuard() = %v, want %v", gotSet, tc.wantSet)
			}
			if tc.wantSet && setCalls != 1 {
				t.Fatalf("setenv calls = %d, want 1", setCalls)
			}
			if !tc.wantSet && setCalls != 0 {
				t.Fatalf("setenv calls = %d, want 0", setCalls)
			}
			if got := env[quicGoDisableGSOEnv]; got != tc.wantValue {
				t.Fatalf("%s = %q, want %q", quicGoDisableGSOEnv, got, tc.wantValue)
			}
		})
	}
}

func TestPlatformDisableQUICGSOFlag(t *testing.T) {
	t.Parallel()
	want := runtime.GOOS == "android"
	if platformDisableQUICGSO != want {
		t.Fatalf("platformDisableQUICGSO = %v, want %v for GOOS=%s", platformDisableQUICGSO, want, runtime.GOOS)
	}
}
