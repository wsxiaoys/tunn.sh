package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/hashicorp/yamux"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/store"
)

func TestWriteInfo(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tinybox := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true}}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tinybox, mac}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", Shell: "herdr"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin (1/2 online)

mac       offline

tinybox   linux/amd64      ssh tinybox.tunn
`
	if b.String() != want {
		t.Errorf("admin info:\n%s\nwant:\n%s", b.String(), want)
	}

	// A node sees every other node; the header counts that set (mac is offline,
	// so 0 of 1 online).
	b.Reset()
	s.writeInfo(&b, room, tinybox, online)
	want = `room hazy-gecko-59 · you are tinybox · nodes you can reach (0/1 online)

mac   offline
`
	if b.String() != want {
		t.Errorf("node info:\n%q\nwant:\n%q", b.String(), want)
	}

	// No other node in the room: the header keeps its old shape, with no (0/0 online).
	soloRoom := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, mac}}
	b.Reset()
	s.writeInfo(&b, soloRoom, mac, nil)
	want = "room hazy-gecko-59 · you are mac · nodes you can reach\n\n" +
		"none\n"
	if b.String() != want {
		t.Errorf("no-peer info:\n%q", b.String())
	}
}

// The node note is an extra column: online rows show platform + note
// + command, offline rows show offline + note.
func TestWriteInfoNotes(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	gpu := store.Member{Name: "gpu-1", Key: "g", Access: store.Access{Node: true}, Note: "gpu: training"}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true}, Note: "laptop: light work"}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, gpu, mac}}
	online := []mesh.NodeInfo{{Name: "gpu-1", Key: "g", Platform: "linux/amd64"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin (1/2 online)

gpu-1   linux/amd64   gpu: training   ssh gpu-1.tunn

mac     offline       laptop: light work
`
	if b.String() != want {
		t.Errorf("notes info:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A note longer than the inline column moves onto its own wrapped line, so
// the ssh command keeps its place on the node's line.
func TestWriteInfoLongNoteWraps(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true},
		Note: "this is a remote computer california mostly used as a test box"}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tiny}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin (1/1 online)

tinybox   linux/amd64   ssh tinybox.tunn
  this is a remote computer california mostly used as a test box
