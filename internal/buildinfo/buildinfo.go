// Package buildinfo formats the binary identification line reported by
// `tunn version` and `tunn.sh --version`.
package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

// Revision optionally overrides the VCS revision stamped by the Go toolchain.
// Set via -ldflags "-X tunn.sh/internal/buildinfo.Revision=<rev>" for builds
// run outside a git checkout (for example, source tarballs).
var Revision string

// Version is the release semver stamped into a tagged release build via
// -ldflags "-X tunn.sh/internal/buildinfo.Version=<semver>". Empty for
// untagged builds.
var Version string

// BuildTime is the release Unix timestamp (seconds, base 10) stamped into a
// release build via -ldflags "-X tunn.sh/internal/buildinfo.BuildTime=<unix_ts>".
// Empty for local / untagged builds.
var BuildTime string

// BuildTimestamp returns BuildTime parsed as a positive Unix timestamp in
// seconds, or 0 when BuildTime is empty, non-positive, or unparseable.
func BuildTimestamp() int64 {
	return parseBuildTimestamp(BuildTime)
}

func parseBuildTimestamp(s string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// shortRevLen matches the 12-character hex prefix used by Go pseudo-versions
// and elsewhere in the repo.
const shortRevLen = 12

// String returns "<name> <goos>/<goarch>" or, when build revision metadata is
// available, "<name> <goos>/<goarch> (<rev>[-dirty])".
func String(name string) string {
	bi, _ := debug.ReadBuildInfo()
	return format(name, runtime.GOOS, runtime.GOARCH, Revision, bi)
}

// Commit returns the short VCS revision (with "-dirty" when modified), honoring
// Revision when set, or "" when no revision metadata is available.
func Commit() string {
	bi, _ := debug.ReadBuildInfo()
	return revision(Revision, bi)
}

func format(name, goos, goarch, override string, bi *debug.BuildInfo) string {
	base := fmt.Sprintf("%s %s/%s", name, goos, goarch)
	rev := revision(override, bi)
	if rev == "" {
		return base
	}
	return fmt.Sprintf("%s (%s)", base, rev)
}

func revision(override string, bi *debug.BuildInfo) string {
	if s := shortRev(override); s != "" {
		return s
	}
	if bi == nil {
		return ""
	}
	var vcsRev string
	var dirty bool
	for _, setting := range bi.Settings {
		switch setting.Key {
		case "vcs.revision":
			vcsRev = setting.Value
		case "vcs.modified":
			dirty = setting.Value == "true"
		}
	}
	rev := shortRev(vcsRev)
	if rev == "" {
		return ""
	}
	if dirty {
		return rev + "-dirty"
	}
	return rev
}

func shortRev(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > shortRevLen && isHex(s) {
		return s[:shortRevLen]
	}
	return s
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}
