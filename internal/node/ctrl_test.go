package node

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/muxer/muxertest"
)

// ctrlClient speaks the JSON-lines control protocol over one direct-tcpip
// channel to tunn.ctrl:0, keeping a single buffered reader across requests.
type ctrlClient struct {
	c net.Conn
	r *bufio.Reader
}

func openCtrl(t *testing.T, cl *ssh.Client) *ctrlClient {
	t.Helper()
	c, err := cl.Dial("tcp", "tunn.ctrl:0")
	if err != nil {
		t.Fatalf("open tunn.ctrl:0: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return &ctrlClient{c: c, r: bufio.NewReader(c)}
}

func (cc *ctrlClient) send(t *testing.T, req string) string {
	t.Helper()
	if _, err := fmt.Fprintf(cc.c, "%s\n", req); err != nil {
		t.Fatalf("write %q: %v", req, err)
	}
	line, err := cc.r.ReadString('\n')
	if err != nil {
		t.Fatalf("read reply to %q: %v", req, err)
	}
	return strings.TrimSpace(line)
}

// newCtrlServer starts an inner server with one authorized key and dials it,
// returning the client connection.
func newCtrlServer(t *testing.T) *ssh.Client {
	t.Helper()
	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

// tunn.ctrl:0 opens and answers {"op":"state"} with the TermState object:
// the status sample always, and no folder / muxer / tabs until a shell is
// running.
func TestCtrlStateNoShell(t *testing.T) {
	t.Parallel()
	cc := openCtrl(t, newCtrlServer(t))
	reply := cc.send(t, `{"op":"state"}`)
	var st struct {
		Cwd   string `json:"cwd"`
		Stats *struct {
			CPU  *int `json:"cpu"`
			Mem  *int `json:"mem"`
			Disk *int `json:"disk"`
		} `json:"stats"`
		Muxer string `json:"muxer"`
		Tabs  []any  `json:"tabs"`
	}
	if err := json.Unmarshal([]byte(reply), &st); err != nil {
		t.Fatalf("state reply not JSON: %q: %v", reply, err)
	}
	if st.Stats == nil || st.Stats.CPU == nil || st.Stats.Mem == nil || st.Stats.Disk == nil {
		t.Fatalf("state reply missing stats: %q", reply)
	}
	for name, v := range map[string]int{"cpu": *st.Stats.CPU, "mem": *st.Stats.Mem, "disk": *st.Stats.Disk} {
		if v < -1 || v > 100 {
			t.Errorf("%s = %d, want -1..100", name, v)
		}
	}
	if st.Cwd != "" || st.Muxer != "" || len(st.Tabs) != 0 {
		t.Fatalf("state with no shell = %q, want no cwd, muxer or tabs", reply)
	}
}

// With an interactive PTY shell open on the same SSH connection, {"op":"state"}
// tracks it: the temp dir after the shell cds there.
func TestCtrlStateShell(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	cl := newCtrlServer(t)

	dir := t.TempDir()
	// macOS makes /var a symlink to /private/var; the node reports the
	// physical path (lsof / /proc), so compare against the resolved one.
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	pw, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	// cd into the temp dir and echo a marker once the shell has moved.
	if _, err := fmt.Fprintf(pw, "cd '%s'\n", dir); err != nil {
		t.Fatal(err)
	}
	// Spell the marker so its ECHOED command line cannot match: the tty echoes
	// input before the shell runs it, and the literal "MARKER:" in the command
	// would satisfy readCtrlUntil before cd had even taken effect. The echoed
	// form shows the split words / format string, the output the joined
	// "MARKER:<pwd>".
	if _, err := io.WriteString(pw, "printf 'MARK%s:%s\\n' ER \"$PWD\"\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := readCtrlUntil(out, "MARKER:", 10*time.Second); err != nil {
		t.Fatalf("shell never reached %s: %v", dir, err)
	}

	cc := openCtrl(t, cl)
	var got struct {
		Cwd string `json:"cwd"`
	}
	if err := json.Unmarshal([]byte(cc.send(t, `{"op":"state"}`)), &got); err != nil {
		t.Fatalf("state reply not JSON: %v", err)
	}
	if got.Cwd == "" {
		t.Fatal("state with an open shell had no cwd")
	}
	if got.Cwd != want {
		t.Fatalf("cwd = %q, want %q", got.Cwd, want)
	}
}

// A tab action with no shell to act on is refused, and the stream keeps
// working.
func TestCtrlTabNoShell(t *testing.T) {
	t.Parallel()
	cc := openCtrl(t, newCtrlServer(t))
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(cc.send(t, `{"op":"tab","action":"new"}`)), &got); err != nil {
		t.Fatalf("tab reply not JSON: %v", err)
	}
	if got.Error == "" {
		t.Fatal("a tab action with no shell was accepted")
	}
}

// A malformed request or unknown op is answered with an error and the stream
// keeps working; blank lines are ignored.
func TestCtrlBadRequests(t *testing.T) {
	t.Parallel()
	cc := openCtrl(t, newCtrlServer(t))
	if got := cc.send(t, `{"op":"nope"}`); got != `{"error":"unknown op"}` {
		t.Fatalf("unknown op reply = %q", got)
	}
	if got := cc.send(t, `not json`); got != `{"error":"bad request"}` {
		t.Fatalf("malformed reply = %q", got)
	}
	// A blank line is ignored: the next reply is the one we asked for.
	if _, err := io.WriteString(cc.c, "\n"); err != nil {
		t.Fatal(err)
	}
	var st struct {
		Stats *struct {
			CPU *int `json:"cpu"`
		} `json:"stats"`
	}
	if err := json.Unmarshal([]byte(cc.send(t, `{"op":"state"}`)), &st); err != nil {
		t.Fatalf("state after errors: %v", err)
	}
	if st.Stats == nil || st.Stats.CPU == nil {
		t.Fatal("state after errors missing cpu")
	}
}

// tunn.ctrl on a non-zero port is not loopback and stays rejected.
func TestCtrlNonZeroPortRejected(t *testing.T) {
	t.Parallel()
	cl := newCtrlServer(t)
	if c, err := cl.Dial("tcp", "tunn.ctrl:80"); err == nil {
		c.Close()
		t.Fatal("tunn.ctrl:80 accepted; should be rejected as non-loopback")
	}
}

// TestCtrlStatePlainShellHasNoAgentStatus pins the muxer-only boundary: on a
// plain shell (no muxer) the state carries no status and no harness, even
// after the shell prints the OSC 7501 report the contract used to surface.
func TestCtrlStatePlainShellHasNoAgentStatus(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	cl := newCtrlServer(t)

	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	pw, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}

	cc := openCtrl(t, cl)

	// The shell prints the OSC 7501 report the PRD pins. The marker is spelled
	// so its own echoed command line cannot satisfy the wait: the pty echoes
	// input as it arrives, so a literal marker would match before the escape's
	// output was ever produced.
	report := "\x1b]7501;" + "state=blocked:kind=permission:msg=QWxsb3cgZ2l0IHB1c2g/" + "\x1b\\"
	if _, err := io.WriteString(pw, "printf '%s' '"+report+"'\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(pw, "printf '%s%s\\n' REP ORTED\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := readCtrlUntil(out, "REPORTED", 10*time.Second); err != nil {
		t.Fatalf("shell never printed the report: %v", err)
	}

	reply := cc.send(t, `{"op":"state"}`)
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(reply), &got); err != nil {
		t.Fatalf("state reply not JSON: %v", err)
	}
	for _, key := range []string{"status", "muxer", "tabs"} {
		if _, ok := got[key]; ok {
			t.Errorf("a plain shell reported %q: %s", key, reply)
		}
	}
	if _, ok := got["stats"]; !ok {
		t.Errorf("state = %s, want stats", reply)
	}
}

// readCtrlUntil reads r line by line until a line contains marker, returning the
// output read so far; it fails the wait after timeout so a stuck shell cannot
// hang the test.
func readCtrlUntil(r io.Reader, marker string, timeout time.Duration) (string, error) {
	type result struct {
		out string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		sc := bufio.NewScanner(r)
		var sb strings.Builder
		for sc.Scan() {
			line := sc.Text()
			sb.WriteString(line + "\n")
			if strings.Contains(line, marker) {
				ch <- result{sb.String(), nil}
				return
			}
		}
		ch <- result{sb.String(), sc.Err()}
	}()
	select {
	case res := <-ch:
		return res.out, res.err
	case <-time.After(timeout):
		return "", fmt.Errorf("timeout waiting for %q", marker)
	}
}

type fakeFocusStream struct {
	*fakeProtoStream
	focusCount int
	blurCount  int
}

func (f *fakeFocusStream) Focus() error {
	f.mu.Lock()
	f.focusCount++
	f.mu.Unlock()
	return nil
}

func (f *fakeFocusStream) Blur() error {
	f.mu.Lock()
	f.blurCount++
	f.mu.Unlock()
	return nil
}

// TestCtrlFocusAndBlur verifies {"op":"focus"} and {"op":"blur"} return {} as a
// no-op when no shell or protoFocuser is active, and invoke Focus/Blur when a
// protoFocuser stream is active.
func TestCtrlFocusAndBlur(t *testing.T) {
	t.Parallel()
	// No shell: both ops return {} cleanly.
	cc := openCtrl(t, newCtrlServer(t))
	if got := cc.send(t, `{"op":"focus"}`); got != `{}` {
		t.Fatalf("focus with no shell = %q, want {}", got)
	}
	if got := cc.send(t, `{"op":"blur"}`); got != `{}` {
		t.Fatalf("blur with no shell = %q, want {}", got)
	}

	// Active protoFocuser stream wired through connState -> serveCtrl.
	st := &fakeFocusStream{fakeProtoStream: newFakeProtoStream("block:1")}
	defer st.Close()
	sess := &session{proto: st}
	cs := &connState{}
	cs.setShell(sess)

	c1, c2 := net.Pipe()
	defer c1.Close()
	go serveCtrl(c2, cs)

	client := &ctrlClient{c: c1, r: bufio.NewReader(c1)}
	if got := client.send(t, `{"op":"focus"}`); got != `{}` {
		t.Fatalf("focus reply = %q, want {}", got)
	}
	if got := client.send(t, `{"op":"blur"}`); got != `{}` {
		t.Fatalf("blur reply = %q, want {}", got)
	}
	st.mu.Lock()
	fc, bc := st.focusCount, st.blurCount
	st.mu.Unlock()
	if fc != 1 || bc != 1 {
		t.Fatalf("focus/blur counts = (%d, %d), want (1, 1)", fc, bc)
	}
}

type blockingContextFocusStream struct {
	*fakeProtoStream
}

func (b *blockingContextFocusStream) Focus() error { return nil }
func (b *blockingContextFocusStream) Blur() error  { return nil }

func (b *blockingContextFocusStream) FocusContext(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (b *blockingContextFocusStream) BlurContext(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestCtrlFocusAndBlurTimeout verifies that a hung muxer Focus/Blur RPC is
// bounded by ctrlFocusTimeout so serveCtrl answers promptly and stays usable.
func TestCtrlFocusAndBlurTimeout(t *testing.T) {
	origTimeout := ctrlFocusTimeout
	ctrlFocusTimeout = 50 * time.Millisecond
	t.Cleanup(func() { ctrlFocusTimeout = origTimeout })

	st := &blockingContextFocusStream{fakeProtoStream: newFakeProtoStream("block:1")}
	defer st.Close()
	sess := &session{srv: newInnerServer(hostKey(t), ""), proto: st}
	cs := &connState{}
	cs.setShell(sess)

	c1, c2 := net.Pipe()
	defer c1.Close()
	go serveCtrl(c2, cs)

	client := &ctrlClient{c: c1, r: bufio.NewReader(c1)}

	t0 := time.Now()
	focusReply := client.send(t, `{"op":"focus"}`)
	if elapsed := time.Since(t0); elapsed > time.Second {
		t.Fatalf("focus blocked for %v, want ~%v", elapsed, ctrlFocusTimeout)
	}
	if !strings.Contains(focusReply, `"error":"context deadline exceeded"`) {
		t.Fatalf("focus reply = %q, want context deadline exceeded error", focusReply)
	}

	t0 = time.Now()
	blurReply := client.send(t, `{"op":"blur"}`)
	if elapsed := time.Since(t0); elapsed > time.Second {
		t.Fatalf("blur blocked for %v, want ~%v", elapsed, ctrlFocusTimeout)
	}
	if !strings.Contains(blurReply, `"error":"context deadline exceeded"`) {
		t.Fatalf("blur reply = %q, want context deadline exceeded error", blurReply)
	}

	// Control stream remains healthy after timed-out focus/blur ops.
	stateReply := client.send(t, `{"op":"state"}`)
	if !strings.Contains(stateReply, `"stats"`) {
		t.Fatalf("state after focus/blur timeout = %q, want stats", stateReply)
	}
}

// TestSessionStateRetainsTabsOnTransientError verifies that session.state()
// preserves the last good tab list when muxerTabs returns a transient error
// (avoiding a 0-tab flash), and clears it when muxerTabs succeeds with 0 tabs.
func TestSessionStateRetainsTabsOnTransientError(t *testing.T) {
	fs := muxertest.NewFakeRexServer(t)
	t.Cleanup(muxer.Close)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:1", Label: "one"},
			{BlockID: "block:2", Label: "two"},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	srv := newInnerServer(hostKey(t), "rex attach")
	sess := &session{srv: srv, selectedUnit: "block:1"}

	st1 := sess.state()
	if st1.Muxer != "rex" || len(st1.Tabs) != 2 {
		t.Fatalf("initial state = (%q, %d tabs), want (rex, 2)", st1.Muxer, len(st1.Tabs))
	}

	// Point REX_SERVER at a nonexistent socket to simulate a transient error.
	withEnviron(t, []string{"REX_SERVER=unix://" + filepath.Join(t.TempDir(), "down.sock")})
	sess.mu.Lock()
	sess.selectedUnit = "block:2"
	sess.mu.Unlock()
	stTransient := sess.state()
	if stTransient.Muxer != "rex" || len(stTransient.Tabs) != 2 {
		t.Fatalf("state on transient error = (%q, %d tabs), want cached 2 tabs", stTransient.Muxer, len(stTransient.Tabs))
	}
	if !stTransient.Tabs[1].Active || stTransient.Tabs[0].Active {
		t.Errorf("cached tabs Active did not reflect selectedUnit=block:2: %+v", stTransient.Tabs)
	}

	// When the server legitimately reports 0 blocks (err == nil), tabs clear to 0.
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})
	if _, err := muxer.DoTabAction(context.Background(), muxer.Query{Shell: "rex attach", Unit: "block:1"}, muxer.TabRequest{Action: "close", ID: "block:1"}); err != nil {
		t.Fatalf("CloseTab 1: %v", err)
	}
	if _, err := muxer.DoTabAction(context.Background(), muxer.Query{Shell: "rex attach", Unit: "block:2"}, muxer.TabRequest{Action: "close", ID: "block:2"}); err != nil {
		t.Fatalf("CloseTab 2: %v", err)
	}
	stEmpty := sess.state()
	if stEmpty.Muxer != "rex" || len(stEmpty.Tabs) != 0 {
		t.Fatalf("state after closing all blocks = (%q, %d tabs), want (rex, 0)", stEmpty.Muxer, len(stEmpty.Tabs))
	}
}

type fakeCtrlProvider struct {
	reqs []tabRequest
}

func (f *fakeCtrlProvider) state() TermState {
	return TermState{Muxer: "herdr"}
}

func (f *fakeCtrlProvider) tabAction(req tabRequest) error {
	f.reqs = append(f.reqs, req)
	return nil
}

// TestCtrlTabCwdAndHarness verifies serveCtrl unmarshals cwd and harness on
// {"op":"tab","action":"new",...}.
func TestCtrlTabCwdAndHarness(t *testing.T) {
	t.Parallel()
	p := &fakeCtrlProvider{}
	c1, c2 := net.Pipe()
	defer c1.Close()
	go serveCtrl(c2, p)

	client := &ctrlClient{c: c1, r: bufio.NewReader(c1)}
	reply := client.send(t, `{"op":"tab","action":"new","cwd":"/work/repo","harness":"claude"}`)
	var st TermState
	if err := json.Unmarshal([]byte(reply), &st); err != nil {
		t.Fatalf("reply not JSON: %q: %v", reply, err)
	}
	if st.Muxer != "herdr" {
		t.Fatalf("state muxer = %q, want herdr", st.Muxer)
	}

	reply2 := client.send(t, `{"op":"tab","action":"new","cwd":"/work/other"}`)
	if err := json.Unmarshal([]byte(reply2), &st); err != nil {
		t.Fatalf("reply2 not JSON: %q: %v", reply2, err)
	}

	if len(p.reqs) != 2 {
		t.Fatalf("reqs = %+v, want 2", p.reqs)
	}
	want0 := tabRequest{Action: "new", Cwd: "/work/repo", Harness: "claude"}
	if p.reqs[0] != want0 {
		t.Errorf("reqs[0] = %+v, want %+v", p.reqs[0], want0)
	}
	want1 := tabRequest{Action: "new", Cwd: "/work/other"}
	if p.reqs[1] != want1 {
		t.Errorf("reqs[1] = %+v, want %+v", p.reqs[1], want1)
	}
}

// TestCtrlTabPromptForwardsJSON verifies serveCtrl unmarshals "prompt" alongside
// cwd/harness on tab requests and rejects prompts without a harness.
func TestCtrlTabPromptForwardsJSON(t *testing.T) {
	t.Parallel()
	p := &fakeCtrlProvider{}
	c1, c2 := net.Pipe()
	defer c1.Close()
	go serveCtrl(c2, p)

	client := &ctrlClient{c: c1, r: bufio.NewReader(c1)}
	reply := client.send(t, `{"op":"tab","action":"new","cwd":"/tmp/work","harness":"claude","prompt":"fix the tests\nplease"}`)
	if !strings.Contains(reply, `"muxer":"herdr"`) {
		t.Fatalf("unexpected reply: %q", reply)
	}
	want := tabRequest{
		Action:  "new",
		Cwd:     "/tmp/work",
		Harness: "claude",
		Prompt:  "fix the tests\nplease",
	}
	if len(p.reqs) != 1 || p.reqs[0] != want {
		t.Fatalf("forwarded = %+v, want [%+v]", p.reqs, want)
	}

	// End-to-end through connState -> session -> muxerTabAction rejects prompt without harness.
	srv := newInnerServer(hostKey(t), "zellij attach -c tunn")
	sess := &session{srv: srv}
	cs := &connState{}
	cs.setShell(sess)

	p1, p2 := net.Pipe()
	defer p1.Close()
	go serveCtrl(p2, cs)

	c2Client := &ctrlClient{c: p1, r: bufio.NewReader(p1)}
	errReply := c2Client.send(t, `{"op":"tab","action":"new","prompt":"no harness"}`)
	if !strings.Contains(errReply, `"error":"prompt requires a coding agent harness"`) {
		t.Fatalf("prompt without harness reply = %q, want error", errReply)
	}
}

func TestCtrlReleaseSizeAndStateGeometry(t *testing.T) {
	t.Parallel()
	// No shell: release_size returns {} cleanly.
	cc := openCtrl(t, newCtrlServer(t))
	if got := cc.send(t, `{"op":"release_size"}`); got != `{}` {
		t.Fatalf("release_size with no shell = %q, want {}", got)
	}

	// Active stream implementing ProtoSizeReleaser + ProtoSizer.
	st := &keepSizeFakeStream{
		fakeProtoStream: newFakeProtoStream("block:1"),
		curCols:         180,
		curRows:         48,
	}
	defer st.Close()
	sess := &session{srv: newInnerServer(hostKey(t), ""), proto: st}
	cs := &connState{}
	cs.setShell(sess)

	c1, c2 := net.Pipe()
	defer c1.Close()
	go serveCtrl(c2, cs)

	client := &ctrlClient{c: c1, r: bufio.NewReader(c1)}
	if got := client.send(t, `{"op":"release_size"}`); got != `{}` {
		t.Fatalf("release_size reply = %q, want {}", got)
	}
	sess.mu.Lock()
	ks := sess.keepSize
	sess.mu.Unlock()
	if !ks {
		t.Fatal("session.keepSize not set after ctrl release_size")
	}
	st.sMu.Lock()
	rc := st.releaseCount
	st.sMu.Unlock()
	if rc != 1 {
		t.Fatalf("ReleaseSize count = %d, want 1", rc)
	}

	stateReply := client.send(t, `{"op":"state"}`)
	var got TermState
	if err := json.Unmarshal([]byte(stateReply), &got); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	if got.Cols != 180 || got.Rows != 48 {
		t.Fatalf("ctrl state cols/rows = %dx%d, want 180x48 (raw=%s)", got.Cols, got.Rows, stateReply)
	}
}
