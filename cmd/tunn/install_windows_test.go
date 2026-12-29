//go:build windows

package main

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// TestInWindowsUserPathIsReadOnly verifies that inWindowsUserPath inspects
// HKCU\Environment\Path strictly read-only without creating or mutating it.
func TestInWindowsUserPathIsReadOnly(t *testing.T) {
	readSnap := func() (exists bool, val string, kind uint32) {
		k, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE)
		if err != nil {
			return false, "", 0
		}
		defer k.Close()
		v, vt, err := k.GetStringValue("Path")
		if err != nil {
			return false, "", 0
		}
		return true, v, vt
	}

	beforeExists, beforeVal, beforeKind := readSnap()
	absentDir := filepath.Join(t.TempDir(), "never-in-user-path")
	if inWindowsUserPath(absentDir) {
		t.Fatalf("inWindowsUserPath(%q) = true, want false", absentDir)
	}
	afterExists, afterVal, afterKind := readSnap()
	if beforeExists != afterExists || beforeVal != afterVal || beforeKind != afterKind {
		t.Fatalf("inWindowsUserPath mutated HKCU\\Environment\\Path: before=(%v,%d,%q) after=(%v,%d,%q)",
			beforeExists, beforeKind, beforeVal, afterExists, afterKind, afterVal)
	}
}
