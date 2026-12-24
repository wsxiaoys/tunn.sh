package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/store"
)

func TestWriteInfo(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Device{Name: "admin", Key: "a"}
	tinybox := store.Node{Name: "tinybox", Key: "t"}
	mac := store.Node{Name: "mac", Key: "m"}
	room := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{mac, tinybox}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", Shell: "herdr"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, store.LookupResult{Room: room, Device: &admin}, online)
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
	s.writeInfo(&b, room, store.LookupResult{Room: room, Node: &tinybox}, online)
	want = `room hazy-gecko-59 · you are tinybox · nodes you can reach (0/1 online)

mac   offline
`
	if b.String() != want {
		t.Errorf("node info:\n%q\nwant:\n%q", b.String(), want)
	}

	// No other node in the room: the header keeps its old shape, with no (0/0 online).
	soloRoom := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{mac}}
	b.Reset()
	s.writeInfo(&b, soloRoom, store.LookupResult{Room: soloRoom, Node: &mac}, nil)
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
	admin := store.Device{Name: "admin", Key: "a"}
	gpu := store.Node{Name: "gpu-1", Key: "g"}
	mac := store.Node{Name: "mac", Key: "m"}
	room := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{gpu, mac}}
	online := []mesh.NodeInfo{{Name: "gpu-1", Key: "g", Platform: "linux/amd64", Note: "gpu: training"}}

	var b bytes.Buffer
	s.writeInfoWithNotes(&b, room, store.LookupResult{Room: room, Device: &admin}, online, map[string]string{
		"m": "laptop: light work",
	})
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
	admin := store.Device{Name: "admin", Key: "a"}
	tiny := store.Node{Name: "tinybox", Key: "t"}
	room := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{tiny}}
	online := []mesh.NodeInfo{{
		Name: "tinybox", Key: "t", Platform: "linux/amd64",
		Note: "this is a remote computer california mostly used as a test box",
	}}

	var b bytes.Buffer
	s.writeInfo(&b, room, store.LookupResult{Room: room, Device: &admin}, online)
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
	admin := store.Device{Name: "admin", Key: "a"}
	note := strings.Repeat("x", store.MaxNote)
	tiny := store.Node{Name: "tinybox", Key: "t"}
	room := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{tiny}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", Note: note}}

	var b bytes.Buffer
	s.writeInfo(&b, room, store.LookupResult{Room: room, Device: &admin}, online)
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
// `tunn install`, with a ProxyJump fallback), the ProxyJump block with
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
		"  ProxyJump tunn.sh",
		"install | sh",
		`exec "$cache/tunn" install --relay 'tunn.sh'`,
		`link=${HOME:-}/.local/bin/tunn`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("default install snippet missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "ProxyCommand") {
		t.Errorf("default install fallback must use ProxyJump, not ProxyCommand:\n%s", got)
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
		if !strings.Contains(dial.out.String(), `exec "$cache/tunn" install --relay 'tunn.sh'`) {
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
	if strings.Contains(plain.out.String(), "ProxyCommand") || strings.Contains(plain.out.String(), `exec "$cache/tunn"`) {
		t.Errorf("--dial=false must not write a ProxyCommand or download tunn:\n%s", plain.out.String())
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
// set as one JSON object, online nodes carrying platform/host key/region/since/
// nat/shell (omitting empty optional fields and omitting region/since on offline
// nodes), full untruncated notes, and [] (never null) when no node is reachable.
func TestWriteInfoJSON(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Device{Name: "admin", Key: "a"}
	fullNote := strings.Repeat("x", store.MaxNote)
	mac := store.Node{Name: "mac", Key: "m"}
	tinybox := store.Node{Name: "tinybox", Key: "t"}
	room := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{mac, tinybox}}
	since := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	online := []mesh.NodeInfo{{
		Name: "tinybox", Key: "t", Platform: "linux/amd64", HostKey: "ssh-ed25519 KEY",
		NAT: "symmetric", Shell: "zellij attach -c tunn", Region: "sjc", Since: since,
	}}

	adminMe := store.LookupResult{Room: room, Device: &admin}
	rawBytes, err := marshalInfoJSONWithState(room, adminMe, online, nil, map[string]string{"m": fullNote}, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithState = %v", err)
	}
	var b bytes.Buffer
	b.Write(rawBytes)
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
	if m := out.Nodes[0]; m.Status != nodeStatusOffline || m.Platform != "" || m.HostKey != "" || m.Region != "" || m.Since != nil || m.Note != fullNote {
		t.Fatalf("offline mac = %+v; want untruncated %d-rune note and no online fields", m, store.MaxNote)
	}
	if tb := out.Nodes[1]; tb.Status != nodeStatusOnline || tb.Platform != "linux/amd64" || tb.HostKey != "ssh-ed25519 KEY" ||
		tb.NAT != "symmetric" || tb.Shell != "zellij attach -c tunn" || tb.Region != "sjc" || tb.Since == nil || !tb.Since.Equal(since) {
		t.Fatalf("online tinybox = %+v", tb)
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

	// Empty optional fields (NAT, Shell) are omitted entirely from JSON.
	b.Reset()
	if code := s.writeInfoJSON(&b, room, adminMe, []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64"}}); code != 0 {
		t.Fatalf("writeInfoJSON(minimal) = %d", code)
	}
	for _, omitted := range []string{`"nat"`, `"shell"`} {
		if strings.Contains(b.String(), omitted) {
			t.Errorf("empty field %s must be omitted:\n%s", omitted, b.String())
		}
	}

	// A node with no other nodes in the room gets [].
	soloRoom := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{mac}}
	b.Reset()
	if code := s.writeInfoJSON(&b, soloRoom, store.LookupResult{Room: soloRoom, Node: &mac}, nil); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	if got := strings.TrimSpace(b.String()); got != `{"room":"hazy-gecko-59","self":"mac","nodes":[]}` {
		t.Fatalf("empty list = %s", got)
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
	if _, err := s.Mesh.AddNode(room.ID, gpuKey, "gpu"); err != nil {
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
	if n.Name != "gpu" || n.Status != nodeStatusOnline || n.Platform != "linux/amd64" || n.HostKey != fakeNodeHostKey {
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
	admin := store.Device{Name: "admin", Key: "a"}
	gpu := store.Node{Name: "gpu-1", Key: "g"}
	macbook := store.Node{Name: "macbook", Key: "m"}
	mini := store.Node{Name: "mini", Key: "x"}
	room := store.Room{ID: "amber-fox-42", Devices: []store.Device{admin}, Nodes: []store.Node{gpu, macbook, mini}}
	online := []mesh.NodeInfo{
		{Name: "gpu-1", Key: "g", Platform: "linux/amd64", Note: "training box", Region: "sjc", NAT: "cone", Since: time.Now().Add(-73 * time.Hour)},
		{Name: "macbook", Key: "m", Platform: "darwin/arm64", Region: "sin", NAT: "symmetric", Since: time.Now().Add(-4*time.Hour - 30*time.Minute)},
	}

	var b bytes.Buffer
	s.writeInfoWithNotes(&b, room, store.LookupResult{Room: room, Device: &admin}, online, map[string]string{
		"x": "home server",
	})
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
	admin := store.Device{Name: "admin", Key: "a"}
	box := store.Node{Name: "box", Key: "b"}
	room := store.Room{ID: "amber-fox-42", Devices: []store.Device{admin}, Nodes: []store.Node{box}}
	adminMe := store.LookupResult{Room: room, Device: &admin}

	var b bytes.Buffer
	// Local mesh: empty region, NAT and uptime present -> "cone · up 3d".
	s.writeInfo(&b, room, adminMe, []mesh.NodeInfo{{Name: "box", Key: "b", Platform: "linux/amd64", NAT: "cone", Since: time.Now().Add(-72 * time.Hour)}})
	want := `room amber-fox-42 · you are admin (1/1 online)

box   linux/amd64   cone · up 3d      ssh box.tunn
`
	if b.String() != want {
		t.Errorf("no-region info:\n%q\nwant:\n%q", b.String(), want)
	}

	// A legacy node reports none of the three: no net column at all.
	b.Reset()
	s.writeInfo(&b, room, adminMe, []mesh.NodeInfo{{Name: "box", Key: "b", Platform: "linux/amd64"}})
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

// Plain-text `info` does not print any `agents:` line (the edge cannot read
// the sealed envelope). `info --json` carries `nodes[].blob` trimmed to the
// caller's single key entry, omits `blob` entirely when the caller has no entry
// or the node is offline, and never includes `nodes[].agents`.
func TestWriteInfoAndJSONAgents(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	adminKey := testKey(t)
	otherKey := testKey(t)
	admin := store.Device{Name: "admin", Key: adminKey}
	other := store.Device{Name: "other", Key: otherKey}
	adminFP := admin.Fingerprint()
	otherFP := other.Fingerprint()

	gpu := store.Node{Name: "gpu", Key: "g"}
	box := store.Node{Name: "box", Key: "b"}
	mac := store.Node{Name: "mac", Key: "m"}
	room := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin, other}, Nodes: []store.Node{box, gpu, mac}}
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
	adminMe := store.LookupResult{Room: room, Device: &admin}
	s.writeInfo(&b, room, adminMe, online)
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

	rawBytes, err := marshalInfoJSONWithAgents(room, adminMe, online, blobs, nil)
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
	if _, err := s.Mesh.AddNode(room.ID, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}

	// Connect a fake node keeping its control stream so we can send TypeAgents.
	_, ctrl := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64",
		HostKey:  fakeNodeHostKey,
		Streams:  []string{proto.StreamSSH},
	})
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
	adminFP := store.Device{Key: adminKey}.Fingerprint()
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

func TestBuildInfoClient(t *testing.T) {
	t.Parallel()
	const shaA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const shaB = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	cases := []struct {
		name    string
		node    mesh.NodeInfo
		wantNil bool
	}{
		{
			name:    "nil_client",
			node:    mesh.NodeInfo{Client: nil},
			wantNil: true,
		},
		{
			name:    "empty_client",
			node:    mesh.NodeInfo{Client: &proto.ClientBuild{}},
			wantNil: true,
		},
		{
			name: "with_commit",
			node: mesh.NodeInfo{
				Client: &proto.ClientBuild{Commit: "c3ce62f339ca", SHA256: shaA},
			},
		},
		{
			name: "no_commit_with_sha256",
			node: mesh.NodeInfo{
				Client: &proto.ClientBuild{SHA256: shaB},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ic := buildInfoClient(tc.node)
			if tc.wantNil && ic != nil {
				t.Errorf("buildInfoClient() = %+v, want nil", ic)
			}
			if !tc.wantNil && ic == nil {
				t.Errorf("buildInfoClient() = nil, want non-nil")
			}
		})
	}
}

func TestWriteInfoAndJSONClientBuild(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Device{Name: "admin", Key: "a"}
	boxA := store.Node{Name: "box-a", Key: "ka"}
	boxB := store.Node{Name: "box-b", Key: "kb"}
	legacy := store.Node{Name: "box-c", Key: "kc"}
	off := store.Node{Name: "box-d", Key: "kd"}
	room := store.Room{ID: "amber-fox-42", Devices: []store.Device{admin}, Nodes: []store.Node{boxA, boxB, legacy, off}}
	adminMe := store.LookupResult{Room: room, Device: &admin}

	const shaA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const shaB = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	online := []mesh.NodeInfo{
		{
			Name: "box-a", Key: "ka", Platform: "linux/amd64",
			Client: &proto.ClientBuild{Version: "v1.0.0", Commit: "c3ce62f339ca", SHA256: shaA},
		},
		{
			Name: "box-b", Key: "kb", Platform: "linux/amd64",
			Client: &proto.ClientBuild{SHA256: shaB},
		},
		{
			Name: "box-c", Key: "kc", Platform: "darwin/arm64",
		},
	}

	var b bytes.Buffer
	s.writeInfo(&b, room, adminMe, online)
	want := `room amber-fox-42 · you are admin (3/4 online)

box-a   linux/amd64       ssh box-a.tunn

box-b   linux/amd64       ssh box-b.tunn

box-c   darwin/arm64      ssh box-c.tunn

box-d   offline
`
	if b.String() != want {
		t.Errorf("client build info:\n%s\nwant:\n%s", b.String(), want)
	}

	b.Reset()
	if code := s.writeInfoJSON(&b, room, adminMe, online); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	var out infoOutput
	if err := json.Unmarshal(b.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal info JSON: %v\n%s", err, b.String())
	}
	byName := map[string]infoNode{}
	for _, n := range out.Nodes {
		byName[n.Name] = n
	}
	if c := byName["box-a"].Client; c == nil || c.Version != "v1.0.0" || c.Commit != "c3ce62f339ca" || c.SHA256 != shaA {
		t.Errorf("box-a client = %+v", c)
	}
	if c := byName["box-b"].Client; c == nil || c.Commit != "" || c.SHA256 != shaB {
		t.Errorf("box-b client = %+v", c)
	}
	if c := byName["box-c"].Client; c != nil {
		t.Errorf("legacy box-c client = %+v, want nil", c)
	}
	if byName["box-d"].Client != nil {
		t.Errorf("offline box-d client = %+v, want nil", byName["box-d"].Client)
	}
}

func TestInfoRestrictedNode(t *testing.T) {
	origCoalesce := infoWatchCoalesce
	infoWatchCoalesce = 10 * time.Millisecond
	t.Cleanup(func() { infoWatchCoalesce = origCoalesce })

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	_, adminKey := sessionKeyPair(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}
	sandboxPK, sandboxKey := sessionKeyPair(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room.ID, sandboxKey, "sandbox"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.SetNodeRestricted(room.ID, "sandbox", true); err != nil {
		t.Fatal(err)
	}

	r, _, _ := st.Room(room.ID)
	sandboxRes, _, _ := st.Lookup(sandboxKey)
	adminRes, _, _ := st.Lookup(adminKey)
	online := []mesh.NodeInfo{
		{Name: "sandbox", Key: sandboxKey, Platform: "linux/amd64"},
		{Name: "gpu", Key: gpuKey, Platform: "linux/amd64"},
	}

	// 1) Restricted node-only caller sees ONLY itself in plain-text info.
	var textBuf bytes.Buffer
	s.writeInfo(&textBuf, r, sandboxRes, online)
	if !strings.Contains(textBuf.String(), "sandbox") || strings.Contains(textBuf.String(), "gpu") {
		t.Errorf("restricted node text info should show only sandbox, got:\n%s", textBuf.String())
	}

	// 2) Restricted node-only caller sees ONLY itself in info --json, with "restricted": true.
	raw, err := marshalInfoJSONWithAgents(r, sandboxRes, online, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var restrictedOut infoOutput
	if err := json.Unmarshal(raw, &restrictedOut); err != nil {
		t.Fatal(err)
	}
	if len(restrictedOut.Nodes) != 1 || restrictedOut.Nodes[0].Name != "sandbox" || !restrictedOut.Nodes[0].Restricted {
		t.Fatalf("restricted node JSON = %+v, want only sandbox with restricted=true", restrictedOut.Nodes)
	}

	// 3) Admin sees all nodes; restricted is present only on sandbox and omitted on gpu.
	adminRaw, err := marshalInfoJSONWithAgents(r, adminRes, online, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var adminMap struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(adminRaw, &adminMap); err != nil {
		t.Fatal(err)
	}
	if len(adminMap.Nodes) != 2 {
		t.Fatalf("admin JSON nodes = %d, want 2", len(adminMap.Nodes))
	}
	for _, n := range adminMap.Nodes {
		switch n["name"] {
		case "sandbox":
			if n["restricted"] != true {
				t.Errorf("sandbox restricted = %v, want true", n["restricted"])
			}
		case "gpu":
			if _, present := n["restricted"]; present {
				t.Errorf("unrestricted gpu should omit restricted key, got %v", n["restricted"])
			}
		}
	}

	// 4) info --watch for restricted node-only caller streams only itself.
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sess := &watchSession{ctx: watchCtx{ctx: ctx}, pk: sandboxPK, w: pw}
	done := make(chan int, 1)
	go func() {
		code := s.cmdInfo(sess, []string{"--json", "--watch"})
		_ = pw.Close()
		done <- code
	}()
	sc := bufio.NewScanner(pr)
	if !sc.Scan() {
		t.Fatal("watchInfo closed before initial line")
	}
	var watchOut infoOutput
	if err := json.Unmarshal(sc.Bytes(), &watchOut); err != nil {
		t.Fatalf("watchInfo line invalid JSON: %v", err)
	}
	if len(watchOut.Nodes) != 1 || watchOut.Nodes[0].Name != "sandbox" || !watchOut.Nodes[0].Restricted {
		t.Fatalf("watchInfo for restricted node = %+v, want only sandbox with restricted=true", watchOut.Nodes)
	}
	cancel()
	<-done

	// 5) Dual-key caller (Device + Restricted Node) keeps full device access in info & info --json.
	if _, err := s.Mesh.AddDevice(room.ID, sandboxKey, "sandbox"); err != nil {
		t.Fatal(err)
	}
	rDual, _, _ := st.Room(room.ID)
	dualRes, _, _ := st.Lookup(sandboxKey)
	textBuf.Reset()
	s.writeInfo(&textBuf, rDual, dualRes, online)
	if !strings.Contains(textBuf.String(), "sandbox") || !strings.Contains(textBuf.String(), "gpu") {
		t.Errorf("dual-key restricted node text info should show all nodes, got:\n%s", textBuf.String())
	}
	dualRaw, err := marshalInfoJSONWithAgents(rDual, dualRes, online, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var dualOut infoOutput
	if err := json.Unmarshal(dualRaw, &dualOut); err != nil {
		t.Fatal(err)
	}
	if len(dualOut.Nodes) != 2 {
		t.Fatalf("dual-key JSON nodes = %+v, want 2 nodes", dualOut.Nodes)
	}
}

func TestInfoStatus(t *testing.T) {
	t.Parallel()
	nowURL, err := url.Parse("http://now.internal")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		Public: ParsePublic("tunn.sh"),
		execUpstreams: map[string]*ExecUpstream{
			"now":     {URL: nowURL, Ticket: true, Caps: map[string]bool{ExecCapTouch: true, ExecCapAmp: true}},
			"notouch": {URL: nowURL, Ticket: false, Caps: map[string]bool{ExecCapAmp: true}},
		},
	}
	dev := store.Device{Name: "dev", Key: "k-dev"}
	room := store.Room{
		ID:      "calm-otter-42",
		Devices: []store.Device{dev},
		Nodes: []store.Node{
			{Name: "now-sleep", Key: "k-now-sleep", Upstream: "now"},
			{Name: "now-handle-sleep", Key: "k-now-handle-sleep", Upstream: "now/now-handle-sleep"},
			{Name: "renamed-sleep", Key: "k-renamed-sleep", Upstream: "now/sb-a1b2"},
			{Name: "notouch-off", Key: "k-notouch-off", Upstream: "notouch/notouch-off"},
			{Name: "rig-unconfigured", Key: "k-rig-unconfigured", Upstream: "rig/rig-unconfigured", Restricted: true},
			{Name: "now-awake", Key: "k-now-awake", Upstream: "now/now-awake"},
			{Name: "plain-off", Key: "k-plain-off"},
			{Name: "plain-on", Key: "k-plain-on"},
		},
	}
	me := store.LookupResult{Room: room, Device: &dev}
	online := []mesh.NodeInfo{
		{Name: "now-awake", Key: "k-now-awake", Platform: "linux/amd64"},
		{Name: "plain-on", Key: "k-plain-on", Platform: "darwin/arm64"},
	}

	raw, err := s.marshalInfoJSON(room, me, online)
	if err != nil {
		t.Fatalf("marshalInfoJSON: %v", err)
	}

	var decoded infoOutput
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal infoOutput: %v", err)
	}
	byName := map[string]infoNode{}
	for _, n := range decoded.Nodes {
		byName[n.Name] = n
	}

	want := map[string]string{
		"now-sleep":        nodeStatusSleeping,
		"now-handle-sleep": nodeStatusSleeping,
		"renamed-sleep":    nodeStatusSleeping,
		"notouch-off":      nodeStatusOffline,
		"rig-unconfigured": nodeStatusOffline,
		"now-awake":        nodeStatusOnline,
		"plain-off":        nodeStatusOffline,
		"plain-on":         nodeStatusOnline,
	}
	for name, exp := range want {
		got, ok := byName[name]
		if !ok {
			t.Fatalf("missing node %q in output", name)
		}
		if got.Status != exp {
			t.Errorf("node %q: got status=%q, want %q", name, got.Status, exp)
		}
	}

	// Verify the "status" key is always present in raw JSON and removed fields are absent.
	var rawMap struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("unmarshal raw JSON: %v", err)
	}
	for _, n := range rawMap.Nodes {
		name := n["name"].(string)
		val, present := n["status"]
		if !present {
			t.Errorf("node %v missing required \"status\" key in raw JSON: %s", name, raw)
			continue
		}
		if val != want[name] {
			t.Errorf("node %v raw status = %v, want %q", name, val, want[name])
		}
		if _, hasOnline := n["online"]; hasOnline {
			t.Errorf("node %v must not emit legacy \"online\" key: %s", name, raw)
		}
		if _, hasWakeable := n["wakeable"]; hasWakeable {
			t.Errorf("node %v must not emit legacy \"wakeable\" key: %s", name, raw)
		}
	}

	// Verify plain-text `info` prints "sleeping" and the jump command for
	// offline configured-upstream nodes, and "offline" without a jump command
	// for unconfigured-upstream and plain offline nodes.
	var textBuf bytes.Buffer
	s.writeInfo(&textBuf, room, me, online)
	text := textBuf.String()
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, "now-sleep "):
			if !strings.Contains(line, "sleeping") {
				t.Errorf("now-sleep line = %q, want sleeping", line)
			}
			if !strings.Contains(line, "ssh now-sleep.tunn") {
				t.Errorf("now-sleep line = %q, want ssh now-sleep.tunn", line)
			}
		case strings.HasPrefix(line, "rig-unconfigured "):
			if !strings.Contains(line, "offline") {
				t.Errorf("rig-unconfigured line = %q, want offline", line)
			}
			if strings.Contains(line, "ssh rig-unconfigured.tunn") {
				t.Errorf("rig-unconfigured line = %q, must not include ssh jump cmd", line)
			}
		case strings.HasPrefix(line, "plain-off "):
			if !strings.Contains(line, "offline") {
				t.Errorf("plain-off line = %q, want offline", line)
			}
			if strings.Contains(line, "ssh plain-off.tunn") {
				t.Errorf("plain-off line = %q, must not include ssh jump cmd", line)
			}
		}
	}
}

func TestInfoJSONDevicesField(t *testing.T) {
	t.Parallel()
	dev1PK, dev1Key := sessionKeyPair(t)
	_, dev2Key := sessionKeyPair(t)
	nodePK, nodeKey := sessionKeyPair(t)

	added1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	added2 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	dev1 := store.Device{Name: "laptop", Key: dev1Key, Added: added1}
	dev2 := store.Device{Name: "phone", Key: dev2Key, Added: added2}
	nd := store.Node{Name: "gpu", Key: nodeKey}
	room := store.Room{
		ID:      "calm-otter-42",
		Devices: []store.Device{dev1, dev2},
		Nodes:   []store.Node{nd},
	}

	// Device caller gets devices with exact keys name/fingerprint/self/added.
	raw, err := marshalInfoJSONWithAgents(room, store.LookupResult{Room: room, Device: &dev1}, nil, nil, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithAgents(device): %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal device json: %v", err)
	}
	devsRaw, ok := doc["devices"].([]any)
	if !ok || len(devsRaw) != 2 {
		t.Fatalf("devices = %#v, want 2-element array", doc["devices"])
	}
	for i, item := range devsRaw {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("devices[%d] not object: %#v", i, item)
		}
		if len(m) != 4 {
			t.Errorf("devices[%d] has %d keys (%v), want exactly 4 (name, fingerprint, self, added)", i, len(m), m)
		}
		for _, k := range []string{"name", "fingerprint", "self", "added"} {
			if _, exists := m[k]; !exists {
				t.Errorf("devices[%d] missing key %q: %v", i, k, m)
			}
		}
		for _, forbidden := range []string{"online", "last_seen"} {
			if _, exists := m[forbidden]; exists {
				t.Errorf("devices[%d] must not contain %q: %v", i, forbidden, m)
			}
		}
	}
	if devsRaw[0].(map[string]any)["self"] != true || devsRaw[1].(map[string]any)["self"] != false {
		t.Errorf("self flags = (%v, %v), want (true, false)", devsRaw[0].(map[string]any)["self"], devsRaw[1].(map[string]any)["self"])
	}
	if devsRaw[0].(map[string]any)["fingerprint"] != fingerprint(dev1PK) {
		t.Errorf("dev1 fingerprint = %v, want %s", devsRaw[0].(map[string]any)["fingerprint"], fingerprint(dev1PK))
	}

	// Node-only caller has no "devices" key at all.
	_ = nodePK
	nodeRaw, err := marshalInfoJSONWithAgents(room, store.LookupResult{Room: room, Node: &nd}, nil, nil, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithAgents(node): %v", err)
	}
	var nodeDoc map[string]any
	if err := json.Unmarshal(nodeRaw, &nodeDoc); err != nil {
		t.Fatalf("unmarshal node json: %v", err)
	}
	if _, hasDevices := nodeDoc["devices"]; hasDevices {
		t.Errorf("node-only info --json must omit devices key: %s", nodeRaw)
	}
}

