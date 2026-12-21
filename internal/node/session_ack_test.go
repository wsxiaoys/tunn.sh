//go:build unix

package node

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// gateConn holds every write the node makes toward the caller until the test
// releases it. It stands in for a loaded host, where the serving goroutine is
// descheduled between launching a command and acknowledging its start request:
// the acknowledgement then arrives after the command has already exited and
// closed the session channel.
type gateConn struct {
	net.Conn
	mu     sync.Mutex
	opened chan struct{}
}

func newGateConn(c net.Conn) *gateConn {
	g := &gateConn{Conn: c, opened: make(chan struct{})}
	close(g.opened) // starts open: the handshake has to get through
	return g
}

func (g *gateConn) Write(p []byte) (int, error) {
	g.mu.Lock()
	gate := g.opened
	g.mu.Unlock()
	<-gate
	return g.Conn.Write(p)
}

// hold delays every later write; release lets them through again.
func (g *gateConn) hold() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.opened: // open: swap in a closed gate
		g.opened = make(chan struct{})
	default:
	}
}

func (g *gateConn) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.opened:
	default:
		close(g.opened)
	}
}

// TestSessionAcksStartBeforeLaunch pins the order session.serve must keep: a
// start request is acknowledged before the command it starts is launched.
//
// The command runs in its own process, so a command launched first and exiting
// at once can send its exit status and close the session channel ahead of the
// acknowledgement. The caller is still inside ssh.Session.Start waiting for
// that acknowledgement, and x/crypto/ssh then hands it the channel close as a
// bare io.EOF — no output, no exit status (see the comment on session.serve).
// Under load the descheduled serving goroutine loses that race every so often;
// here it loses it every time instead of sometimes.
//
// The caller reads nothing while the gate is held, so the node cannot deliver
// the acknowledgement in that window: a launch there is a hard failure rather
// than a matter of scheduling luck.
func TestSessionAcksStartBeforeLaunch(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "launched")
	shell := filepath.Join(dir, "stub-shell")
	// A stand-in shell that records its own start before answering `echo hi`
	// the way /bin/sh would.
	script := "#!/bin/sh\necho launched >'" + marker + "'\necho hi\nexit 0\n"
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)

	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	// A listener rather than net.Pipe: both ends of an SSH connection write
	// their version banner before reading, which deadlocks an unbuffered pipe.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	nodeSide := make(chan *gateConn, 1)
	go func() {
		a, err := l.Accept()
		if err != nil {
			return
		}
		g := newGateConn(a)
		nodeSide <- g
		srv.serveConn(g)
	}()

	caller, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { caller.Close() })

	sc, chans, reqs, err := ssh.NewClientConn(caller, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	t.Cleanup(func() { cl.Close() })

	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	gated := <-nodeSide

	gated.hold()
	done := make(chan error, 1)
	go func() {
		out, err := sess.Output("echo hi")
		if err == nil && string(out) != "hi\n" {
			err = fmt.Errorf("output %q, want %q", out, "hi\n")
		}
		done <- err
	}()

	// Hold the acknowledgement for long enough that a launch would have shown
	// up: forking and exec'ing the stub shell takes single-digit milliseconds.
	// A command started in this window is one that could have closed the
	// channel before its acknowledgement, which is the bare EOF this guards.
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	for doneWait := false; !doneWait; {
		if _, err := os.Stat(marker); err == nil {
			gated.release()
			t.Fatal("the command was launched before its start request was acknowledged: " +
				"a command that exits at once can then close the session channel ahead of the " +
				"acknowledgement, and the caller reads a bare EOF instead of its output")
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			doneWait = true
		}
	}

	gated.release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exec after the acknowledgement was released: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("exec never returned after the acknowledgement was released")
	}
}
