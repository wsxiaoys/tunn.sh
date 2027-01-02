package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

// Optional build-time overrides injected via -ldflags.
var (
	buildVersion  = ""
	buildRevision = ""
)

func versionString() string {
	rev := strings.TrimSpace(buildRevision)
	dirty := false
	if rev == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				switch s.Key {
				case "vcs.revision":
					rev = s.Value
				case "vcs.modified":
					dirty = s.Value == "true"
				}
			}
		}
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	base := fmt.Sprintf("tunn-app %s/%s", runtime.GOOS, runtime.GOARCH)
	if rev == "" {
		return base
	}
	if dirty {
		rev += "-dirty"
	}
	return fmt.Sprintf("%s (%s)", base, rev)
}
