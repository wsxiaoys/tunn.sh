// Invite-code node joining: an admin mints a code in the TUI, a
// fresh machine joins with `connect --code`, the admin approves it in the
// dialog, and the machine comes up as an ordinary node.
package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	gossh "golang.org/x/crypto/ssh"
)

// inviteCodeRE finds the code the invite dialog shows, e.g. "K7QW2-9XM4T".
var inviteCodeRE = regexp.MustCompile(`connect --code ([0-9A-Z]{5}-[0-9A-Z]{5})`)

// adminTUI is an interactive `ssh tunnsrv` admin session driven over a pty,
// so the test can press keys exactly as an admin would. A local pty (not a
// pipe) gives ssh a terminal size, so the remote TUI renders.
type adminTUI struct {
	t   *testing.T
	pty *os.File
	out *syncBuf
}

func (m *mesh) openTUI(id string) *adminTUI {
	m.t.Helper()
	out := &syncBuf{}
	cmd := exec.Command("ssh", "-F", m.cfg[id], "-tt", host)
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 100, Rows: 40})
	if err != nil {
		m.t.Fatal(err)
	}
	go func() { _, _ = io.Copy(out, f) }()
	m.t.Cleanup(func() {
		f.Close()
		cmd.Process.Kill()
		cmd.Wait()
		if m.t.Failed() {
			m.t.Logf("tui log:\n%s", ansi.Strip(out.String()))
		}
	})
	t := &adminTUI{t: m.t, pty: f, out: out}
	t.wait("[1] nodes", 20*time.Second) // splash auto-advances into transition/dashboard
	// If the dashboard is still in phaseTransition, a benign key ("1", which is
	// a no-op on the already-active nodes tab in phaseMain) skips straight into
	// phaseMain in-order ahead of subsequent test key presses.
	t.send("1")
	return t
}

// wait blocks until the TUI's output contains sub (ANSI stripped).
func (t *adminTUI) wait(sub string, d time.Duration) {
	t.t.Helper()
	t.waitSince(0, sub, d)
}

// waitSince blocks until the TUI's output after byte offset off contains sub
// (ANSI stripped).
func (t *adminTUI) waitSince(off int, sub string, d time.Duration) {
	t.t.Helper()
	if strings.Contains(ansi.Strip(t.out.String()[off:]), sub) {
		return
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if strings.Contains(ansi.Strip(t.out.String()[off:]), sub) {
				return
			}
		case <-timer.C:
			if strings.Contains(ansi.Strip(t.out.String()[off:]), sub) {
				return
			}
			t.t.Fatalf("TUI never showed %q:\n%s", sub, ansi.Strip(t.out.String()[off:]))
		}
	}
}

func (t *adminTUI) send(keys string) {
	t.t.Helper()
	if _, err := t.pty.WriteString(keys); err != nil {
		t.t.Fatal(err)
	}
}

// invite mints a code (i on the nodes tab) and returns it grouped, as shown.
func (t *adminTUI) invite() string {
	t.t.Helper()
	t.send("i")
	t.wait("connect --code", 5*time.Second)
	if mm := inviteCodeRE.FindStringSubmatch(ansi.Strip(t.out.String())); mm != nil {
		return mm[1]
	}
	t.t.Fatalf("no invite code in:\n%s", ansi.Strip(t.out.String()))
	return ""
}

func keyFingerprint(t *testing.T, pub string) string {
	t.Helper()
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(pub))
	if err != nil {
		t.Fatal(err)
	}
	return gossh.FingerprintSHA256(pk)
}

// joinEnv returns the isolated environment for id running the bootstrapper
// with stock `ssh` (via home-<id>/bin/ssh on PATH) so `tunn connect` keeps
// default SSH mode and activates isolated <TUNN_DATA>/host_ed25519 identity.
func (m *mesh) joinEnv(id string) []string {
	stateDir := filepath.Join(m.dir, "cache-"+id)
	dataDir := filepath.Join(m.dir, "data-"+id)
	home := filepath.Join(m.dir, "home-"+id)
	return append(os.Environ(),
		"PATH="+filepath.Join(home, "bin")+":"+os.Getenv("PATH"),
		"TUNN_CACHE="+stateDir,
		"TUNN_STATE="+stateDir,
		"TUNN_DATA="+dataDir,
		"TUNN_CONFIG="+m.configDir(id),
		"HOME="+home)
}

// waitHostPub waits until `tunn connect` creates <TUNN_DATA>/host_ed25519
// for id and returns its OpenSSH authorized-key public line.
func (m *mesh) waitHostPub(t *testing.T, id string, d time.Duration) string {
	t.Helper()
	path := filepath.Join(m.dir, "data-"+id, "host_ed25519")
	read := func() (string, bool) {
		b, err := os.ReadFile(path)
		if err != nil || len(b) == 0 {
			return "", false
		}
		signer, err := gossh.ParsePrivateKey(b)
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(signer.PublicKey()))), true
	}
	if s, ok := read(); ok {
		return s
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if s, ok := read(); ok {
				return s
			}
		case <-timer.C:
			if s, ok := read(); ok {
				return s
			}
			t.Fatalf("host_ed25519 never appeared at %s", path)
		}
	}
}

