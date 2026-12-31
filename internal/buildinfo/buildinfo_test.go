package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

func TestFormat(t *testing.T) {
	t.Parallel()

	const fullSHA = "0123456789abcdef0123456789abcdef01234567"

	cases := []struct {
		name     string
		bin      string
		goos     string
		goarch   string
		override string
		bi       *debug.BuildInfo
		want     string
	}{
		{
			name:   "nil_buildinfo",
			bin:    "tunn",
			goos:   "linux",
			goarch: "amd64",
			bi:     nil,
			want:   "tunn linux/amd64",
		},
		{
			name:   "empty_buildinfo",
			bin:    "tunn.sh",
			goos:   "linux",
			goarch: "arm64",
			bi:     &debug.BuildInfo{},
			want:   "tunn.sh linux/arm64",
		},
		{
			name:   "full_sha_clean_implicit",
			bin:    "tunn",
			goos:   "darwin",
			goarch: "arm64",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: fullSHA},
				},
			},
			want: "tunn darwin/arm64 (0123456789ab)",
		},
		{
			name:   "full_sha_modified_false",
			bin:    "tunn",
			goos:   "windows",
			goarch: "amd64",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: fullSHA},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			want: "tunn windows/amd64 (0123456789ab)",
		},
		{
			name:   "full_sha_modified_true",
			bin:    "tunn.sh",
			goos:   "linux",
			goarch: "amd64",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: fullSHA},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "tunn.sh linux/amd64 (0123456789ab-dirty)",
		},
		{
			name:   "short_sha_preserved",
			bin:    "tunn",
			goos:   "linux",
			goarch: "amd64",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "c977923"},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			want: "tunn linux/amd64 (c977923)",
		},
		{
			name:   "short_sha_dirty",
			bin:    "tunn",
			goos:   "linux",
			goarch: "amd64",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "c977923"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "tunn linux/amd64 (c977923-dirty)",
		},
		{
			name:   "modified_without_revision_ignored",
			bin:    "tunn",
			goos:   "linux",
			goarch: "amd64",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "tunn linux/amd64",
		},
		{
			name:     "ldflags_full_sha_overrides_buildinfo",
			bin:      "tunn",
			goos:     "linux",
			goarch:   "amd64",
			override: "fedcba9876543210fedcba9876543210fedcba98",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: fullSHA},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "tunn linux/amd64 (fedcba987654)",
		},
		{
			name:     "ldflags_short_rev",
			bin:      "tunn.sh",
			goos:     "linux",
			goarch:   "amd64",
			override: "deadbee",
			bi:       nil,
			want:     "tunn.sh linux/amd64 (deadbee)",
		},
		{
			name:     "ldflags_tag_not_truncated",
			bin:      "tunn",
			goos:     "linux",
			goarch:   "amd64",
			override: "v1.2.3-rc1-20260101",
			bi:       nil,
			want:     "tunn linux/amd64 (v1.2.3-rc1-20260101)",
		},
		{
			name:     "ldflags_whitespace_falls_back_to_buildinfo",
			bin:      "tunn",
			goos:     "linux",
			goarch:   "amd64",
			override: "   \t ",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: fullSHA},
				},
			},
			want: "tunn linux/amd64 (0123456789ab)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := format(tc.bin, tc.goos, tc.goarch, tc.override, tc.bi); got != tc.want {
				t.Errorf("format() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStringPrefix(t *testing.T) {
	t.Parallel()
	wantPrefix := fmt.Sprintf("tunn %s/%s", runtime.GOOS, runtime.GOARCH)
	got := String("tunn")
	if got != wantPrefix && !strings.HasPrefix(got, wantPrefix+" (") {
		t.Errorf("String(%q) = %q, want %q or %q...", "tunn", got, wantPrefix, wantPrefix+" (")
	}
}

func TestVersionAndCommit(t *testing.T) {
	origVersion := Version
	origRevision := Revision
	t.Cleanup(func() {
		Version = origVersion
		Revision = origRevision
	})

	Version = ""
	Revision = "0123456789abcdef0123456789abcdef01234567"
	before := String("tunn")

	Version = "v1.2.3"
	after := String("tunn")
	if after != before {
		t.Fatalf("setting Version changed String(): got %q, want %q", after, before)
	}
	if Version != "v1.2.3" {
		t.Fatalf("Version = %q, want v1.2.3", Version)
	}
	if got := Commit(); got != "0123456789ab" {
		t.Fatalf("Commit() = %q, want 0123456789ab", got)
	}
}

func TestBuildTimestamp(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int64
	}{
		{name: "empty", raw: "", want: 0},
		{name: "whitespace", raw: "   \t ", want: 0},
		{name: "valid", raw: "1767150000", want: 1767150000},
		{name: "trimmed", raw: "  1767150000\n", want: 1767150000},
		{name: "zero", raw: "0", want: 0},
		{name: "negative", raw: "-100", want: 0},
		{name: "non_numeric", raw: "2026-12-31T00:00:00Z", want: 0},
		{name: "overflow", raw: "99999999999999999999999999999", want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseBuildTimestamp(tc.raw); got != tc.want {
				t.Errorf("parseBuildTimestamp(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}

	orig := BuildTime
	t.Cleanup(func() { BuildTime = orig })

	BuildTime = ""
	if got := BuildTimestamp(); got != 0 {
		t.Fatalf("BuildTimestamp() with empty BuildTime = %d, want 0", got)
	}
	BuildTime = "1767150000"
	if got := BuildTimestamp(); got != 1767150000 {
		t.Fatalf("BuildTimestamp() = %d, want 1767150000", got)
	}
}
