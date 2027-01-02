//go:build windows

package muxer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

func TestDirWindowsPaths(t *testing.T) {
	home := t.TempDir()
	sub := filepath.Join(home, "Projects", "api")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)

	sftpSub := "/" + strings.ReplaceAll(sub, "\\", "/")
	if got := dir(sftpSub); !strings.EqualFold(got, sub) {
		t.Errorf("dir(%q) = %q, want %q", sftpSub, got, sub)
	}
	if got := dir(strings.ReplaceAll(sub, "\\", "/")); !strings.EqualFold(got, sub) {
		t.Errorf("dir(forward-slash) = %q, want %q", got, sub)
	}
	if got := dir(tildePath(sub, home)); !strings.EqualFold(got, sub) {
		t.Errorf("dir(tildePath) = %q, want %q", got, sub)
	}
	if got := dir("~/Projects/api"); !strings.EqualFold(got, sub) {
		t.Errorf("dir(~/Projects/api) = %q, want %q", got, sub)
	}
	if got := dir(`~\Projects\api`); !strings.EqualFold(got, sub) {
		t.Errorf("dir(~\\Projects\\api) = %q, want %q", got, sub)
	}
	if got := dir("/tmp"); got != "" {
		t.Errorf("dir(/tmp) = %q, want empty", got)
	}
	if got := dir(`\\server\share`); got != "" {
		t.Errorf("dir(UNC) = %q, want empty", got)
	}
	if got := dir(`\\?\C:\Windows`); got != "" {
		t.Errorf("dir(device) = %q, want empty", got)
	}
	if got := dir(`\??\C:\Windows`); got != "" {
		t.Errorf("dir(nt-device) = %q, want empty", got)
	}
	if vol := filepath.VolumeName(home); len(vol) == 2 && vol[1] == ':' {
		wantRoot := strings.ToUpper(vol) + `\`
		for _, raw := range []string{vol, vol + "/", vol + `\`, "/" + vol, "/" + vol + "/"} {
			if got := dir(raw); !strings.EqualFold(got, wantRoot) {
				t.Errorf("dir(%q) = %q, want %q", raw, got, wantRoot)
			}
		}
	}
}

func TestMuxerDaemonCommandBreakaway(t *testing.T) {
	cmd := muxerDaemonCommand(context.Background(), `C:\work`, "hc", true, "server", "start")
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil")
	}
	want := uint32(windows.CREATE_BREAKAWAY_FROM_JOB | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)
	if cmd.SysProcAttr.CreationFlags != want {
		t.Errorf("CreationFlags = %#x, want %#x", cmd.SysProcAttr.CreationFlags, want)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}

	fallback := muxerDaemonCommand(context.Background(), `C:\work`, "hc", false, "server", "start")
	wantFallback := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)
	if fallback.SysProcAttr.CreationFlags != wantFallback {
		t.Errorf("fallback CreationFlags = %#x, want %#x", fallback.SysProcAttr.CreationFlags, wantFallback)
	}
}
