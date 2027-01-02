package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func decodeInfoByName(t *testing.T, raw []byte) (infoOutput, map[string]infoNode) {
	t.Helper()
	var out infoOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal infoOutput: %v\n%s", err, raw)
	}
	byName := make(map[string]infoNode, len(out.Nodes))
	for _, n := range out.Nodes {
		byName[n.Name] = n
	}
	return out, byName
}

func startInfoWatch(t *testing.T, s *Server, pk ssh.PublicKey) (lines <-chan infoOutput, cancel context.CancelFunc, done <-chan int) {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close() })
	ctx, cancelFn := context.WithCancel(t.Context())
	t.Cleanup(cancelFn)
	sess := &testSSHSession{ctx: newTestSSHContext(ctx, "tunn", pk, nil), pk: pk, w: pw}
	doneCh := make(chan int, 1)
	go func() {
		code := s.cmdInfo(sess, []string{"--json", "--watch"})
		_ = pw.Close()
		doneCh <- code
	}()
	lineCh := make(chan infoOutput, 8)
	go func() {
		defer close(lineCh)
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			var out infoOutput
			if err := json.Unmarshal(sc.Bytes(), &out); err != nil {
				t.Errorf("watch line not JSON: %v\n%s", err, sc.Text())
				return
			}
			lineCh <- out
		}
	}()
	return lineCh, cancelFn, doneCh
}

func nextWatchLine(t *testing.T, lines <-chan infoOutput, desc string) infoOutput {
	t.Helper()
	select {
	case out, ok := <-lines:
		if !ok {
			t.Fatalf("watch closed while waiting for %s", desc)
		}
		return out
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
		return infoOutput{}
	}
}

