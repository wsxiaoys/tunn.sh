//go:build windows

package main

import (
	"os"
	"path/filepath"

	"tunn.sh/internal/prefs"
)

// ChooseSetup returns the initial preferences non-interactively on Windows so
// the device-only Windows build stays free of the TUI/Charm stack.
func ChooseSetup(initial prefs.Prefs, _ setupContext) (chosen prefs.Prefs, interactive bool, cancelled bool, err error) {
	return initial, false, false, nil
}

func claudeDirExists() bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(home, ".claude"))
	return err == nil && fi.IsDir()
}
