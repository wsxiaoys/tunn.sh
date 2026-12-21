//go:build windows

package node

import "errors"

// defaultExecSelf is a placeholder on Windows where in-place exec(2) does not
// exist; full Windows self-upgrade restart wiring is handled in Phase 2.
func defaultExecSelf(argv0 string, argv []string, envv []string) error {
	return errors.New("in-place self-upgrade exec is not supported on Windows")
}
