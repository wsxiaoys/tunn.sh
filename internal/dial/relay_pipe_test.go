package dial

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// exitFakeSSH writes a stand-in ssh that prints payload to stdout and exits 0
// at once, regardless of its args. It models a short-lived `ssh -W` relay (or
// `ssh <relay> diag`) whose remote side closes the stream immediately — the
// shape that races the background reaper against the caller's drain.
func exitFakeSSH(t *testing.T, payload string) string {
	t.Helper()
	dir := t.TempDir()
	ssh := filepath.Join(dir, "ssh")
	body := "#!/bin/sh\nprintf '%s' " + shQuote(payload) + "\nexit 0\n"
	if err := os.WriteFile(ssh, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return ssh
}

// stderrFakeSSH writes a stand-in ssh that prints msg to stderr and exits 1 with
// no stdout — the shape of a refused `ssh -W` (an unknown/offline/denied target),
// whose only useful output is the server's own line.
func stderrFakeSSH(t *testing.T, msg string) string {
	t.Helper()
	dir := t.TempDir()
	ssh := filepath.Join(dir, "ssh")
	body := "#!/bin/sh\nprintf '%s\\n' " + shQuote(msg) + " >&2\nexit 1\n"
	if err := os.WriteFile(ssh, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return ssh
}

// drain bounds the read so a hang (a stream that never reaches EOF) fails the
// test instead of blocking the whole package run.
func drain(t *testing.T, r io.Reader, d time.Duration) (string, error) {
	t.Helper()
	type res struct {
		b   []byte
		err error
	}
	ch := make(chan res, 1)
	go func() {
		b, err := io.ReadAll(r)
		ch <- res{b, err}
	}()
	select {
	case r := <-ch:
		return string(r.b), r.err
	case <-time.After(d):
		t.Fatalf("timed out draining the stream after %s", d)
		return "", nil
	}
}

// TestDialRelaySurvivesEarlyChildExit pins the StdoutPipe + concurrent Wait
// race: the `ssh -W` child writes its bytes and exits before the caller
// drains, so a reaper that closes the read end (cmd.StdoutPipe's contract
// forbids calling Wait before all reads complete) surfaces as
// "read |0: file already closed" instead of the payload plus a clean EOF.
func TestDialRelaySurvivesEarlyChildExit(t *testing.T) {
	t.Parallel()
	payload := "hello\nworld\n"
	ssh := exitFakeSSH(t, payload)
	cli := &sshCLI{sshCmd: []string{ssh}, relay: "relay", target: "gpu.tunn", port: "22"}
	// A resume caller offers the stream without the banner peek, so DialRelay
	// returns at once and every byte is drained here — the exact window the
	// running client hits.
	cli.SetResumeFallback(true)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rw, err := cli.DialRelay(ctx)
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer rw.Close()

	// Wait deterministically for the child to exit and background Wait to finish.
	select {
	case <-rw.(*relayPipe).waited:
	case <-time.After(5 * time.Second):
		t.Fatal("child process did not exit")
	}

	got, err := drain(t, rw, 5*time.Second)
	if err != nil {
		t.Fatalf("read after child exit: %v", err)
	}
	if got != payload {
		t.Fatalf("read %q, want %q", got, payload)
	}
}

// TestDialDiagSurvivesEarlyChildExit is the same pin for the `ssh <relay> diag`
// session: the diag child exits before the caller reads, and the stream must
// still deliver every byte and a clean EOF.
func TestDialDiagSurvivesEarlyChildExit(t *testing.T) {
	t.Parallel()
	payload := "diag\nbytes\n"
	ssh := exitFakeSSH(t, payload)
	cli := &sshCLI{sshCmd: []string{ssh}, relay: "relay", target: "gpu.tunn", port: "22"}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ds, err := cli.DialDiag(ctx)
	if err != nil {
		t.Fatalf("DialDiag: %v", err)
	}
	defer ds.Close()

	select {
	case <-ds.(*diagProcess).waited:
	case <-time.After(5 * time.Second):
		t.Fatal("diag child process did not exit")
	}

	got, err := drain(t, ds, 5*time.Second)
	if err != nil {
		t.Fatalf("read after child exit: %v", err)
	}
	if got != payload {
		t.Fatalf("read %q, want %q", got, payload)
	}
}

// TestDialRelaySurfacesStderrOnReadinessEOF pins that a refused `ssh -W` — the
// child writes the relay's message to stderr and exits before its stdout ever
// speaks — surfaces that message instead of a bare io.EOF, race-free against the
// background reaper that copies stderr.
func TestDialRelaySurfacesStderrOnReadinessEOF(t *testing.T) {
	t.Parallel()
	msg := `tunn.sh: unknown node "gpu2" (did you mean "gpu-2"?)`
	ssh := stderrFakeSSH(t, msg)
	cli := &sshCLI{sshCmd: []string{ssh}, relay: "relay", target: "gpu2.tunn", port: "22"}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rw, err := cli.DialRelay(ctx)
	if err == nil {
		_ = rw.Close()
		t.Fatal("DialRelay returned nil error; want the relay's stderr message")
	}
	if err.Error() != msg {
		t.Fatalf("DialRelay error = %q, want the relay's stderr %q", err.Error(), msg)
	}
	if rw != nil {
		t.Fatal("DialRelay returned a stream alongside an error")
	}
}

func TestBaseArgsForOS(t *testing.T) {
	t.Parallel()
	cli := &sshCLI{relay: "tunn.sh:2222", proxyCmd: "tunn _ssh443 wss://tunn.sh"}

	unixArgs := strings.Join(cli.baseArgsFor("linux", true), " ")
	for _, want := range []string{
		"ControlMaster=auto",
		"ControlPath=",
		"ControlPersist=300",
		"BatchMode=yes",
		"ProxyCommand=tunn _ssh443 wss://tunn.sh",
		"-p 2222",
	} {
		if !strings.Contains(unixArgs, want) {
			t.Errorf("linux baseArgsFor missing %q: %s", want, unixArgs)
		}
	}

	winArgs := strings.Join(cli.baseArgsFor("windows", true), " ")
	for _, banned := range []string{"ControlMaster", "ControlPath", "ControlPersist"} {
		if strings.Contains(winArgs, banned) {
			t.Errorf("windows baseArgsFor must omit %q: %s", banned, winArgs)
		}
	}
	for _, want := range []string{
		"-T",
		"ConnectTimeout=5",
		"BatchMode=yes",
		"ProxyCommand=tunn _ssh443 wss://tunn.sh",
		"-p 2222",
	} {
		if !strings.Contains(winArgs, want) {
			t.Errorf("windows baseArgsFor missing %q: %s", want, winArgs)
		}
	}
}