func TestWriteInfoFormatting(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Device{Name: "admin", Key: "a"}
	tinybox := store.Node{Name: "tinybox", Key: "t"}
	mac := store.Node{Name: "mac", Key: "m"}
	gpu := store.Node{Name: "gpu-1", Key: "g"}
	macbook := store.Node{Name: "macbook", Key: "m"}
	mini := store.Node{Name: "mini", Key: "x"}
	box := store.Node{Name: "box", Key: "b"}

	roomBasic := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{mac, tinybox}}
	roomSolo := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{mac}}
	roomNotes := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{gpu, mac}}
	roomTiny := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{tinybox}}
	roomNet := store.Room{ID: "amber-fox-42", Devices: []store.Device{admin}, Nodes: []store.Node{gpu, macbook, mini}}
	roomBox := store.Room{ID: "amber-fox-42", Devices: []store.Device{admin}, Nodes: []store.Node{box}}

	cases := []struct {
		name   string
		room   store.Room
		me     store.LookupResult
		online []mesh.NodeInfo
		notes  map[string]string
		want   string
	}{
		{
			name:   "admin_view",
			room:   roomBasic,
			me:     store.LookupResult{Room: roomBasic, Device: &admin},
			online: []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", Shell: "herdr"}},
			want:   "room hazy-gecko-59 · you are admin (1/2 online)\n\nmac       offline\n\ntinybox   linux/amd64      ssh tinybox.tunn\n",
		},
		{
			name:   "node_view",
			room:   roomBasic,
			me:     store.LookupResult{Room: roomBasic, Node: &tinybox},
			online: []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", Shell: "herdr"}},
			want:   "room hazy-gecko-59 · you are tinybox · nodes you can reach (0/1 online)\n\nmac   offline\n",
		},
		{
			name: "no_peers",
			room: roomSolo,
			me:   store.LookupResult{Room: roomSolo, Node: &mac},
			want: "room hazy-gecko-59 · you are mac · nodes you can reach\n\nnone\n",
		},
		{
			name:   "inline_notes",
			room:   roomNotes,
			me:     store.LookupResult{Room: roomNotes, Device: &admin},
			online: []mesh.NodeInfo{{Name: "gpu-1", Key: "g", Platform: "linux/amd64", Note: "gpu: training"}},
			notes:  map[string]string{"m": "laptop: light work"},
			want:   "room hazy-gecko-59 · you are admin (1/2 online)\n\ngpu-1   linux/amd64   gpu: training   ssh gpu-1.tunn\n\nmac     offline       laptop: light work\n",
		},
		{
			name: "long_note_wraps",
			room: roomTiny,
			me:   store.LookupResult{Room: roomTiny, Device: &admin},
			online: []mesh.NodeInfo{{
				Name: "tinybox", Key: "t", Platform: "linux/amd64",
				Note: "this is a remote computer california mostly used as a test box",
			}},
			want: "room hazy-gecko-59 · you are admin (1/1 online)\n\ntinybox   linux/amd64   ssh tinybox.tunn\n  this is a remote computer california mostly used as a test box\n",
		},
		{
			name: "net_column_with_region_nat_uptime",
			room: roomNet,
			me:   store.LookupResult{Room: roomNet, Device: &admin},
			online: []mesh.NodeInfo{
				{Name: "gpu-1", Key: "g", Platform: "linux/amd64", Note: "training box", Region: "sjc", NAT: "cone", Since: time.Now().Add(-73 * time.Hour)},
				{Name: "macbook", Key: "m", Platform: "darwin/arm64", Region: "sin", NAT: "symmetric", Since: time.Now().Add(-4*time.Hour - 30*time.Minute)},
			},
			notes: map[string]string{"x": "home server"},
			want:  "room amber-fox-42 · you are admin (2/3 online)\n\ngpu-1     linux/amd64    sjc · cone · up 3d        training box   ssh gpu-1.tunn\n\nmacbook   darwin/arm64   sin · symmetric · up 4h                  ssh macbook.tunn\n\nmini      offline                                  home server\n",
		},
		{
			name:   "net_column_no_region",
			room:   roomBox,
			me:     store.LookupResult{Room: roomBox, Device: &admin},
			online: []mesh.NodeInfo{{Name: "box", Key: "b", Platform: "linux/amd64", NAT: "cone", Since: time.Now().Add(-72 * time.Hour)}},
			want:   "room amber-fox-42 · you are admin (1/1 online)\n\nbox   linux/amd64   cone · up 3d      ssh box.tunn\n",
		},
		{
			name:   "net_column_omitted_for_legacy_node",
			room:   roomBox,
			me:     store.LookupResult{Room: roomBox, Device: &admin},
			online: []mesh.NodeInfo{{Name: "box", Key: "b", Platform: "linux/amd64"}},
			want:   "room amber-fox-42 · you are admin (1/1 online)\n\nbox   linux/amd64      ssh box.tunn\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			if tc.notes != nil {
				s.writeInfoWithNotes(&b, tc.room, tc.me, tc.online, tc.notes)
			} else {
				s.writeInfo(&b, tc.room, tc.me, tc.online)
			}
			if b.String() != tc.want {
				t.Errorf("%s:\n%s\nwant:\n%s", tc.name, b.String(), tc.want)
			}
		})
	}

	// Max-length note (240 runes) is shown in full, wrapped under its node.
	t.Run("max_length_note", func(t *testing.T) {
		note := strings.Repeat("x", store.MaxNote)
		var b bytes.Buffer
		s.writeInfo(&b, roomTiny, store.LookupResult{Room: roomTiny, Device: &admin}, []mesh.NodeInfo{
			{Name: "tinybox", Key: "t", Platform: "linux/amd64", Note: note},
		})
		var got []string
		for _, l := range strings.Split(b.String(), "\n") {
			if strings.HasPrefix(l, "  ") {
				got = append(got, l[2:])
			}
		}
		if joined := strings.Join(got, ""); joined != note {
			t.Errorf("full note not shown (%d/%d runes)", len([]rune(joined)), store.MaxNote)
		}
	})
}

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
	out, _ := decodeInfoByName(t, rawBytes)
	if out.Room != "hazy-gecko-59" || out.Self != "admin" || len(out.Nodes) != 2 || out.Nodes[0].Name != "mac" || out.Nodes[1].Name != "tinybox" {
		t.Fatalf("unexpected infoOutput: %+v", out)
	}
	if m := out.Nodes[0]; m.Status != nodeStatusOffline || m.Platform != "" || m.HostKey != "" || m.Region != "" || m.Since != nil || m.Note != fullNote {
		t.Fatalf("offline mac = %+v", m)
	}
	if tb := out.Nodes[1]; tb.Status != nodeStatusOnline || tb.Platform != "linux/amd64" || tb.HostKey != "ssh-ed25519 KEY" ||
		tb.NAT != "symmetric" || tb.Shell != "zellij attach -c tunn" || tb.Region != "sjc" || tb.Since == nil || !tb.Since.Equal(since) {
		t.Fatalf("online tinybox = %+v", tb)
	}
	raw := string(rawBytes)
	assertContainsAll(t, "info JSON", raw, `"region":"sjc"`, `"since":"2026-01-02T03:04:05Z"`)
	if strings.Contains(raw, `"region":""`) || strings.Contains(raw, `"since":null`) {
		t.Errorf("offline node must omit region/since:\n%s", raw)
	}

	// Empty optional fields (NAT, Shell) are omitted from JSON.
	var b bytes.Buffer
	if code := s.writeInfoJSON(&b, room, adminMe, []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64"}}); code != 0 {
		t.Fatalf("writeInfoJSON(minimal) = %d", code)
	}
	for _, omitted := range []string{`"nat"`, `"shell"`} {
		if strings.Contains(b.String(), omitted) {
			t.Errorf("empty field %s must be omitted:\n%s", omitted, b.String())
		}
	}

	// Node with no other nodes in the room gets [] (not null).
	soloRoom := store.Room{ID: "hazy-gecko-59", Devices: []store.Device{admin}, Nodes: []store.Node{mac}}
	b.Reset()
	if code := s.writeInfoJSON(&b, soloRoom, store.LookupResult{Room: soloRoom, Node: &mac}, nil); code != 0 {
		t.Fatalf("writeInfoJSON(solo) = %d", code)
	}
	if got := strings.TrimSpace(b.String()); got != `{"room":"hazy-gecko-59","self":"mac","nodes":[]}` {
		t.Fatalf("empty list = %s", got)
	}
}

