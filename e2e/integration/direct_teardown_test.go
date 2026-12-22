package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"tunn.sh/internal/server"
)

// TestMeshTeardownLateWriter is the reproduction for this flake, kept as a
// regression test for the teardown guard in meshTempDir/sweepMeshDir.
//
// A direct-mesh run leaves processes behind that keep writing into the mesh's
// temp tree after the test body returns — most visibly the detached `tunn
// _sync` that `tunn dial` spawns once a punch succeeds, whose HOME is the
// caller HOME, so it writes $HOME/.local/state/tunn.sh/sync.lock and sync.stamp
// and $HOME/.cache/tunn.sh. On a loaded host that write happens to land between
// testing's TempDir RemoveAll walking a directory and its final rmdir, and the
// whole run reads red:
//
//	TempDir RemoveAll cleanup: unlinkat
//	  …/caller-<hash>/.local/state/tunn.sh: directory not empty
//
// with the test's own assertions already passed. This test reproduces exactly
// that: a real mesh, a real caller HOME, and a detached process that keeps
// re-creating the caller's state dir while the tree is being removed. The
// filler widens RemoveAll's walk so the race lands most runs instead of once in
// a blue moon under a loaded host.
//
// With the sweep guard in meshTempDir it passes; with that t.Cleanup removed it
// fails 8/10 (measured: "TempDir RemoveAll cleanup: unlinkat …: directory not
// empty"). The reuse assertions of TestSignalStreamReuse are untouched.
func TestMeshTeardownLateWriter(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})
	m.startNode()
	home := m.callerHome(dialProxy())
	state := filepath.Join(home, ".local", "state", "tunn.sh")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	filler := filepath.Join(m.dir, "filler")
	if err := os.MkdirAll(filler, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		f, err := os.Create(filepath.Join(filler, fmt.Sprintf("f%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	// A detached writer, the shape of the dial's background `tunn _sync`: it
	// recreates the state dir and writes into it, then stops (bounded, so the
	// teardown drain can settle).
	script := fmt.Sprintf(`i=0; while [ $i -lt 2000 ]; do mkdir -p %q 2>/dev/null; : > %q/f$i 2>/dev/null; i=$((i+1)); done`, state, state)
	cmd := exec.Command("sh", "-c", script)
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
}
