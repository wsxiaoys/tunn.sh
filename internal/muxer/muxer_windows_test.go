//go:build windows

package muxer

import (
	"context"
	"testing"

	"golang.org/x/sys/windows"
)

func TestMuxerCommandHidesWindow(t *testing.T) {
	cmd := muxerCommand(context.Background(), `C:\work`, "herdr", "list")
	if cmd.Dir != `C:\work` {
		t.Errorf("Dir = %q, want %q", cmd.Dir, `C:\work`)
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("cmd.SysProcAttr is nil, want non-nil")
	}
	if cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Errorf("CreationFlags = %#x, want CREATE_NO_WINDOW (%#x) set", cmd.SysProcAttr.CreationFlags, windows.CREATE_NO_WINDOW)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
}
