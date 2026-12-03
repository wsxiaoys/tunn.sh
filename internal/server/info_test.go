package server

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/store"
)

func TestWriteInfo(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tinybox := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true, Reachable: true}}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tinybox, mac}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", Shell: "herdr"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin (1/2 online)

mac       offline

tinybox   linux/amd64      ssh tunn.sh+tinybox
`
	if b.String() != want {
		t.Errorf("admin info:\n%s\nwant:\n%s", b.String(), want)
	}

	// A node sees only what it can reach; the header still counts that
	// reachable set (mac is offline, so 0 of 1 online).
	b.Reset()
	s.writeInfo(&b, room, tinybox, online)
	want = `room hazy-gecko-59 · you are tinybox · nodes you can reach (0/1 online)

mac   offline
`
	if b.String() != want {
		t.Errorf("node info:\n%q\nwant:\n%q", b.String(), want)
	}

	// No reachable node: the header keeps its old shape, with no (0/0 online).
	b.Reset()
	s.writeInfo(&b, room, mac, online)
	want = "room hazy-gecko-59 · you are mac · nodes you can reach\n\n" +
		"none: a device in the room can make nodes reachable by other nodes\n"
	if b.String() != want {
		t.Errorf("unreachable info:\n%q", b.String())
	}
}

// The node note is an extra column: online rows show platform + note
// + command, offline rows show offline + note.
func TestWriteInfoNotes(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	gpu := store.Member{Name: "gpu-1", Key: "g", Access: store.Access{Node: true, Reachable: true}, Note: "gpu: training"}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true, Reachable: true}, Note: "laptop: light work"}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, gpu, mac}}
	online := []mesh.NodeInfo{{Name: "gpu-1", Key: "g", Platform: "linux/amd64"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin (1/2 online)

gpu-1   linux/amd64   gpu: training   ssh tunn.sh+gpu-1

mac     offline       laptop: light work
`
	if b.String() != want {
		t.Errorf("notes info:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A note longer than the inline column moves onto its own wrapped line, so
// the ssh command keeps its place on the node's line.
func TestWriteInfoLongNoteWraps(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true, Reachable: true},
		Note: "this is a remote computer california mostly used as a test box"}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tiny}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin (1/1 online)

tinybox   linux/amd64   ssh tunn.sh+tinybox
  this is a remote computer california mostly used as a test box