// hasRoomDevice reports whether pub is present in room-test-room-01.json devices.
func (m *mesh) hasRoomDevice(t *testing.T, pub string) bool {
	t.Helper()
	f := strings.Fields(pub)
	key := f[0] + " " + f[1]
	b, err := os.ReadFile(filepath.Join(m.dir, "data", "room-test-room-01.json"))
	if err != nil {
		t.Fatal(err)
	}
	var room struct {
		Devices []struct {
			Key string `json:"key"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(b, &room); err != nil {
		t.Fatal(err)
	}
	for _, d := range room.Devices {
		if d.Key == key {
			return true
		}
	}
	return false
}

// join starts `ssh tunnsrv connect [--code <code>] --foreground | sh` as id
// and returns its log; it does not wait for the node to come up. An empty
// code omits `--code`.
func (m *mesh) join(id, code string) *syncBuf {
	m.t.Helper()
	log := &syncBuf{}
	m.logs[id] = log
	stateDir := filepath.Join(m.dir, "cache-"+id)
	dataDir := filepath.Join(m.dir, "data-"+id)
	seedPanelPort(m.t, dataDir)
	stopTail := tailDaemonLog(m.t, stateDir, log)
	args := "connect --foreground"
	if code != "" {
		args = fmt.Sprintf("connect --code %s --foreground", code)
	}
	cmd := exec.Command("sh", "-c", fmt.Sprintf("ssh -F %s %s %s | sh", m.cfg[id], host, args))
	cmd.Env = m.joinEnv(id)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitGrace
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		cmd.Wait()
		stopTail()
		if m.t.Failed() {
			m.t.Logf("%s log:\n%s", id, log)
		}
	})
	return log
}

// waitLog blocks until log contains sub.
func waitLog(t *testing.T, log *syncBuf, sub string, d time.Duration) {
	t.Helper()
	waitLogCount(t, log, sub, 1, d)
}

// waitLogCount blocks until log contains sub at least n times. It is the
// occurrence-aware form of waitLog, for an assertion that *one more* line
// appeared in a log the caller has already counted: waitLog's "contains" is
// satisfied by any earlier occurrence, so when a line is reused — the same
// revoked caller key, revoked in turn on each edge — that wait returns at
// once and the count then races whatever copies the log in (for an edge, the
// harness's reader of the process's stdout, on its own goroutine).
func waitLogCount(t *testing.T, log *syncBuf, sub string, n int, d time.Duration) {
	t.Helper()
	if strings.Count(log.String(), sub) >= n {
		return
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if strings.Count(log.String(), sub) >= n {
				return
			}
		case <-timer.C:
			if strings.Count(log.String(), sub) >= n {
				return
			}
			t.Fatalf("log never showed %q %d time(s):\n%s", sub, n, log)
		}
	}
}

// roomNode returns the room-file member for pub, read after the join
// renamed it from the machine's hostname.
func (m *mesh) roomNode(t *testing.T, pub string) member {
	t.Helper()
	f := strings.Fields(pub)
	key := f[0] + " " + f[1]
	var (
		found member
		lastB []byte
	)
	check := func() bool {
		b, err := os.ReadFile(filepath.Join(m.dir, "data", "room-test-room-01.json"))
		lastB = b
		if err != nil {
			return false
		}
		var room struct {
			Devices []struct {
				Name string `json:"name"`
				Key  string `json:"key"`
			} `json:"devices"`
			Nodes []struct {
				Name string `json:"name"`
				Key  string `json:"key"`
				Note string `json:"note,omitempty"`
			} `json:"nodes"`
		}
		if json.Unmarshal(b, &room) != nil {
			return false
		}
		for _, nd := range room.Nodes {
			if nd.Key == key {
				found = member{Name: nd.Name, Key: nd.Key, Note: nd.Note, Node: true}
				for _, d := range room.Devices {
					if d.Key == key {
						found.Device = true
						break
					}
				}
				return true
			}
		}
		return false
	}
	if check() {
		return found
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if check() {
				return found
			}
		case <-timer.C:
			if check() {
				return found
			}
			t.Fatalf("node %s never appeared in the room:\n%s", key, lastB)
		}
	}
}

// roomNodeName returns the name of the node with pub.
func (m *mesh) roomNodeName(t *testing.T, pub string) string {
	t.Helper()
	return m.roomNode(t, pub).Name
}

// An admin mints a code, a fresh machine joins with it and is approved: the
// machine connects as an ordinary node, and the code is spent.
func TestInviteApprove(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	tui := m.openTUI("admin")
	code := tui.invite()

	joinLog := m.join("stranger", code)
	hostPub := m.waitHostPub(t, "stranger", 10*time.Second)
	tui.wait(keyFingerprint(t, hostPub), 10*time.Second)
	tui.send("y")
	waitLog(t, joinLog, "✔", 30*time.Second)

	node := m.roomNode(t, hostPub)
	name := node.Name
	if r := m.run("admin", "ssh", "", "-J", host, name+".tunn", "echo invited"); strings.TrimSpace(r.stdout) != "invited" {
		t.Fatalf("invited node exec: %+v", r)
	}

	// Single use: a second fresh key with the spent code is refused.
	second := m.join("joiner", code)
	waitLog(t, second, "invalid, expired or already used", 20*time.Second)
}

// Regression test for "admin's own key gets the denial loop on `connect
// --code`": an existing device running `connect --code` enrolls its dedicated
// host_ed25519 key as a node while keeping its original device key in the room.
func TestInviteExistingDeviceBecomesNode(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	tui := m.openTUI("admin")
	code := tui.invite()

	joinLog := m.join("admin", code)
	hostPub := m.waitHostPub(t, "admin", 10*time.Second)
	tui.wait(keyFingerprint(t, hostPub), 10*time.Second)
	tui.send("y")
	waitLog(t, joinLog, "✔", 30*time.Second)

	node := m.roomNode(t, hostPub)
	if !node.Node || !m.hasRoomDevice(t, m.pub["admin"]) {
		t.Fatalf("host_ed25519 must join as a node while admin stays a device: %+v", node)
	}
}

// An ssh device of a room may enroll itself as a node with `connect` and no
// invite code (and no TUI dialog), enrolling its dedicated host_ed25519 key
// while keeping its device key in the room. A fresh unknown key without a code
// is still denied.
func TestInviteExistingDeviceBecomesNodeWithoutCode(t *testing.T) {
	t.Parallel()
	m := newMesh(t)

	joinLog := m.join("admin", "")
	waitLog(t, joinLog, "✔", 30*time.Second)

	hostPub := m.waitHostPub(t, "admin", 10*time.Second)
	node := m.roomNode(t, hostPub)
	if !node.Node || !m.hasRoomDevice(t, m.pub["admin"]) {
		t.Fatalf("host_ed25519 must join as a node while admin stays a device: %+v", node)
	}

	// A fresh unknown key without a code is still denied and never joins.
	denied := m.join("stranger", "")
	waitLog(t, denied, "not authorized as a node", 20*time.Second)
	if r := m.run("stranger", "ssh", "", host, "info"); r.code == 0 {
		t.Fatalf("an unknown key without a code must not be in the room: %+v", r)
	}
}

// Node invites do not need the browser relay: with the server started without
// --web-addr, an admin still mints a code, a fresh machine joins with it,
// is approved, and comes up as an ordinary node.
func TestInviteWithoutWeb(t *testing.T) {
	t.Parallel()
	m := newMeshNoWeb(t)
	tui := m.openTUI("admin")
	code := tui.invite()

	joinLog := m.join("stranger", code)
	hostPub := m.waitHostPub(t, "stranger", 10*time.Second)
	tui.wait(keyFingerprint(t, hostPub), 10*time.Second)
	tui.send("y")
	waitLog(t, joinLog, "✔", 30*time.Second)

	node := m.roomNode(t, hostPub)
	name := node.Name
	if r := m.run("admin", "ssh", "", "-J", host, name+".tunn", "echo invited"); strings.TrimSpace(r.stdout) != "invited" {
		t.Fatalf("invited node exec: %+v", r)
	}
}

// A denied machine is told so and never joins.
func TestInviteDeny(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	tui := m.openTUI("admin")
	code := tui.invite()

	joinLog := m.join("stranger", code)
	hostPub := m.waitHostPub(t, "stranger", 10*time.Second)
	tui.wait(keyFingerprint(t, hostPub), 10*time.Second)
	tui.send("n")
	waitLog(t, joinLog, "denied", 20*time.Second)

	if r := m.run("stranger", "ssh", "", host, "info"); r.code == 0 {
		t.Fatalf("a denied machine must not be in the room: %+v", r)
	}
}

// Closing the dialog cancels the invite; a machine still waiting is refused.
func TestInviteCancel(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	tui := m.openTUI("admin")
	code := tui.invite()
	off := len(tui.out.String())
	tui.send("\x1b") // esc: the dialog closes and the link is canceled
	tui.waitSince(off, "invite", 5*time.Second)

	joinLog := m.join("stranger", code)
	waitLog(t, joinLog, "invalid, expired or already used", 20*time.Second)
}

// An unknown code is refused without touching the room.
func TestInviteUnknownCode(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	cmd := exec.Command("sh", "-c",
		fmt.Sprintf("ssh -F %s %s connect --code ZZZZZ-ZZZZZ --foreground | sh", m.cfg["stranger"], host))
	cmd.Env = m.joinEnv("stranger")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "invalid, expired or already used") {
		t.Fatalf("unknown code: %v\n%s", err, out)
	}
}

// Only a device reaches the TUI, so only a device can mint a code.
func TestInviteNonDevice(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	r := m.run("gpu", "ssh", "", "-tt", host)
	if r.code == 0 || !strings.Contains(r.stderr, "not a device") {
		t.Fatalf("a node must not reach the invite dialog: %+v", r)
	}
}