`
	if b.String() != want {
		t.Errorf("long note info:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A note up to store.MaxNote (240) is shown in full, wrapped under its node.
func TestWriteInfoMaxLengthNote(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	note := strings.Repeat("x", store.MaxNote)
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}, Note: note}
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

// cmdInstall serves the dial installer by default (downloads tunn and execs
// `tunn install`, with a ProxyCommand fallback), the ProxyJump block with
// --dial=false, and rejects an unknown flag or a stray argument with a usage
// error on exit 2.
func TestCmdInstall(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	fake := &fakeSession{}
	if code := s.cmdInstall(fake, nil); code != 0 {
		t.Fatalf("cmdInstall = %d, want 0", code)
	}
	got := fake.out.String()
	for _, want := range []string{
		sshconfig.BlockStart,
		"Host *.tunn",
		"  ProxyCommand sh -c ",
		"dial --relay tunn.sh",
		"install | sh",
		`exec "$cache/tunn" install --relay 'tunn.sh'`,
		`link=${HOME:-}/.local/bin/tunn`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("default install snippet missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "IdentityFile") {
		t.Errorf("a non-node installer must not pin an identity:\n%s", got)
	}
	// The served installer is POSIX sh.
	if out, err := exec.Command("sh", "-n", "-c", got).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s\n%s", err, out, got)
	}

	// --dial and --dial=true are the default: the dial installer.
	for _, args := range [][]string{{"--dial"}, {"--dial=true"}} {
		dial := &fakeSession{}
		if code := s.cmdInstall(dial, args); code != 0 {
			t.Fatalf("%v cmdInstall = %d, want 0", args, code)
		}
		if !strings.Contains(dial.out.String(), "ProxyCommand sh -c ") {
			t.Errorf("%v did not emit the dial snippet:\n%s", args, dial.out.String())
		}
	}

	// --dial=false: the ProxyJump block.
	plain := &fakeSession{}
	if code := s.cmdInstall(plain, []string{"--dial=false"}); code != 0 {
		t.Fatalf("--dial=false cmdInstall = %d, want 0", code)
	}
	if !strings.Contains(plain.out.String(), "  ProxyJump tunn.sh") {
		t.Errorf("--dial=false snippet missing the ProxyJump:\n%s", plain.out.String())
	}
	if strings.Contains(plain.out.String(), "ProxyCommand") {
		t.Errorf("--dial=false must not write a ProxyCommand:\n%s", plain.out.String())
	}

	// An unknown flag and a stray positional argument are usage errors too.
	for _, args := range [][]string{{"--bogus"}, {"extra"}} {
		u := &fakeSession{}
		if code := s.cmdInstall(u, args); code != 2 {
			t.Fatalf("%v cmdInstall = %d, want 2", args, code)
		}
		if !strings.Contains(u.err.String(), "usage: install [--dial=false]") {
			t.Errorf("%v error: %q", args, u.err.String())
		}
	}
}

// info --json is the structured twin of the plain table: the same reachable
// set as one JSON object, online nodes carrying platform and host key, and the
// full note. A caller with no reachable node prints an empty list, never null.
func TestWriteInfoJSON(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tinybox := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true}, Note: "laptop: light work"}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tinybox, mac}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", HostKey: "ssh-ed25519 KEY", NAT: "symmetric", Shell: "zellij attach -c tunn"}}

	var b bytes.Buffer
	if code := s.writeInfoJSON(&b, room, admin, online); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	var out infoOutput
	if err := json.Unmarshal(b.Bytes(), &out); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b.String())
	}
	if out.Room != "hazy-gecko-59" || out.Self != "admin" {
		t.Fatalf("header = %+v", out)
	}
	// mac sorts before tinybox; admin reaches every node.
	if len(out.Nodes) != 2 || out.Nodes[0].Name != "mac" || out.Nodes[1].Name != "tinybox" {
		t.Fatalf("nodes = %+v", out.Nodes)
	}
	if m := out.Nodes[0]; m.Online || m.Platform != "" || m.HostKey != "" || m.Note != "laptop: light work" {
		t.Fatalf("mac = %+v", m)
	}
	if tb := out.Nodes[1]; !tb.Online || tb.Platform != "linux/amd64" || tb.HostKey != "ssh-ed25519 KEY" || tb.NAT != "symmetric" || tb.Shell != "zellij attach -c tunn" {
		t.Fatalf("tinybox = %+v", tb)
	}

	// A node with no other nodes in the room gets [].
	soloRoom := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, mac}}
	b.Reset()
	if code := s.writeInfoJSON(&b, soloRoom, mac, nil); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	if got := strings.TrimSpace(b.String()); got != `{"room":"hazy-gecko-59","self":"mac","nodes":[]}` {
		t.Fatalf("empty list = %s", got)
	}
}

// A node that reported no NAT classification omits the field entirely, so an
// older node's info line is unchanged.
func TestWriteInfoJSONOmitsEmptyNAT(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}}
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

// A node that advertised no shell omits the field entirely, so a plain shell
// carries no multiplexer key and no stray JSON key.
func TestWriteInfoJSONOmitsEmptyShell(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}}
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
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	note := strings.Repeat("x", store.MaxNote)
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}, Note: note}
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
	t.Parallel()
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
	if _, err := s.Mesh.AddMember(room.ID, gpuKey, "gpu", store.Access{Node: true}); err != nil {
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
	if out.Room != room.ID || out.Self == "" || len(out.Nodes) != 1 {
		t.Fatalf("info --json = %+v", out)
	}
	n := out.Nodes[0]
	if n.Name != "gpu" || !n.Online || n.Platform != "linux/amd64" || n.HostKey != fakeNodeHostKey {
		t.Fatalf("gpu = %+v", n)
	}

	// A plain `info` still prints the table.
	sess.out.Reset()
	if code := s.cmdInfo(sess, nil); code != 0 || !strings.Contains(sess.out.String(), "ssh gpu.tunn") {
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
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	gpu := store.Member{Name: "gpu-1", Key: "g", Access: store.Access{Node: true}, Note: "training box"}
	macbook := store.Member{Name: "macbook", Key: "m", Access: store.Access{Node: true}}
	mini := store.Member{Name: "mini", Key: "x", Access: store.Access{Node: true}, Note: "home server"}
	room := store.Room{ID: "amber-fox-42", Members: []store.Member{admin, gpu, macbook, mini}}
	online := []mesh.NodeInfo{
		{Name: "gpu-1", Key: "g", Platform: "linux/amd64", Region: "sjc", NAT: "cone", Since: time.Now().Add(-73 * time.Hour)},
		{Name: "macbook", Key: "m", Platform: "darwin/arm64", Region: "sin", NAT: "symmetric", Since: time.Now().Add(-4*time.Hour - 30*time.Minute)},
	}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room amber-fox-42 · you are admin (2/3 online)

gpu-1     linux/amd64    sjc · cone · up 3d        training box   ssh gpu-1.tunn

macbook   darwin/arm64   sin · symmetric · up 4h                  ssh macbook.tunn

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
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	box := store.Member{Name: "box", Key: "b", Access: store.Access{Node: true}}
	room := store.Room{ID: "amber-fox-42", Members: []store.Member{admin, box}}

	var b bytes.Buffer
	// Local mesh: empty region, NAT and uptime present -> "cone · up 3d".
	s.writeInfo(&b, room, admin, []mesh.NodeInfo{{Name: "box", Key: "b", Platform: "linux/amd64", NAT: "cone", Since: time.Now().Add(-72 * time.Hour)}})
	want := `room amber-fox-42 · you are admin (1/1 online)

