//go:build unix

package main

import (
	"os"
	"path/filepath"

	"charm.land/lipgloss/v2"
)

// LoginShellName is the login shell's name ("zsh", "bash") displayed by
// `tunn connect` when no custom bare --shell is configured.
func LoginShellName() string {
	if sh := os.Getenv("SHELL"); sh != "" {
		if base := filepath.Base(sh); base != "" && base != "." && base != "/" {
			return base
		}
	}
	return "login shell"
}

var (
	pickTitle  = lipgloss.NewStyle().Bold(true)
	pickDim    = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	pickCursor = lipgloss.NewStyle().Foreground(lipgloss.Color("212")).Bold(true)
	pickSel    = lipgloss.NewStyle().Bold(true)
	pickWarn   = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
)