func TestCmdInfoFlags(t *testing.T) {
	t.Parallel()
	s, roomID, adminPK, _ := newLocalMeshServer(t)
	gpuKey := testKey(t)
	mustAddNode(t, s, roomID, gpuKey, "gpu")
	connectFakeNode(t, s, gpuKey)
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(roomID)) == 1 })

	sess := &testSSHSession{pk: adminPK}
	if code := s.cmdInfo(sess, []string{"--json"}); code != 0 {
		t.Fatalf("cmdInfo --json = %d, stderr %s", code, sess.err.String())
	}
	out, _ := decodeInfoByName(t, []byte(strings.TrimSpace(sess.out.String())))
	if out.Room != roomID || out.Self == "" || len(out.Nodes) != 1 || out.Nodes[0].Name != "gpu" ||
		out.Nodes[0].Status != nodeStatusOnline || out.Nodes[0].Platform != "linux/amd64" || out.Nodes[0].HostKey != fakeNodeHostKey {
		t.Fatalf("info --json = %+v", out)
	}

	sess.out.Reset()
	if code := s.cmdInfo(sess, nil); code != 0 || !strings.Contains(sess.out.String(), "ssh gpu.tunn") {
		t.Fatalf("plain info = %d, %q", code, sess.out.String())
	}
	for _, bad := range [][]string{{"--bogus"}, {"--json", "extra"}} {
		if code := s.cmdInfo(sess, bad); code != 2 {
			t.Fatalf("cmdInfo(%v) = %d, want 2", bad, code)
		}
	}
}