`
	if b.String() != want {
		t.Errorf("long note info:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A note up to store.MaxNote (240) is shown in full, wrapped under its node.
func TestWriteInfoMaxLengthNote(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	note := strings.Repeat("x", store.MaxNote)
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true, Reachable: true}, Note: note}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tiny}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	var got []string
	for _, l := range strings.Split(b.String(), "\n") {
		if strings.HasPrefix(l, "  ") {
			got = append(got, l[2:])
		}
	}
	if joined := strings.Join(got, ""); joined != note {
		t.Errorf("full note not shown (%d/%d runes):\n%s", len([]rune(joined)), store.MaxNote, b.String())
	}
}

// fakeSession is an ssh.Session that only captures stdout and stderr. The
// remaining methods are promoted from the embedded (nil) interface and never
// called.
type fakeSession struct {
	ssh.Session
	out bytes.Buffer
	err bytes.Buffer
}

func (f *fakeSession) Write(p []byte) (int, error) { return f.out.Write(p) }
func (f *fakeSession) Stderr() io.ReadWriter       { return &f.err }

// cmdSSHConfig serves the dial block by default (a ProxyCommand that runs the
// tunn dial agent), the ProxyJump block with --dial=false, and rejects an
// unknown flag or a stray argument with a usage error on exit 2.
func TestCmdSSHConfig(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	fake := &fakeSession{}
	if code := s.cmdSSHConfig(fake, nil); code != 0 {
		t.Fatalf("cmdSSHConfig = %d, want 0", code)
	}
	got := fake.out.String()
	for _, want := range []string{
		sshconfig.BlockStart,
		"Host tunn.sh+*",
		"  ProxyCommand sh -c ",
		"dial --relay tunn.sh",
		"ssh-config | sh",
		`link=${HOME:-}/.local/bin/tunn`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("default ssh-config snippet missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "IdentityFile") {
		t.Errorf("a non-node installer must not pin an identity:\n%s", got)
	}
	// The served installer is POSIX sh.
	if out, err := exec.Command("sh", "-n", "-c", got).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s\n%s", err, out, got)
	}

	// --dial and --dial=true are the default: the dial block.
	for _, args := range [][]string{{"--dial"}, {"--dial=true"}} {
		dial := &fakeSession{}
		if code := s.cmdSSHConfig(dial, args); code != 0 {
			t.Fatalf("%v cmdSSHConfig = %d, want 0", args, code)
		}
		if !strings.Contains(dial.out.String(), "ProxyCommand sh -c ") {
			t.Errorf("%v did not emit the dial snippet:\n%s", args, dial.out.String())
		}
	}

	// --dial=false: the ProxyJump block.
	plain := &fakeSession{}
	if code := s.cmdSSHConfig(plain, []string{"--dial=false"}); code != 0 {
		t.Fatalf("--dial=false cmdSSHConfig = %d, want 0", code)
	}
	if !strings.Contains(plain.out.String(), "  ProxyJump tunn.sh") {
		t.Errorf("--dial=false snippet missing the ProxyJump:\n%s", plain.out.String())
	}
	if strings.Contains(plain.out.String(), "ProxyCommand") {
		t.Errorf("--dial=false must not write a ProxyCommand:\n%s", plain.out.String())
	}

	// An unknown flag (including the removed opt-out) and a stray positional
	// argument are usage errors too.
	for _, args := range [][]string{{"--bogus"}, {"extra"}} {
		u := &fakeSession{}
		if code := s.cmdSSHConfig(u, args); code != 2 {
			t.Fatalf("%v cmdSSHConfig = %d, want 2", args, code)
		}
		if !strings.Contains(u.err.String(), "usage: ssh-config [--dial=false]") {
			t.Errorf("%v error: %q", args, u.err.String())
		}
	}
}

// info --json is the structured twin of the plain table: the same reachable
// set as one JSON object, online nodes carrying platform and host key, the
// full note, and the reachable access flag. A caller with no reachable node
// prints an empty list, never null.
func TestWriteInfoJSON(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tinybox := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true, Reachable: true}, Note: "laptop: light work"}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tinybox, mac}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", HostKey: "ssh-ed25519 KEY", NAT: "symmetric", Uploads: "/home/u/.local/share/tunn.sh/uploads", Shell: "tmux new -A -s tunn"}}

	var b bytes.Buffer
	if code := s.writeInfoJSON(&b, room, admin, online); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	var out infoOutput
	if err := json.Unmarshal(b.Bytes(), &out); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b.String())
	}
	if out.Room != "hazy-gecko-59" || out.Self != "admin" || !out.Manage {
		t.Fatalf("header = %+v", out)
	}
	// mac sorts before tinybox; admin reaches every node.
	if len(out.Nodes) != 2 || out.Nodes[0].Name != "mac" || out.Nodes[1].Name != "tinybox" {
		t.Fatalf("nodes = %+v", out.Nodes)
	}
	if m := out.Nodes[0]; m.Online || m.Platform != "" || m.HostKey != "" || !m.Reachable || m.Note != "laptop: light work" {
		t.Fatalf("mac = %+v", m)
	}
	if tb := out.Nodes[1]; !tb.Online || tb.Platform != "linux/amd64" || tb.HostKey != "ssh-ed25519 KEY" || tb.Reachable || tb.NAT != "symmetric" || tb.Uploads != "/home/u/.local/share/tunn.sh/uploads" || tb.Shell != "tmux new -A -s tunn" {
		t.Fatalf("tinybox = %+v", tb)
	}

	// A reachable node sees no other reachable node here, so it gets [].
	b.Reset()
	if code := s.writeInfoJSON(&b, room, mac, online); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	if got := strings.TrimSpace(b.String()); got != `{"room":"hazy-gecko-59","self":"mac","manage":false,"nodes":[]}` {
		t.Fatalf("empty list = %s", got)
	}
}

// A node that reported no NAT classification omits the field entirely, so an
// older node's info line is unchanged.
func TestWriteInfoJSONOmitsEmptyNAT(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true, Reachable: true}}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tiny}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64"}}

	var b bytes.Buffer
	if code := s.writeInfoJSON(&b, room, admin, online); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	if strings.Contains(b.String(), "nat") {
		t.Errorf("empty NAT must be omitted:\n%s", b.String())
	}
}

// A node that advertised no uploads root omits the field entirely, so an older
// node's info line is unchanged and the caller falls back to its own default.
func TestWriteInfoJSONOmitsEmptyUploads(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true, Reachable: true}}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tiny}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64"}}

	var b bytes.Buffer
	if code := s.writeInfoJSON(&b, room, admin, online); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	if strings.Contains(b.String(), "uploads") {
		t.Errorf("empty uploads must be omitted:\n%s", b.String())
	}
}

// A node that advertised no shell omits the field entirely, so a plain shell
// carries no multiplexer key and no stray JSON key.
func TestWriteInfoJSONOmitsEmptyShell(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true, Reachable: true}}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tiny}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64"}}

	var b bytes.Buffer
	if code := s.writeInfoJSON(&b, room, admin, online); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	if strings.Contains(b.String(), "shell") {
		t.Errorf("empty shell must be omitted:\n%s", b.String())
	}
}

// A note up to store.MaxNote is shown in full in JSON — the plain table wraps
// it, the JSON never truncates it.
func TestWriteInfoJSONFullNote(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	note := strings.Repeat("x", store.MaxNote)
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true, Reachable: true}, Note: note}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tiny}}

	var b bytes.Buffer
	if code := s.writeInfoJSON(&b, room, admin, nil); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	var out infoOutput
	if err := json.Unmarshal(b.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Nodes) != 1 || out.Nodes[0].Note != note {
		t.Fatalf("note shown %d/%d runes", len([]rune(out.Nodes[0].Note)), store.MaxNote)
	}
	if out.Nodes[0].Online {
		t.Fatalf("a node with no tunnel is offline: %+v", out.Nodes[0])
	}
}

// cmdInfo parses its argument: --json selects JSON, a plain info is unchanged,
// and an unknown flag or extra argument is a usage error (exit 2).
func TestCmdInfoFlags(t *testing.T) {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	adminPK, adminKey := sessionKeyPair(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddMember(room.ID, gpuKey, "gpu", store.Access{Node: true, Reachable: true}); err != nil {
		t.Fatal(err)
	}
	connectFakeNode(t, s, gpuKey)
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })

	sess := &keyedSession{pk: adminPK}
	if code := s.cmdInfo(sess, []string{"--json"}); code != 0 {
		t.Fatalf("cmdInfo --json = %d, stderr %s", code, sess.err.String())
	}
	var out infoOutput
	if err := json.Unmarshal([]byte(strings.TrimSpace(sess.out.String())), &out); err != nil {
		t.Fatalf("cmdInfo --json not JSON: %v\n%s", err, sess.out.String())
	}
	if out.Room != room.ID || out.Self == "" || !out.Manage || len(out.Nodes) != 1 {
		t.Fatalf("info --json = %+v", out)
	}
	n := out.Nodes[0]
	if n.Name != "gpu" || !n.Online || n.Platform != "linux/amd64" || n.HostKey != fakeNodeHostKey || !n.Reachable {
		t.Fatalf("gpu = %+v", n)
	}

	// A plain `info` still prints the table.
	sess.out.Reset()
	if code := s.cmdInfo(sess, nil); code != 0 || !strings.Contains(sess.out.String(), "ssh tunn.sh+gpu") {
		t.Fatalf("plain info = %d, %q", code, sess.out.String())
	}

	if code := s.cmdInfo(sess, []string{"--bogus"}); code != 2 {
		t.Fatalf("unknown flag = %d, want 2", code)
	}
	if code := s.cmdInfo(sess, []string{"--json", "extra"}); code != 2 {
		t.Fatalf("extra argument = %d, want 2", code)
	}
}

// The `net` column joins an online node's edge region, NAT class and uptime
// with " · ", so `info` is a one-shot view of where each node runs and how
// long it has been up. An offline node leaves its cell blank so the note
// column stays aligned with the online rows.
func TestWriteInfoNetColumn(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	gpu := store.Member{Name: "gpu-1", Key: "g", Access: store.Access{Node: true, Reachable: true}, Note: "training box"}
	macbook := store.Member{Name: "macbook", Key: "m", Access: store.Access{Node: true, Reachable: true}}
	mini := store.Member{Name: "mini", Key: "x", Access: store.Access{Node: true, Reachable: true}, Note: "home server"}
	room := store.Room{ID: "amber-fox-42", Members: []store.Member{admin, gpu, macbook, mini}}
	online := []mesh.NodeInfo{
		{Name: "gpu-1", Key: "g", Platform: "linux/amd64", Region: "sjc", NAT: "cone", Since: time.Now().Add(-73 * time.Hour)},
		{Name: "macbook", Key: "m", Platform: "darwin/arm64", Region: "sin", NAT: "symmetric", Since: time.Now().Add(-4*time.Hour - 30*time.Minute)},
	}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room amber-fox-42 · you are admin (2/3 online)

gpu-1     linux/amd64    sjc · cone · up 3d        training box   ssh tunn.sh+gpu-1

macbook   darwin/arm64   sin · symmetric · up 4h                  ssh tunn.sh+macbook

mini      offline                                  home server
`
	if b.String() != want {
		t.Errorf("net info:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A node on a local single-edge server reports no region, so its net cell is
// just `nat · up`; and when no online node reports any of region/NAT/uptime,
// the column is omitted so no stray blank gap appears.
func TestWriteInfoNetColumnOmitted(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	box := store.Member{Name: "box", Key: "b", Access: store.Access{Node: true, Reachable: true}}
	room := store.Room{ID: "amber-fox-42", Members: []store.Member{admin, box}}

	var b bytes.Buffer
	// Local mesh: empty region, NAT and uptime present -> "cone · up 3d".
	s.writeInfo(&b, room, admin, []mesh.NodeInfo{{Name: "box", Key: "b", Platform: "linux/amd64", NAT: "cone", Since: time.Now().Add(-72 * time.Hour)}})
	want := `room amber-fox-42 · you are admin (1/1 online)

box   linux/amd64   cone · up 3d      ssh tunn.sh+box
`
	if b.String() != want {
		t.Errorf("no-region info:\n%q\nwant:\n%q", b.String(), want)
	}

	// A legacy node reports none of the three: no net column at all.
	b.Reset()
	s.writeInfo(&b, room, admin, []mesh.NodeInfo{{Name: "box", Key: "b", Platform: "linux/amd64"}})
	want = `room amber-fox-42 · you are admin (1/1 online)

box   linux/amd64      ssh tunn.sh+box
`
	if b.String() != want {
		t.Errorf("no-metadata info:\n%q\nwant:\n%q", b.String(), want)
	}
}

// formatUptime renders the coarse, human-sized durations the net column shows.
func TestFormatUptime(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "<1m"},
		{30 * time.Second, "<1m"},
		{12 * time.Minute, "12m"},
		{59 * time.Minute, "59m"},
		{time.Hour, "1h"},
		{4*time.Hour + 30*time.Minute, "4h"},
		{47*time.Hour + 59*time.Minute, "47h"},
		{48 * time.Hour, "2d"},
		{73 * time.Hour, "3d"},
	} {
		if got := formatUptime(tc.d); got != tc.want {
			t.Errorf("formatUptime(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

// info --json carries the lease region and uptime anchor on online nodes and
// omits both on offline nodes, so a programmatic caller can render edge and
// uptime without a second lookup.
func TestWriteInfoJSONRegionAndSince(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true, Reachable: true}}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true, Reachable: true}}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tiny, mac}}
	since := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", Region: "sjc", Since: since}}

	var b bytes.Buffer
	if code := s.writeInfoJSON(&b, room, admin, online); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	var out infoOutput
	if err := json.Unmarshal(b.Bytes(), &out); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b.String())
	}
	// mac sorts before tinybox.
	if len(out.Nodes) != 2 || out.Nodes[0].Name != "mac" || out.Nodes[1].Name != "tinybox" {
		t.Fatalf("nodes = %+v", out.Nodes)
	}
	if got := out.Nodes[0]; got.Online || got.Region != "" || got.Since != nil {
		t.Errorf("offline mac = %+v; want no region or since", got)
	}
	if got := out.Nodes[1]; !got.Online || got.Region != "sjc" || got.Since == nil || !got.Since.Equal(since) {
		t.Errorf("online tinybox = %+v; want region sjc and since %s", got, since)
	}
	raw := b.String()
	for _, want := range []string{`"region":"sjc"`, `"since":"2026-01-02T03:04:05Z"`} {
		if !strings.Contains(raw, want) {
			t.Errorf("JSON missing %s:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, `"region":""`) || strings.Contains(raw, `"since":null`) {
		t.Errorf("offline node must omit region/since:\n%s", raw)
	}
}