func TestInfoWatchDevicesAndAttachSSHNoReemit(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{})
	adminPK, adminKey := sessionKeyPair(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	defer pr.Close()
	sess := &watchSession{ctx: watchCtx{ctx: ctx}, pk: adminPK, w: pw}
	done := make(chan int, 1)
	go func() {
		defer pw.Close()
		done <- s.cmdInfo(sess, []string{"--json", "--watch"})
	}()

	lines := make(chan infoOutput, 8)
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			var out infoOutput
			if err := json.Unmarshal(sc.Bytes(), &out); err == nil {
				lines <- out
			}
		}
	}()

	// Initial snapshot has 1 device (self).
	select {
	case first := <-lines:
		if first.Devices == nil || len(*first.Devices) != 1 || !(*first.Devices)[0].Self {
			t.Fatalf("initial devices = %+v, want 1 self device", first.Devices)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial watch line")
	}

	// AttachSSH / detach without a room change must NOT re-emit a line.
	detach := s.Mesh.AttachSSH(adminKey)
	detach()
	select {
	case extra := <-lines:
		t.Fatalf("unexpected watch line after AttachSSH/detach: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}

	// Adding a device advances the room and re-emits.
	if _, err := s.Mesh.AddDevice(room.ID, testKey(t), "phone"); err != nil {
		t.Fatal(err)
	}
	select {
	case second := <-lines:
		if second.Devices == nil || len(*second.Devices) != 2 {
			t.Fatalf("after AddDevice: devices = %+v, want 2", second.Devices)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch line after AddDevice")
	}

	// Renaming a device re-emits.
	if _, err := s.Mesh.RenameDevice(room.ID, "phone", "iphone"); err != nil {
		t.Fatal(err)
	}
	select {
	case third := <-lines:
		found := false
		if third.Devices != nil {
			for _, d := range *third.Devices {
				if d.Name == "iphone" {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("after RenameDevice: devices = %+v, want iphone", third.Devices)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch line after RenameDevice")
	}

	// Revoking a device re-emits.
	if err := s.Mesh.RemoveDevice(room.ID, "iphone"); err != nil {
		t.Fatal(err)
	}
	select {
	case fourth := <-lines:
		if fourth.Devices == nil || len(*fourth.Devices) != 1 {
			t.Fatalf("after RemoveDevice: devices = %+v, want 1", fourth.Devices)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch line after RemoveDevice")
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("watch exit = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not exit on cancel")
	}
}

func TestMarshalInfoJSONPersistedHostKey(t *testing.T) {
	t.Parallel()
	const (
		sleepingKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISleepingHostKey"
		offlineKey  = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOfflineHostKey"
		persistedOn = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPersistedOnlineKey"
		liveOn      = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILiveLeaseHostKey"
	)
	admin := store.Device{Name: "admin", Key: "a"}
	sleepingNode := store.Node{Name: "now-box", Key: "s", HostKey: sleepingKey, Upstream: "now/sb-1"}
	offlineNode := store.Node{Name: "mac", Key: "m", HostKey: offlineKey}
	freshNode := store.Node{Name: "never-connected", Key: "f"}
	onlineNode := store.Node{Name: "gpu", Key: "g", HostKey: persistedOn}
	room := store.Room{
		ID:      "hazy-gecko-59",
		Devices: []store.Device{admin},
		Nodes:   []store.Node{onlineNode, offlineNode, freshNode, sleepingNode},
	}
	online := []mesh.NodeInfo{
		{Name: "gpu", Key: "g", Platform: "linux/amd64", HostKey: liveOn},
	}
	wakeable := func(m store.Node) bool {
		up, _ := m.UpstreamTarget()
		return up == "now"
	}

	b, err := marshalInfoJSONWithAgents(room, store.LookupResult{Room: room, Device: &admin}, online, nil, wakeable)
	if err != nil {
		t.Fatal(err)
	}

	var out infoOutput
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	byName := map[string]infoNode{}
	for _, n := range out.Nodes {
		byName[n.Name] = n
	}

	if got := byName["now-box"]; got.Status != nodeStatusSleeping || got.HostKey != sleepingKey {
		t.Errorf("sleeping node = %+v, want status=%q host_key=%q", got, nodeStatusSleeping, sleepingKey)
	}
	if got := byName["mac"]; got.Status != nodeStatusOffline || got.HostKey != offlineKey {
		t.Errorf("offline node = %+v, want status=%q host_key=%q", got, nodeStatusOffline, offlineKey)
	}
	if got := byName["gpu"]; got.Status != nodeStatusOnline || got.HostKey != liveOn {
		t.Errorf("online node = %+v, want status=%q host_key=%q", got, nodeStatusOnline, liveOn)
	}
	if got := byName["never-connected"]; got.Status != nodeStatusOffline || got.HostKey != "" {
		t.Errorf("never-connected node = %+v, want status=%q host_key empty", got, nodeStatusOffline)
	}
	// Verify omitempty: raw JSON for never-connected must not contain "host_key".
	var raw struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for _, n := range raw.Nodes {
		if n["name"] == "never-connected" {
			if _, present := n["host_key"]; present {
				t.Errorf("never-connected node unexpectedly serialized host_key: %v", n)
			}
		}
	}
}
