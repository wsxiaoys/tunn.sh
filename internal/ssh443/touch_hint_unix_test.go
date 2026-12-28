//go:build linux || darwin || freebsd || openbsd || netbsd

package ssh443

import (
	"testing"

	"github.com/creack/pty"
)

func TestIsTerminalWriterRealPTY(t *testing.T) {
	t.Parallel()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("pty.Open unavailable in this environment: %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()

	if !IsTerminalWriter(tty) {
		t.Fatal("IsTerminalWriter(pty slave) = false, want true")
	}
	if got := TouchHintWriter(tty); got != tty {
		t.Fatalf("TouchHintWriter(pty slave) = %v, want tty", got)
	}
}