func TestWriteInfoAndJSONAgents(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Device{Name: "admin", Key: testKey(t)}
	other := store.Device{Name: "other", Key: testKey(t)}
	adminFP, otherFP := admin.Fingerprint(), other.Fingerprint()

	room := store.Room{
		ID:      "hazy-gecko-59",
		Devices: []store.Device{admin, other},
		Nodes:   []store.Node{{Name: "box", Key: "b"}, {Name: "gpu", Key: "g"}, {Name: "mac", Key: "m"}},
	}
	online := []mesh.NodeInfo{
		{Name: "box", Key: "b", Platform: "linux/amd64"},
		{Name: "gpu", Key: "g", Platform: "linux/amd64"},
	}
	blobs := map[string]map[string]*proto.PresenceBlob{
		"g": {"agents": {CT: "ct-gpu", Sig: "sig-gpu", Keys: map[string]string{adminFP: "dek-for-admin", otherFP: "dek-for-other"}}},
		"b": {"agents": {CT: "ct-box", Sig: "sig-box", Keys: map[string]string{otherFP: "dek-box-other"}}},
		"m": {"agents": {CT: "ct-stale", Sig: "sig-stale", Keys: map[string]string{adminFP: "dek-stale"}}},
	}

	var b bytes.Buffer
	adminMe := store.LookupResult{Room: room, Device: &admin}
	s.writeInfo(&b, room, adminMe, online)
	if strings.Contains(b.String(), "agents:") {
		t.Errorf("plain info must not contain agents: line:\n%s", b.String())
	}

	rawBytes, err := marshalInfoJSONWithState(room, adminMe, online, blobs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, byName := decodeInfoByName(t, rawBytes)
	gpuBlob := byName["gpu"].Presence["agents"]
	if gpuBlob == nil || gpuBlob.CT != "ct-gpu" || gpuBlob.Sig != "sig-gpu" ||
		len(gpuBlob.Keys) != 1 || gpuBlob.Keys[adminFP] != "dek-for-admin" {
		t.Fatalf("gpu presence[agents] = %+v", gpuBlob)
	}
	if len(byName["box"].Presence) != 0 || len(byName["mac"].Presence) != 0 {
		t.Errorf("box/mac presence should be empty: box=%+v mac=%+v", byName["box"].Presence, byName["mac"].Presence)
	}
	raw := string(rawBytes)
	for _, forbidden := range []string{`"dek-for-other"`, `"ct-box"`, `"ct-stale"`} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("JSON leaked %s: %s", forbidden, raw)
		}
	}
}

func TestInfoJSONRelayField(t *testing.T) {
	t.Parallel()
	devKey, _ := syntheticSSHKey(t, 0x50)
	dev := store.Device{Name: "dev", Key: devKey}
	room := store.Room{
		ID:      "relay-room-1",
		Devices: []store.Device{dev},
		Nodes: []store.Node{
			{Name: "exit-node", Key: "k-exit"},
			{Name: "plain-node", Key: "k-plain"},
			{Name: "offline-node", Key: "k-off"},
		},
	}
	online := []mesh.NodeInfo{
		{Name: "exit-node", Key: "k-exit", Platform: "linux/amd64", Kinds: []string{proto.StreamSSH, proto.StreamRelay}},
		{Name: "plain-node", Key: "k-plain", Platform: "linux/amd64", Kinds: []string{proto.StreamSSH}},
	}
	raw, err := marshalInfoJSONWithState(room, store.LookupResult{Room: room, Device: &dev}, online, nil, nil, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithState: %v", err)
	}
	var parsed struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	byName := map[string]map[string]any{}
	for _, n := range parsed.Nodes {
		byName[n["name"].(string)] = n
	}
	if v, ok := byName["exit-node"]["relay"]; !ok || v != true {
		t.Errorf("exit-node relay = (%v, %v), want (true, true)", v, ok)
	}
	for _, name := range []string{"plain-node", "offline-node"} {
		if v, ok := byName[name]["relay"]; ok {
			t.Errorf("%s relay should be omitted, got %v", name, v)
		}
	}
}

