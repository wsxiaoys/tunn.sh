//go:build !unix

package workspace

import (
	"errors"
	"os/exec"
)

const ptySupported = false

type ptyHandle interface{}

func customShell(string) *exec.Cmd { return nil }

func (s *shellSession) serveCmd(*exec.Cmd, bool) error {
	return errors.New("workspace: PTY muxer attach is only supported on Unix")
}

func ptySize(ptyHandle) (int, int, bool)                  { return 0, 0, false }
func resizePty(ptyHandle, uint32, uint32, uint32, uint32) {}
func (s *shellSession) signal(string)                     {}
func (s *shellSession) prepareChildHangupLocked() func() {
	return nil
}
func (s *shellSession) prepareChildTerminateLocked() func() {
	return nil
}
