//go:build windows

package main

import (
	"golang.org/x/sys/windows/registry"
)

// inWindowsUserPath performs a strictly read-only check of HKCU\Environment\Path
// to report whether dir is present in the Windows User PATH without mutating
// the registry.
func inWindowsUserPath(dir string) bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	val, _, err := k.GetStringValue("Path")
	if err != nil {
		return false
	}
	return windowsUserPathContains(val, dir, func(s string) string {
		if exp, err := registry.ExpandString(s); err == nil {
			return exp
		}
		return s
	})
}
