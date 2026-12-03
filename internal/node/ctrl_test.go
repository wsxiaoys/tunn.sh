package node

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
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
	cl := newCtrlServer(t)
	if c, err := cl.Dial("tcp", "tunn.ctrl:80"); err == nil {
		c.Close()
		t.Fatal("tunn.ctrl:80 accepted; should be rejected as non-loopback")
	}
}

// tunn.ctrl:0 carries a plain shell's OSC 7501 agent status: the contract's
// worked example, end to end on a real PTY, and clear dropping it again.
func TestCtrlStateAgentStatus(t *testing.T) {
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
	type state struct {
		Status *AgentStatus `json:"status"`
		Muxer  string       `json:"muxer"`
		Tabs   []any        `json:"tabs"`
	}
	query := func() state {
		t.Helper()
		var got state
		if err := json.Unmarshal([]byte(cc.send(t, `{"op":"state"}`)), &got); err != nil {
			t.Fatalf("state reply not JSON: %v", err)
		}
		return got
	}

	// Before any report, there is no status at all.
	if got := query(); got.Status != nil {
		t.Fatalf("fresh shell status = %+v, want none", got.Status)
	}

	// The shell prints the escape the PRD pins. The marker is spelled so its
	// own echoed command line cannot satisfy the wait: the pty echoes input as
	// it arrives, so a literal marker would match before the escape's output
	// was ever produced.
	if _, err := io.WriteString(pw, "printf '\\033]7501;state=blocked:kind=permission:msg=QWxsb3cgZ2l0IHB1c2g/\\033\\\\'\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(pw, "printf '%s%s\\n' REP ORTED\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := readCtrlUntil(out, "REPORTED", 10*time.Second); err != nil {
		t.Fatalf("shell never printed the report: %v", err)
	}
	got := query()
	if got.Muxer != "" || len(got.Tabs) != 0 {
		t.Fatalf("plain shell state = %+v, want no muxer or tabs", got)
	}
	if got.Status == nil {
		t.Fatal("state had no status after an OSC 7501 report")
	}
	if *got.Status != (AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow git push?"}) {
		t.Fatalf("status = %+v", got.Status)
	}

	// state=clear takes it back to no status.
	if _, err := io.WriteString(pw, "printf '\\033]7501;state=clear\\033\\\\'\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(pw, "printf '%s%s\\n' CL EARED\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := readCtrlUntil(out, "CLEARED", 10*time.Second); err != nil {
		t.Fatalf("shell never printed the clear: %v", err)
	}
	if got := query(); got.Status != nil {
		t.Fatalf("status after clear = %+v, want none", got.Status)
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