box   linux/amd64   cone · up 3d      ssh box.tunn
`
	if b.String() != want {
		t.Errorf("no-region info:\n%q\nwant:\n%q", b.String(), want)
	}

	// A legacy node reports none of the three: no net column at all.
	b.Reset()
	s.writeInfo(&b, room, admin, []mesh.NodeInfo{{Name: "box", Key: "b", Platform: "linux/amd64"}})
	want = `room amber-fox-42 · you are admin (1/1 online)

box   linux/amd64      ssh box.tunn
`
	if b.String() != want {
		t.Errorf("no-metadata info:\n%q\nwant:\n%q", b.String(), want)
	}
}

// formatUptime renders the coarse, human-sized durations the net column shows.
func TestFormatUptime(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Kind: store.KindSSH}}
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true}}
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

// Plain-text `info` does not print any `agents:` line (the edge cannot read
// the sealed envelope). `info --json` carries `nodes[].blob` trimmed to the
// caller's single key entry, omits `blob` entirely when the caller has no entry
// or the node is offline, and never includes `nodes[].agents`.
func TestWriteInfoAndJSONAgents(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	adminKey := testKey(t)
	otherKey := testKey(t)
	admin := store.Member{Name: "admin", Key: adminKey, Access: store.Access{Kind: store.KindSSH}}
	other := store.Member{Name: "other", Key: otherKey, Access: store.Access{Kind: store.KindSSH}}
	adminFP := admin.Fingerprint()
	otherFP := other.Fingerprint()

	gpu := store.Member{Name: "gpu", Key: "g", Access: store.Access{Node: true}}
	box := store.Member{Name: "box", Key: "b", Access: store.Access{Node: true}}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true}}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, other, gpu, box, mac}}
	online := []mesh.NodeInfo{
		{Name: "box", Key: "b", Platform: "linux/amd64"},
		{Name: "gpu", Key: "g", Platform: "linux/amd64"},
	}
	blobs := map[string]*proto.AgentsBlob{
		"g": {
			CT:  "ct-gpu",
			Sig: "sig-gpu",
			Keys: map[string]string{
				adminFP: "dek-for-admin",
				otherFP: "dek-for-other",
			},
		},
		// box has a blob, but ONLY for other (not admin) -> admin must see blob omitted.
		"b": {
			CT:  "ct-box",
			Sig: "sig-box",
			Keys: map[string]string{
				otherFP: "dek-box-other",
			},
		},
		// Even if an offline key somehow appeared in the map, offline nodes must omit blob.
		"m": {
			CT:   "ct-stale",
			Sig:  "sig-stale",
			Keys: map[string]string{adminFP: "dek-stale"},
		},
	}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin (2/3 online)

box   linux/amd64      ssh box.tunn

gpu   linux/amd64      ssh gpu.tunn

mac   offline
`
	if b.String() != want {
		t.Errorf("plain info:\n%s\nwant:\n%s", b.String(), want)
	}
	if strings.Contains(b.String(), "agents:") {
		t.Errorf("plain info must not contain agents: line:\n%s", b.String())
	}

	rawBytes, err := marshalInfoJSONWithAgents(room, admin, online, blobs)
	if err != nil {
		t.Fatal(err)
	}
	var out infoOutput
	if err := json.Unmarshal(rawBytes, &out); err != nil {
		t.Fatal(err)
	}
	byName := map[string]infoNode{}
	for _, n := range out.Nodes {
		byName[n.Name] = n
	}
	if byName["gpu"].Blob == nil {
		t.Fatalf("online gpu blob = nil, want trimmed blob for admin")
	}
	if byName["gpu"].Blob.CT != "ct-gpu" || byName["gpu"].Blob.Sig != "sig-gpu" {
		t.Errorf("gpu blob ct/sig = %+v", byName["gpu"].Blob)
	}
	if len(byName["gpu"].Blob.Keys) != 1 || byName["gpu"].Blob.Keys[adminFP] != "dek-for-admin" {
		t.Errorf("gpu blob.Keys = %+v, want only admin entry %q", byName["gpu"].Blob.Keys, adminFP)
	}
	if byName["box"].Blob != nil {
		t.Errorf("online box without caller key entry must omit blob: %+v", byName["box"].Blob)
	}
	if byName["mac"].Blob != nil {
		t.Errorf("offline mac must omit blob: %+v", byName["mac"].Blob)
	}
	// Verify JSON key omission and no other-caller key or stale blob leakage.
	raw := string(rawBytes)
	for _, forbidden := range []string{`"agents"`, `"dek-for-other"`, `"ct-box"`, `"ct-stale"`} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("JSON leaked %s: %s", forbidden, raw)
		}
	}
}