// Not t.Parallel(): mutates package-level infoWatchCoalesce.
func TestCmdInfoWatch(t *testing.T) {
	origCoalesce := infoWatchCoalesce
	infoWatchCoalesce = 10 * time.Millisecond
	t.Cleanup(func() { infoWatchCoalesce = origCoalesce })

	s, roomID, adminPK, adminKey := newLocalMeshServer(t)
	gpuKey := testKey(t)
	mustAddNode(t, s, roomID, gpuKey, "gpu")
	_, ctrl := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: []string{proto.StreamSSH},
	})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(roomID)) == 1 })

	lines, cancel, done := startInfoWatch(t, s, adminPK)
	first := nextWatchLine(t, lines, "initial watch line")
	if len(first.Nodes) != 1 || len(first.Nodes[0].Presence) != 0 {
		t.Fatalf("first watch line = %+v, want 1 online node with empty presence", first)
	}

	select {
	case l := <-lines:
		t.Fatalf("unexpected second line before change: %+v", l)
	case <-time.After(80 * time.Millisecond):
	}

	adminFP := store.Device{Key: adminKey}.Fingerprint()
	if err := ctrl.Send(proto.Msg{
		Type: proto.TypePresence,
		Key:  "agents",
		Seq:  1,
		Blob: &proto.PresenceBlob{
			CT: "ct-watch-1", Sig: "sig-watch-1",
			Keys: map[string]string{adminFP: "dek-admin", "SHA256:other": "dek-other"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	second := nextWatchLine(t, lines, "second watch line after presence change")
	wBlob := second.Nodes[0].Presence["agents"]
	if len(second.Nodes) != 1 || wBlob == nil ||
		wBlob.CT != "ct-watch-1" ||
		len(wBlob.Keys) != 1 || wBlob.Keys[adminFP] != "dek-admin" {
		t.Fatalf("second watch line = %+v", second)
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("watch exit code = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not exit on cancel")
	}
}

func TestBuildInfoClientAndJSON(t *testing.T) {
	t.Parallel()
	const shaA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const shaB = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

	for _, tc := range []struct {
		name    string
		node    mesh.NodeInfo
		wantNil bool
	}{
		{"nil_client", mesh.NodeInfo{}, true},
		{"empty_client", mesh.NodeInfo{Client: &proto.ClientBuild{}}, true},
		{"with_commit", mesh.NodeInfo{Client: &proto.ClientBuild{Commit: "c3ce62f339ca", SHA256: shaA}}, false},
		{"sha256_only", mesh.NodeInfo{Client: &proto.ClientBuild{SHA256: shaB}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if ic := buildInfoClient(tc.node); (ic == nil) != tc.wantNil {
				t.Errorf("buildInfoClient() = %+v, wantNil=%v", ic, tc.wantNil)
			}
		})
	}

	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Device{Name: "admin", Key: "a"}
	room := store.Room{
		ID:      "amber-fox-42",
		Devices: []store.Device{admin},
		Nodes:   []store.Node{{Name: "box-a", Key: "ka"}, {Name: "box-b", Key: "kb"}, {Name: "box-c", Key: "kc"}, {Name: "box-d", Key: "kd"}},
	}
	adminMe := store.LookupResult{Room: room, Device: &admin}
	online := []mesh.NodeInfo{
		{Name: "box-a", Key: "ka", Platform: "linux/amd64", Client: &proto.ClientBuild{Version: "v1.0.0", Commit: "c3ce62f339ca", SHA256: shaA}},
		{Name: "box-b", Key: "kb", Platform: "linux/amd64", Client: &proto.ClientBuild{SHA256: shaB}},
		{Name: "box-c", Key: "kc", Platform: "darwin/arm64"},
	}

	var b bytes.Buffer
	s.writeInfo(&b, room, adminMe, online)
	want := "room amber-fox-42 · you are admin (3/4 online)\n\nbox-a   linux/amd64       ssh box-a.tunn\n\nbox-b   linux/amd64       ssh box-b.tunn\n\nbox-c   darwin/arm64      ssh box-c.tunn\n\nbox-d   offline\n"
	if b.String() != want {
		t.Errorf("client build info:\n%s\nwant:\n%s", b.String(), want)
	}

	b.Reset()
	if code := s.writeInfoJSON(&b, room, adminMe, online); code != 0 {
		t.Fatalf("writeInfoJSON = %d", code)
	}
	_, byName := decodeInfoByName(t, b.Bytes())
	if c := byName["box-a"].Client; c == nil || c.Version != "v1.0.0" || c.Commit != "c3ce62f339ca" || c.SHA256 != shaA {
		t.Errorf("box-a client = %+v", c)
	}
	if c := byName["box-b"].Client; c == nil || c.Commit != "" || c.SHA256 != shaB {
		t.Errorf("box-b client = %+v", c)
	}
	if byName["box-c"].Client != nil || byName["box-d"].Client != nil {
		t.Errorf("legacy/offline clients should be nil: c=%+v d=%+v", byName["box-c"].Client, byName["box-d"].Client)
	}
}

// Not t.Parallel(): mutates package-level infoWatchCoalesce.
func TestInfoRestrictedNode(t *testing.T) {
	origCoalesce := infoWatchCoalesce
	infoWatchCoalesce = 10 * time.Millisecond
	t.Cleanup(func() { infoWatchCoalesce = origCoalesce })

	s, roomID, _, adminKey := newLocalMeshServer(t)
	sandboxPK, sandboxKey := sessionKeyPair(t)
	gpuKey := testKey(t)
	mustAddNode(t, s, roomID, sandboxKey, "sandbox")
	mustAddNode(t, s, roomID, gpuKey, "gpu")
	if _, err := s.Mesh.SetNodeRestricted(roomID, "sandbox", true); err != nil {
		t.Fatal(err)
	}

	r, _, _ := s.Mesh.Store.Room(roomID)
	sandboxRes, _, _ := s.Mesh.Store.Lookup(sandboxKey)
	adminRes, _, _ := s.Mesh.Store.Lookup(adminKey)
	online := []mesh.NodeInfo{
		{Name: "sandbox", Key: sandboxKey, Platform: "linux/amd64"},
		{Name: "gpu", Key: gpuKey, Platform: "linux/amd64"},
	}

	// 1. Restricted node-only caller sees ONLY itself in text and JSON.
	var textBuf bytes.Buffer
	s.writeInfo(&textBuf, r, sandboxRes, online)
	if !strings.Contains(textBuf.String(), "sandbox") || strings.Contains(textBuf.String(), "gpu") {
		t.Errorf("restricted node text info:\n%s", textBuf.String())
	}
	raw, err := marshalInfoJSONWithState(r, sandboxRes, online, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	restrictedOut, _ := decodeInfoByName(t, raw)
	if len(restrictedOut.Nodes) != 1 || restrictedOut.Nodes[0].Name != "sandbox" || !restrictedOut.Nodes[0].Restricted {
		t.Fatalf("restricted JSON = %+v", restrictedOut.Nodes)
	}

	// 2. Admin sees all nodes; restricted omitted on unrestricted gpu.
	adminRaw, err := marshalInfoJSONWithState(r, adminRes, online, nil, nil, nil)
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
		if n["name"] == "sandbox" && n["restricted"] != true {
			t.Errorf("sandbox restricted = %v, want true", n["restricted"])
		}
		if n["name"] == "gpu" {
			if _, present := n["restricted"]; present {
				t.Errorf("unrestricted gpu should omit restricted key")
			}
		}
	}

	// 3. info --watch for restricted node streams only itself.
	lines, cancel, done := startInfoWatch(t, s, sandboxPK)
	watchOut := nextWatchLine(t, lines, "restricted watch line")
	if len(watchOut.Nodes) != 1 || watchOut.Nodes[0].Name != "sandbox" || !watchOut.Nodes[0].Restricted {
		t.Fatalf("watchInfo for restricted node = %+v", watchOut.Nodes)
	}
	cancel()
	<-done

	// 4. Dual-key caller (Device + Restricted Node) keeps full device access.
	mustAddDevice(t, s, roomID, sandboxKey, "sandbox")
	rDual, _, _ := s.Mesh.Store.Room(roomID)
	dualRes, _, _ := s.Mesh.Store.Lookup(sandboxKey)
	textBuf.Reset()
	s.writeInfo(&textBuf, rDual, dualRes, online)
	if !strings.Contains(textBuf.String(), "sandbox") || !strings.Contains(textBuf.String(), "gpu") {
		t.Errorf("dual-key text info:\n%s", textBuf.String())
	}
	dualRaw, err := marshalInfoJSONWithState(rDual, dualRes, online, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if dualOut, _ := decodeInfoByName(t, dualRaw); len(dualOut.Nodes) != 2 {
		t.Fatalf("dual-key JSON nodes = %+v, want 2", dualOut.Nodes)
	}
}

func TestInfoStatus(t *testing.T) {
	t.Parallel()
	nowURL, _ := url.Parse("http://now.internal")
	s := &Server{
		Public: ParsePublic("tunn.sh"),
		execUpstreams: map[string]*ExecUpstream{
			"now":     {URL: nowURL, Caps: map[string]bool{ExecCapOIDC: true, ExecCapTouch: true, ExecCapAmp: true}},
			"notouch": {URL: nowURL, Caps: map[string]bool{ExecCapAmp: true}},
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
	_, byName := decodeInfoByName(t, raw)
	want := map[string]string{
		"now-sleep": nodeStatusSleeping, "now-handle-sleep": nodeStatusSleeping, "renamed-sleep": nodeStatusSleeping,
		"notouch-off": nodeStatusOffline, "rig-unconfigured": nodeStatusOffline, "now-awake": nodeStatusOnline,
		"plain-off": nodeStatusOffline, "plain-on": nodeStatusOnline,
	}
	for name, exp := range want {
		if got, ok := byName[name]; !ok || got.Status != exp {
			t.Errorf("node %q: got (%+v, ok=%v), want status=%q", name, got, ok, exp)
		}
	}

	var rawMap struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatal(err)
	}
	for _, n := range rawMap.Nodes {
		name := n["name"].(string)
		if val, ok := n["status"]; !ok || val != want[name] {
			t.Errorf("raw %s status = (%v, %v), want %q", name, val, ok, want[name])
		}
		for _, legacy := range []string{"online", "wakeable"} {
			if _, has := n[legacy]; has {
				t.Errorf("node %s must not emit legacy %q", name, legacy)
			}
		}
	}

	var textBuf bytes.Buffer
	s.writeInfo(&textBuf, room, me, online)
	for _, line := range strings.Split(textBuf.String(), "\n") {
		switch {
		case strings.HasPrefix(line, "now-sleep "):
			if !strings.Contains(line, "sleeping") || !strings.Contains(line, "ssh now-sleep.tunn") {
				t.Errorf("now-sleep line = %q", line)
			}
		case strings.HasPrefix(line, "rig-unconfigured "), strings.HasPrefix(line, "plain-off "):
			if !strings.Contains(line, "offline") || strings.Contains(line, "ssh ") {
				t.Errorf("offline line = %q", line)
			}
		}
	}
}

func TestInfoJSONDevicesField(t *testing.T) {
	t.Parallel()
	dev1PK, dev1Key := sessionKeyPair(t)
	_, dev2Key := sessionKeyPair(t)
	_, nodeKey := sessionKeyPair(t)

	dev1 := store.Device{Name: "laptop", Key: dev1Key, Added: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	dev2 := store.Device{Name: "phone", Key: dev2Key, Added: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	nd := store.Node{Name: "gpu", Key: nodeKey}
	room := store.Room{ID: "calm-otter-42", Devices: []store.Device{dev1, dev2}, Nodes: []store.Node{nd}}

	raw, err := marshalInfoJSONWithState(room, store.LookupResult{Room: room, Device: &dev1}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	devsRaw, ok := doc["devices"].([]any)
	if !ok || len(devsRaw) != 2 {
		t.Fatalf("devices = %#v, want 2 elements", doc["devices"])
	}
	for i, item := range devsRaw {
		m := item.(map[string]any)
		if len(m) != 4 {
			t.Errorf("devices[%d] keys = %v, want 4", i, m)
		}
		for _, k := range []string{"name", "fingerprint", "self", "added"} {
			if _, ok := m[k]; !ok {
				t.Errorf("devices[%d] missing %q", i, k)
			}
		}
		for _, forbidden := range []string{"online", "last_seen"} {
			if _, ok := m[forbidden]; ok {
				t.Errorf("devices[%d] must not contain %q", i, forbidden)
			}
		}
	}
	if devsRaw[0].(map[string]any)["self"] != true || devsRaw[1].(map[string]any)["self"] != false ||
		devsRaw[0].(map[string]any)["fingerprint"] != fingerprint(dev1PK) {
		t.Errorf("unexpected devices fields: %#v", devsRaw)
	}

	nodeRaw, err := marshalInfoJSONWithState(room, store.LookupResult{Room: room, Node: &nd}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var nodeDoc map[string]any
	if err := json.Unmarshal(nodeRaw, &nodeDoc); err != nil {
		t.Fatal(err)
	}
	if _, hasDevices := nodeDoc["devices"]; hasDevices {
		t.Errorf("node-only info --json must omit devices: %s", nodeRaw)
	}
}

func TestInfoWatchDevicesAndAttachSSHNoReemit(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{})
	adminPK, adminKey := sessionKeyPair(t)
	room := mustCreateRoom(t, s, adminKey)

	lines, cancel, done := startInfoWatch(t, s, adminPK)
	first := nextWatchLine(t, lines, "initial snapshot")
	if first.Devices == nil || len(*first.Devices) != 1 || !(*first.Devices)[0].Self {
		t.Fatalf("initial devices = %+v, want 1 self device", first.Devices)
	}

	// AttachSSH / detach without a room change must NOT re-emit.
	detach := s.Mesh.AttachSSH(adminKey)
	detach()
	select {
	case extra := <-lines:
		t.Fatalf("unexpected watch line after AttachSSH/detach: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}

	mustAddDevice(t, s, room.ID, testKey(t), "phone")
	if second := nextWatchLine(t, lines, "AddDevice"); second.Devices == nil || len(*second.Devices) != 2 {
		t.Fatalf("after AddDevice: %+v", second.Devices)
	}
	if _, err := s.Mesh.RenameDevice(room.ID, "phone", "iphone"); err != nil {
		t.Fatal(err)
	}
	third := nextWatchLine(t, lines, "RenameDevice")
	found := false
	if third.Devices != nil {
		for _, d := range *third.Devices {
			if d.Name == "iphone" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("after RenameDevice: %+v, want iphone", third.Devices)
	}
	if err := s.Mesh.RemoveDevice(room.ID, "iphone"); err != nil {
		t.Fatal(err)
	}
	if fourth := nextWatchLine(t, lines, "RemoveDevice"); fourth.Devices == nil || len(*fourth.Devices) != 1 {
		t.Fatalf("after RemoveDevice: %+v", fourth.Devices)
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
	room := store.Room{
		ID:      "hazy-gecko-59",
		Devices: []store.Device{admin},
		Nodes: []store.Node{
			{Name: "gpu", Key: "g", HostKey: persistedOn},
			{Name: "mac", Key: "m", HostKey: offlineKey},
			{Name: "never-connected", Key: "f"},
			{Name: "now-box", Key: "s", HostKey: sleepingKey, Upstream: "now/sb-1"},
		},
	}
	online := []mesh.NodeInfo{{Name: "gpu", Key: "g", Platform: "linux/amd64", HostKey: liveOn}}
	wakeable := func(m store.Node) bool { up, _ := m.UpstreamTarget(); return up == "now" }

	b, err := marshalInfoJSONWithState(room, store.LookupResult{Room: room, Device: &admin}, online, nil, nil, wakeable)
	if err != nil {
		t.Fatal(err)
	}
	_, byName := decodeInfoByName(t, b)
	for name, want := range map[string]struct{ status, key string }{
		"now-box":         {nodeStatusSleeping, sleepingKey},
		"mac":             {nodeStatusOffline, offlineKey},
		"gpu":             {nodeStatusOnline, liveOn},
		"never-connected": {nodeStatusOffline, ""},
	} {
		if got := byName[name]; got.Status != want.status || got.HostKey != want.key {
			t.Errorf("%s = (%q, %q), want (%q, %q)", name, got.Status, got.HostKey, want.status, want.key)
		}
	}
	var raw struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for _, n := range raw.Nodes {
		if n["name"] == "never-connected" {
			if _, present := n["host_key"]; present {
				t.Errorf("never-connected unexpectedly serialized host_key: %v", n)
			}
		}
	}
}

func TestInfoJSONExpiresAt(t *testing.T) {
	t.Parallel()
	admin := store.Device{Name: "admin", Key: "a"}
	exp := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	wantRFC3339 := exp.Format(time.RFC3339)
	room := store.Room{
		ID:      "calm-otter-42",
		Devices: []store.Device{admin},
		Nodes: []store.Node{
			{Name: "ci-123", Key: "c", Restricted: true, ExpiresAt: &exp},
			{Name: "workstation-a", Key: "w"},
		},
	}
	b, err := marshalInfoJSONWithState(room, store.LookupResult{Room: room, Device: &admin}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, byName := decodeInfoByName(t, b)
	if byName["ci-123"].ExpiresAt == nil || !byName["ci-123"].ExpiresAt.Equal(exp) {
		t.Fatalf("ci-123 ExpiresAt = %v, want %v", byName["ci-123"].ExpiresAt, exp)
	}
	if byName["workstation-a"].ExpiresAt != nil {
		t.Fatalf("workstation-a ExpiresAt = %v, want nil", byName["workstation-a"].ExpiresAt)
	}

	var raw struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for _, n := range raw.Nodes {
		switch n["name"] {
		case "workstation-a":
			if _, present := n["expires_at"]; present {
				t.Errorf("persistent node unexpectedly serialized expires_at: %v", n)
			}
		case "ci-123":
			if got, ok := n["expires_at"].(string); !ok || got != wantRFC3339 {
				t.Errorf("ci-123 expires_at = %#v, want %s", n["expires_at"], wantRFC3339)
			}
		}
	}
}
