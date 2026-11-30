package dial

import (
	"context"
	"io"
	"os"
	"path/filepath"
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
	payload := "hello\nworld\n"
	ssh := exitFakeSSH(t, payload)
	cli := &sshCLI{sshCmd: []string{ssh}, relay: "relay", target: "tunn.sh+gpu", port: "22"}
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

	// Let the child exit and any background Wait run before we drain.
	time.Sleep(250 * time.Millisecond)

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
	payload := "diag\nbytes\n"
	ssh := exitFakeSSH(t, payload)
	cli := &sshCLI{sshCmd: []string{ssh}, relay: "relay", target: "tunn.sh+gpu", port: "22"}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ds, err := cli.DialDiag(ctx)
	if err != nil {
		t.Fatalf("DialDiag: %v", err)
	}
	defer ds.Close()

	time.Sleep(250 * time.Millisecond)

	got, err := drain(t, ds, 5*time.Second)
	if err != nil {
		t.Fatalf("read after child exit: %v", err)
	}
	if got != payload {
		t.Fatalf("read %q, want %q", got, payload)
	}
}