// watchCtx adapts a standard context.Context to charm.land/ssh.Context.
type watchCtx struct {
	ssh.Context
	ctx context.Context
}

func (c watchCtx) Deadline() (time.Time, bool) { return c.ctx.Deadline() }
func (c watchCtx) Done() <-chan struct{}       { return c.ctx.Done() }
func (c watchCtx) Err() error                  { return c.ctx.Err() }
func (c watchCtx) Value(key any) any           { return c.ctx.Value(key) }

// watchSession is a minimal ssh.Session with a cancellable Context and an
// io.Pipe stdout so tests can read lines streamed by `info --watch`.
type watchSession struct {
	ssh.Session
	ctx ssh.Context
	pk  ssh.PublicKey
	w   io.Writer
	err bytes.Buffer
}

func (f *watchSession) Context() ssh.Context        { return f.ctx }
func (f *watchSession) Write(p []byte) (int, error) { return f.w.Write(p) }
func (f *watchSession) Stderr() io.ReadWriter       { return &f.err }
func (f *watchSession) PublicKey() ssh.PublicKey    { return f.pk }

// `info --json --watch` prints one initial JSON line, does not print a second
// on an unrelated wake, and prints a second line only after an agent changes.
func TestCmdInfoWatch(t *testing.T) {
	origCoalesce := infoWatchCoalesce
	infoWatchCoalesce = 10 * time.Millisecond
	t.Cleanup(func() { infoWatchCoalesce = origCoalesce })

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
	if _, err := s.Mesh.AddMember(room.ID, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}

	// Connect a fake node keeping its control stream so we can send TypeAgents.
	a, b := net.Pipe()
	go s.Mesh.Serve(a, gpuKey, "")
	ycfg := yamux.DefaultConfig()
	ycfg.LogOutput = io.Discard
	ysess, err := yamux.Client(b, ycfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ysess.Close() })
	ctrlStream, err := ysess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := proto.NewConn(ctrlStream)
	if err := ctrl.Send(proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: []string{proto.StreamSSH}}); err != nil {
		t.Fatal(err)
	}
	if w, err := ctrl.Recv(); err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("welcome: %+v, %v", w, err)
	}
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })

	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sess := &watchSession{ctx: watchCtx{ctx: ctx}, pk: adminPK, w: pw}

	done := make(chan int, 1)
	go func() {
		code := s.cmdInfo(sess, []string{"--json", "--watch"})
		_ = pw.Close()
		done <- code
	}()

	lines := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()

	// 1) Initial line arrives immediately with no blob.
	var first infoOutput
	select {
	case l := <-lines:
		if err := json.Unmarshal([]byte(l), &first); err != nil {
			t.Fatalf("first line not JSON: %v\n%s", err, l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial watch line")
	}
	if len(first.Nodes) != 1 || first.Nodes[0].Blob != nil {
		t.Fatalf("first watch line = %+v, want 1 online node with nil blob", first)
	}

	// 2) No spurious second line while nothing changes.
	select {
	case l := <-lines:
		t.Fatalf("unexpected second line before change: %s", l)
	case <-time.After(80 * time.Millisecond):
	}

	// 3) Node sends TypeAgents -> second line arrives with blob trimmed to admin.
	adminFP := store.Member{Key: adminKey}.Fingerprint()
	if err := ctrl.Send(proto.Msg{
		Type: proto.TypeAgents,
		Seq:  1,
		Blob: &proto.AgentsBlob{
			CT:  "ct-watch-1",
			Sig: "sig-watch-1",
			Keys: map[string]string{
				adminFP:        "dek-admin",
				"SHA256:other": "dek-other",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var second infoOutput
	select {
	case l := <-lines:
		if err := json.Unmarshal([]byte(l), &second); err != nil {
			t.Fatalf("second line not JSON: %v\n%s", err, l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second watch line after agent change")
	}
	if len(second.Nodes) != 1 || second.Nodes[0].Blob == nil ||
		second.Nodes[0].Blob.CT != "ct-watch-1" ||
		len(second.Nodes[0].Blob.Keys) != 1 || second.Nodes[0].Blob.Keys[adminFP] != "dek-admin" {
		t.Fatalf("second watch line = %+v", second)
	}

	// 4) Cancelling session context ends watch cleanly with exit 0.
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("watch exit code = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not exit on context cancel")
	}
}
