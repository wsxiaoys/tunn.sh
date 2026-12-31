package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"

	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func mustRunSSHJSON[T any](t *testing.T, c *gossh.Client, cmd string) T {
	t.Helper()
	out := mustRunSSH(t, c, cmd)
	var v T
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &v); err != nil {
		t.Fatalf("unmarshal %q: %v (%q)", cmd, err, out)
	}
	return v
}

func startClaimAsync(t *testing.T, s *Server, secret string, claim pair.Claim) <-chan error {
	t.Helper()
	pending := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, err := s.Pair.Claim(context.Background(), secret, claim, func(string) { close(pending) })
		done <- err
	}()
	<-pending
	return done
}

// ── Room, Device, Node & Invite SSH CLI ────────────────────────────────────

func TestRoomCreateAndClose(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	signer, _ := mintSigner(t)
	c := dialSSH(t, addr, signer)

	if out, stderr, code := runSSH(t, c, "room create --name BAD_NAME"); code != 1 || out != "" || !strings.Contains(stderr, store.ErrBadName.Error()) {
		t.Fatalf("room create bad name = (%d, %q, %q)", code, out, stderr)
	}

	type roomCreateResp struct {
		Room string `json:"room"`
		Self string `json:"self"`
		Rev  uint64 `json:"rev"`
	}
	created := mustRunSSHJSON[roomCreateResp](t, c, "room create --name laptop --json")
	if created.Room == "" || created.Self != "laptop" || created.Rev < 1 {
		t.Fatalf("room create json = %+v", created)
	}

	if out, stderr, code := runSSH(t, c, "room create --json"); code != 1 || out != "" || !strings.Contains(stderr, store.ErrRoomCreated.Error()) {
		t.Fatalf("second room create = (%d, %q, %q)", code, out, stderr)
	}
	if out, stderr, code := runSSH(t, c, "room close"); code != 2 || out != "" || !strings.Contains(stderr, "--confirm") {
		t.Fatalf("room close no confirm = (%d, %q, %q)", code, out, stderr)
	}
	if out, stderr, code := runSSH(t, c, "room close --confirm wrong-room-id"); code != 1 || out != "" || !strings.Contains(stderr, created.Room) {
		t.Fatalf("room close wrong confirm = (%d, %q, %q)", code, out, stderr)
	}

	nodeSigner, nodeKey := mintSigner(t)
	mustAddNode(t, s, created.Room, nodeKey, "worker")
	cNode := dialSSH(t, addr, nodeSigner)
	if out, stderr, code := runSSH(t, cNode, "room close --confirm "+created.Room); code != 1 || out != "" || !strings.Contains(stderr, "only a device key") {
		t.Fatalf("node-only room close = (%d, %q, %q)", code, out, stderr)
	}
	unknownSigner, _ := mintSigner(t)
	cUnk := dialSSH(t, addr, unknownSigner)
	if out, stderr, code := runSSH(t, cUnk, "room close --confirm "+created.Room); code != 1 || out != "" || !strings.Contains(stderr, "permission denied") {
		t.Fatalf("unknown key room close = (%d, %q, %q)", code, out, stderr)
	}

	closed := mustRunSSHJSON[struct {
		Room   string `json:"room"`
		Closed bool   `json:"closed"`
	}](t, c, "room close --confirm "+created.Room+" --json")
	if closed.Room != created.Room || !closed.Closed {
		t.Fatalf("room close json = %+v", closed)
	}

	recreated := mustRunSSHJSON[roomCreateResp](t, c, "room create --json")
	if recreated.Room == "" || recreated.Room == created.Room || recreated.Self == "" || recreated.Rev != 1 {
		t.Fatalf("recreated json = %+v", recreated)
	}
}

func TestRoomCreateRateLimit(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{})
	s.roomCreateLimiter = newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP: rate.Every(time.Hour), burstPerIP: 2, rateGlobal: rate.Every(time.Second), burstGlobal: 10,
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	for i := range 2 {
		signer, _ := mintSigner(t)
		mustRunSSH(t, dialSSH(t, addr, signer), "room create --json")
		_ = i
	}
	signer3, _ := mintSigner(t)
	if out, stderr, code := runSSH(t, dialSSH(t, addr, signer3), "room create --json"); code != 1 || out != "" || !strings.Contains(stderr, "too many rooms created recently") {
		t.Fatalf("rate-limited room create = (%d, %q, %q)", code, out, stderr)
	}
}

func TestDeviceCommandsCRUD(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	ownerSigner, ownerKey := mintSigner(t)
	room := mustCreateRoom(t, s, ownerKey)
	ownerName := room.Devices[0].Name
	nodeSigner, nodeKey := mintSigner(t)
	mustAddNode(t, s, room.ID, nodeKey, "worker")
	unknownSigner, _ := mintSigner(t)
	c := dialSSH(t, addr, ownerSigner)

	if out, stderr, code := runSSH(t, c, "device revoke "+ownerName); code != 1 || out != "" || !strings.Contains(stderr, "close the room") {
		t.Fatalf("revoke last device = (%d, %q, %q)", code, out, stderr)
	}
	k1 := testKey(t)
	if out, stderr, code := runSSH(t, c, "device add --key "+k1+" --name BAD_NAME"); code != 1 || out != "" || !strings.Contains(stderr, store.ErrBadName.Error()) {
		t.Fatalf("device add bad name = (%d, %q, %q)", code, out, stderr)
	}
	if out, stderr, code := runSSH(t, c, "device add --key "+k1+" --name "+ownerName); code != 1 || out != "" || !strings.Contains(stderr, store.ErrNameTaken.Error()) {
		t.Fatalf("device add taken name = (%d, %q, %q)", code, out, stderr)
	}

	added := mustRunSSHJSON[deviceJSON](t, c, "device add --key "+k1+" --name phone --json")
	if added.Name != "phone" || added.Fingerprint == "" {
		t.Fatalf("device add json = %+v", added)
	}

	k2 := testKey(t)
	out, stderr, code := runSSHInput(t, c, "device add --name tablet --json", strings.NewReader(k2+"\n"))
	if code != 0 || stderr != "" {
		t.Fatalf("device add stdin = (%d, %q, %q)", code, out, stderr)
	}
	var added2 deviceJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &added2); err != nil || added2.Name != "tablet" {
		t.Fatalf("device add stdin = (%+v, %v)", added2, err)
	}

	if out, stderr, code := runSSH(t, c, "device edit phone"); code != 2 || out != "" || !strings.Contains(stderr, "--name") {
		t.Fatalf("device edit no --name = (%d, %q, %q)", code, out, stderr)
	}
	if edited := mustRunSSHJSON[deviceJSON](t, c, "device edit phone --name iphone --json"); edited.Name != "iphone" {
		t.Fatalf("device edit json = %+v", edited)
	}
	rBeforeNoOp, _, _ := s.Mesh.Store.Room(room.ID)
	if out, stderr, code := runSSH(t, c, "device edit iphone --name iphone"); code != 0 || stderr != "" || out != "updated iphone\n" {
		t.Fatalf("device edit no-op = (%d, %q, %q), want (0, %q, %q)", code, out, stderr, "", "updated iphone\n")
	}
	if rAfterNoOp, _, _ := s.Mesh.Store.Room(room.ID); rAfterNoOp.Rev != rBeforeNoOp.Rev {
		t.Fatalf("device edit no-op bumped Room.Rev: %d -> %d", rBeforeNoOp.Rev, rAfterNoOp.Rev)
	}
	rev := mustRunSSHJSON[struct {
		Name    string `json:"name"`
		Revoked bool   `json:"revoked"`
	}](t, c, "device revoke iphone --json")
	if rev.Name != "iphone" || !rev.Revoked {
		t.Fatalf("device revoke json = %+v", rev)
	}

	cNode, cUnk := dialSSH(t, addr, nodeSigner), dialSSH(t, addr, unknownSigner)
	for _, cmd := range []string{"device add --key " + testKey(t) + " --name d", "device edit tablet --name d2", "device revoke tablet"} {
		if _, _, code := runSSH(t, cNode, cmd); code != 1 {
			t.Errorf("node-only %q = %d, want 1", cmd, code)
		}
		if _, _, code := runSSH(t, cUnk, cmd); code != 1 {
			t.Errorf("unknown %q = %d, want 1", cmd, code)
		}
	}
}

func TestInviteCommands(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	ownerSigner, ownerKey := mintSigner(t)
	room := mustCreateRoom(t, s, ownerKey)
	otherSigner, otherKey := mintSigner(t)
	mustCreateRoom(t, s, otherKey)
	nodeSigner, nodeKey := mintSigner(t)
	mustAddNode(t, s, room.ID, nodeKey, "worker")
	unknownSigner, _ := mintSigner(t)

	c := dialSSH(t, addr, ownerSigner)
	cOther, cNode, cUnk := dialSSH(t, addr, otherSigner), dialSSH(t, addr, nodeSigner), dialSSH(t, addr, unknownSigner)

	for _, cmd := range []string{"invite create", "invite create --kind bogus"} {
		if _, _, code := runSSH(t, c, cmd); code != 2 {
			t.Errorf("%q = %d, want 2", cmd, code)
		}
	}

	type inviteCreateResp struct {
		Secret    string    `json:"secret"`
		Kind      pair.Kind `json:"kind"`
		Code      string    `json:"code"`
		Link      string    `json:"link"`
		Command   string    `json:"command"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	type inviteStatusResp struct {
		Secret string    `json:"secret"`
		Kind   pair.Kind `json:"kind"`
		State  string    `json:"state"`
		Claim  *struct {
			Fingerprint string `json:"fingerprint"`
			Label       string `json:"label"`
		} `json:"claim"`
		Name string `json:"name"`
	}

	// 1. Node invite lifecycle.
	nodeInv := mustRunSSHJSON[inviteCreateResp](t, c, "invite create --kind node --json")
	if nodeInv.Kind != pair.KindNode || len(nodeInv.Code) != 11 || nodeInv.Code[5] != '-' || nodeInv.Link != "" || !strings.Contains(nodeInv.Command, "connect --code "+nodeInv.Code+" | sh") {
		t.Fatalf("node invite = %+v", nodeInv)
	}
	typedCode := strings.ToLower(nodeInv.Code)
	if st := mustRunSSHJSON[inviteStatusResp](t, c, "invite status "+typedCode+" --json"); st.State != pair.StateWaiting || st.Claim != nil || st.Name != "" {
		t.Fatalf("waiting status = %+v", st)
	}
	if _, stderr, code := runSSH(t, c, "invite approve "+typedCode); code != 1 || !strings.Contains(stderr, "nothing is waiting") {
		t.Fatalf("approve waiting = (%d, %q)", code, stderr)
	}

	claimDone := startClaimAsync(t, s, typedCode, pair.Claim{
		Kind: pair.KindNode, Key: testKey(t), Fingerprint: "SHA256:joinfp", Label: "suggested-box",
	})
	if st := mustRunSSHJSON[inviteStatusResp](t, c, "invite status "+typedCode+" --json"); st.State != pair.StatePending || st.Claim == nil || st.Claim.Fingerprint != "SHA256:joinfp" || st.Claim.Label != "suggested-box" {
		t.Fatalf("pending status = %+v", st)
	}

	for name, cl := range map[string]*gossh.Client{"foreign": cOther, "node-only": cNode, "unknown": cUnk} {
		for _, sub := range []string{"status", "approve", "deny", "cancel"} {
			if _, _, code := runSSH(t, cl, "invite "+sub+" "+typedCode); code != 1 {
				t.Errorf("%s invite %s = %d, want 1", name, sub, code)
			}
		}
	}

	approved := mustRunSSHJSON[struct {
		Kind        pair.Kind `json:"kind"`
		Name        string    `json:"name"`
		Fingerprint string    `json:"fingerprint"`
	}](t, c, "invite approve "+typedCode+" --name gpu-box --restricted --json")
	if approved.Kind != pair.KindNode || approved.Name != "gpu-box" || approved.Fingerprint != "SHA256:joinfp" {
		t.Fatalf("approve json = %+v", approved)
	}
	if err := <-claimDone; err != nil {
		t.Fatalf("claim err = %v", err)
	}
	r, _, _ := s.Mesh.Store.Room(room.ID)
	if nd, ok := r.Node("gpu-box"); !ok || !nd.Restricted {
		t.Fatalf("enrolled node = (%+v, %v), want restricted gpu-box", nd, ok)
	}
	if st := mustRunSSHJSON[inviteStatusResp](t, c, "invite status "+typedCode+" --json"); st.State != pair.StateApproved || st.Name != "gpu-box" {
		t.Fatalf("approved status = %+v", st)
	}

	// 2. Device invite lifecycle.
	devInv := mustRunSSHJSON[inviteCreateResp](t, c, "invite create --kind device --json")
	if devInv.Kind != pair.KindDevice || devInv.Secret == "" || !strings.HasPrefix(devInv.Link, s.AppURL) || devInv.Code != "" || devInv.Command != "" {
		t.Fatalf("device invite = %+v", devInv)
	}
	altSecret := strings.ToUpper(devInv.Secret)
	if altSecret == devInv.Secret {
		altSecret = strings.ToLower(devInv.Secret)
	}
	if _, _, code := runSSH(t, c, "invite status "+altSecret); code != 1 {
		t.Fatalf("wrong-case device secret status = %d, want 1", code)
	}
	// Node invite approve defaults to Restricted: true when omitted,
	// supports --restricted=true, and allows --restricted=false to opt out.
	for _, tc := range []struct {
		name           string
		flags          string
		wantRestricted bool
	}{
		{"default-box", "", true},
		{"explicit-true-box", " --restricted=true", true},
		{"explicit-false-box", " --restricted=false", false},
	} {
		l := s.Pair.Create(room.ID, pair.KindNode)
		done := startClaimAsync(t, s, l.Secret, pair.Claim{
			Kind: pair.KindNode, Key: testKey(t), Fingerprint: "SHA256:" + tc.name, Label: tc.name,
		})
		mustRunSSH(t, c, "invite approve "+l.Secret+tc.flags+" --json")
		if err := <-done; err != nil {
			t.Fatalf("claim %s err = %v", tc.name, err)
		}
		r, _, _ = s.Mesh.Store.Room(room.ID)
		if nd, ok := r.Node(tc.name); !ok || nd.Restricted != tc.wantRestricted {
			t.Fatalf("node %s = (%+v, %v), want Restricted=%v", tc.name, nd, ok, tc.wantRestricted)
		}
	}

	for _, flag := range []string{"--restricted", "--restricted=true", "--restricted=false"} {
		if _, _, code := runSSH(t, c, "invite approve "+devInv.Secret+" "+flag); code != 2 {
			t.Fatalf("device invite %s = %d, want 2", flag, code)
		}
	}

	devDone := startClaimAsync(t, s, devInv.Secret, pair.Claim{
		Kind: pair.KindDevice, Key: testKey(t), Fingerprint: "SHA256:devfp", Label: "iphone-app",
	})
	mustRunSSH(t, c, "invite approve "+devInv.Secret+" --json")
	if err := <-devDone; err != nil {
		t.Fatalf("device claim err = %v", err)
	}

	// Explicit --name validation on device invite approve.
	dl2 := s.Pair.Create(room.ID, pair.KindDevice)
	devDone2 := startClaimAsync(t, s, dl2.Secret, pair.Claim{
		Kind: pair.KindDevice, Key: testKey(t), Fingerprint: "SHA256:devfp2", Label: "ipad",
	})
	if _, stderr, code := runSSH(t, c, "invite approve "+dl2.Secret+" --name BAD_NAME"); code != 1 || !strings.Contains(stderr, store.ErrBadName.Error()) {
		t.Fatalf("device approve bad --name = (%d, %q)", code, stderr)
	}
	if out := mustRunSSH(t, c, "invite approve "+dl2.Secret+" --name ipad-pro --json"); !strings.Contains(out, `"name":"ipad-pro"`) {
		t.Fatalf("device approve explicit --name = %q", out)
	}
	if err := <-devDone2; err != nil {
		t.Fatalf("device claim 2 err = %v", err)
	}

	if out, stderr, code := runSSH(t, c, "invite status --bogus"); code != 2 || out != "" || !strings.Contains(stderr, "unknown flag --bogus") {
		t.Fatalf("invite status --bogus = (%d, %q, %q)", code, out, stderr)
	}

	// 3. Deny, cancel, and first-decision-wins errors.
	dl := s.Pair.Create(room.ID, pair.KindDevice)
	if out := mustRunSSH(t, c, "invite deny "+dl.Secret+" --json"); !strings.Contains(out, `"state":"denied"`) {
		t.Fatalf("invite deny = %q", out)
	}
	if out := mustRunSSH(t, c, "invite status "+dl.Secret+" --json"); !strings.Contains(out, `"state":"denied"`) {
		t.Fatalf("status after deny = %q", out)
	}
	cl := s.Pair.Create(room.ID, pair.KindDevice)
	if out := mustRunSSH(t, c, "invite cancel "+cl.Secret+" --json"); !strings.Contains(out, `"state":"canceled"`) {
		t.Fatalf("invite cancel = %q", out)
	}
	if out := mustRunSSH(t, c, "invite status "+cl.Secret+" --json"); !strings.Contains(out, `"state":"canceled"`) {
		t.Fatalf("status after cancel = %q", out)
	}
	for _, tc := range []struct {
		cmd       string
		wantState string
	}{
		{"invite cancel " + dl.Secret, pair.StateDenied},
		{"invite cancel " + dl.Secret + " --json", pair.StateDenied},
		{"invite deny " + cl.Secret, pair.StateCanceled},
		{"invite deny " + cl.Secret + " --json", pair.StateCanceled},
		{"invite deny " + devInv.Secret, pair.StateApproved},
		{"invite deny " + devInv.Secret + " --json", pair.StateApproved},
		{"invite cancel " + devInv.Secret, pair.StateApproved},
		{"invite cancel " + devInv.Secret + " --json", pair.StateApproved},
	} {
		if out, stderr, code := runSSH(t, c, tc.cmd); code != 1 || out != "" || !strings.Contains(stderr, tc.wantState) {
			t.Fatalf("%q = (%d, %q, %q), want exit 1 naming %q", tc.cmd, code, out, stderr, tc.wantState)
		}
	}
}

func TestMgmtArgsEndOfFlags(t *testing.T) {
	t.Parallel()
	spec := mgmtSpec{
		minPos:  1,
		maxPos:  1,
		posName: "invite secret",
		flags:   map[string]mgmtFlagKind{"--json": flagBool, "--note": flagSpan},
	}

	if p, err := parseMgmtArgs("invite status -- -xyz", 2, spec); err != nil || p.help || p.arg(0) != "-xyz" || len(p.pos) != 1 {
		t.Fatalf("(-- -xyz) = (%+v, %v)", p, err)
	}
	if p, err := parseMgmtArgs("invite status --json -- -h", 2, spec); err != nil || p.help || !p.flag("--json") || p.arg(0) != "-h" {
		t.Fatalf("(--json -- -h) = (%+v, %v)", p, err)
	}
	if p, err := parseMgmtArgs("invite status --note hello world -- -xyz", 2, spec); err != nil || p.str("--note") != "hello world" || p.arg(0) != "-xyz" {
		t.Fatalf("(--note ... -- -xyz) = (%+v, %v)", p, err)
	}
	if _, err := parseMgmtArgs("invite status -- -a -b", 2, spec); err == nil || !strings.Contains(err.Error(), "unexpected argument") {
		t.Fatalf("(-- -a -b) err = %v", err)
	}
	for _, raw := range []string{"invite status --bogus", "invite status --bogus -- -xyz", "invite status -f -- -xyz"} {
		if _, err := parseMgmtArgs(raw, 2, spec); err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Fatalf("(%q) err = %v, want unknown flag", raw, err)
		}
	}
	for _, raw := range []string{"invite status -h -- -xyz", "invite status --help -- -xyz"} {
		if p, err := parseMgmtArgs(raw, 2, spec); err != nil || !p.help {
			t.Fatalf("(%q) = (%+v, %v), want help=true", raw, p, err)
		}
	}
}

func TestInviteDashLeadingSecret(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	s := newRedisServer(t, mr, "")
	addr := listenSSHTest(t, s, false).Addr().String()

	ownerSigner, ownerKey := mintSigner(t)
	room := mustCreateRoom(t, s, ownerKey)
	c := dialSSH(t, addr, ownerSigner)

	seedDeviceLink := func(secret string) {
		t.Helper()
		b, err := json.Marshal(struct {
			Room    string    `json:"room"`
			Kind    pair.Kind `json:"kind"`
			Expires time.Time `json:"expires"`
		}{Room: room.ID, Kind: pair.KindDevice, Expires: time.Now().Add(pair.TTL)})
		if err != nil {
			t.Fatal(err)
		}
		if err := mr.Set("tunn:pair:"+secret, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	approveSecret := "-dashApprove0123456789"
	seedDeviceLink(approveSecret)
	if _, stderr, code := runSSH(t, c, "invite status "+approveSecret); code != 2 || !strings.Contains(stderr, "unknown flag") {
		t.Fatalf("without -- = (%d, %q), want exit 2 unknown flag", code, stderr)
	}
	st := mustRunSSHJSON[struct {
		Secret string    `json:"secret"`
		Kind   pair.Kind `json:"kind"`
		State  string    `json:"state"`
	}](t, c, "invite status --json -- "+approveSecret)
	if st.Secret != approveSecret || st.Kind != pair.KindDevice || st.State != pair.StateWaiting {
		t.Fatalf("status json = %+v", st)
	}

	claimDone := startClaimAsync(t, s, approveSecret, pair.Claim{
		Kind: pair.KindDevice, Key: testKey(t), Fingerprint: "SHA256:dashfp", Label: "dash-phone",
	})
	if out := mustRunSSH(t, c, "invite approve --json -- "+approveSecret); !strings.Contains(out, `"name":"dash-phone"`) {
		t.Fatalf("invite approve -- = %q", out)
	}
	if err := <-claimDone; err != nil {
		t.Fatalf("claim err = %v", err)
	}

	denySecret := "-dashDeny0123456789abc"
	seedDeviceLink(denySecret)
	if out := mustRunSSH(t, c, "invite deny --json -- "+denySecret); !strings.Contains(out, `"state":"denied"`) {
		t.Fatalf("invite deny -- = %q", out)
	}

	cancelSecret := "-dashCancel0123456789a"
	seedDeviceLink(cancelSecret)
	if out := mustRunSSH(t, c, "invite cancel --json -- "+cancelSecret); !strings.Contains(out, `"state":"canceled"`) {
		t.Fatalf("invite cancel -- = %q", out)
	}
}

func TestHelpAndNodeDispatch(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	signer, key := mintSigner(t)
	mustCreateRoom(t, s, key)
	unknownSigner, _ := mintSigner(t)
	c, cu := dialSSH(t, addr, signer), dialSSH(t, addr, unknownSigner)

	out := mustRunSSH(t, c, "help")
	assertContainsAll(t, "help", out, "ssh tunn.sh room", "ssh tunn.sh node", "ssh tunn.sh device", "ssh tunn.sh invite", "info [--json] [--watch]")
	if strings.Contains(out, "node <set|rm>") {
		t.Errorf("help still contains removed node <set|rm>:\n%s", out)
	}

	for _, cmd := range []string{
		"room --help", "room create --help", "room close --help",
		"node", "node help", "node -h", "node --help",
		"device --help", "device add --help", "device edit --help", "device revoke --help",
		"invite --help", "invite create --help", "invite status --help", "invite approve --help", "invite deny --help", "invite cancel --help",
	} {
		if out := mustRunSSH(t, c, cmd); out == "" {
			t.Errorf("%q returned empty stdout", cmd)
		}
	}

	// Node subcommand help works for both room members and unknown keys.
	for name, cl := range map[string]*gossh.Client{"device": c, "unknown": cu} {
		for _, tc := range []struct {
			cmd  string
			want []string
		}{
			{"node add --help", []string{"node add", "--key", "--name", "--restricted", "--json"}},
			{"node add -h", []string{"node add"}},
			{"node edit --help", []string{"node edit <name>", "--name", "--restricted", "device entry"}},
			{"node edit box1 -h", []string{"node edit <name>"}},
			{"node revoke --help", []string{"node revoke <name>", "--json"}},
			{"node revoke box1 -h", []string{"node revoke <name>"}},
		} {
			assertContainsAll(t, name+" "+tc.cmd, mustRunSSH(t, cl, tc.cmd), tc.want...)
		}
	}

	for _, cmd := range []string{"node set box1 --note hi", "node rm box1", "node bogus"} {
		if out, stderr, code := runSSH(t, c, cmd); code != 2 || out != "" || !strings.Contains(stderr, "unknown node subcommand") || !strings.Contains(stderr, "node <command>") {
			t.Errorf("%q = (%d, %q, %q); want exit 2 with usage", cmd, code, out, stderr)
		}
	}
}

func TestNodeAddEditRevokeAndAuthGates(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)
	sshSigner, sshKey := mintSigner(t)
	room := mustCreateRoom(t, s, sshKey)
	c := dialSSH(t, addr, sshSigner)

	mustNode := func(name string) store.Node {
		t.Helper()
		r, ok, err := s.Mesh.Store.Room(room.ID)
		if err != nil || !ok {
			t.Fatalf("Room = (%v, %v)", ok, err)
		}
		nd, ok := r.Node(name)
		if !ok {
			t.Fatalf("node %q not found", name)
		}
		return nd
	}

	k1 := testKey(t)
	added := mustRunSSHJSON[nodeJSON](t, c, "node add --key "+k1+" --name gpu1 --restricted --json")
	if added.Name != "gpu1" || added.Room != room.ID || !added.Restricted || added.Fingerprint == "" || !mustNode("gpu1").Restricted || mustNode("gpu1").HostKey != k1 {
		t.Fatalf("node add = %+v", added)
	}

	k2 := testKey(t)
	out, stderr, code := runSSHInput(t, c, "node add --name stdinbox --json", strings.NewReader(k2+" extra-comment\nsecond-line-ignored\n"))
	if code != 0 || stderr != "" {
		t.Fatalf("node add stdin = (%d, %q, %q)", code, out, stderr)
	}
	var added2 nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &added2); err != nil || added2.Name != "stdinbox" || !added2.Restricted || !mustNode("stdinbox").Restricted {
		t.Fatalf("stdin node (default restricted) = (%+v, %v)", added2, err)
	}

	addedTrue := mustRunSSHJSON[nodeJSON](t, c, "node add --key "+testKey(t)+" --name explicit-true --restricted=true --json")
	if addedTrue.Name != "explicit-true" || !addedTrue.Restricted || !mustNode("explicit-true").Restricted {
		t.Fatalf("node add --restricted=true = %+v", addedTrue)
	}

	addedFalse := mustRunSSHJSON[nodeJSON](t, c, "node add --key "+testKey(t)+" --name explicit-false --restricted=false --json")
	if addedFalse.Name != "explicit-false" || addedFalse.Restricted || mustNode("explicit-false").Restricted {
		t.Fatalf("node add --restricted=false = %+v", addedFalse)
	}

	edited := mustRunSSHJSON[nodeJSON](t, c, "node edit gpu1 --name gpu2 --restricted=false --json")
	if edited.Name != "gpu2" || edited.Restricted {
		t.Fatalf("node edit = %+v", edited)
	}
	mustRunSSH(t, c, "node edit gpu2 --restricted=true")
	if !mustNode("gpu2").Restricted {
		t.Fatalf("gpu2 not re-restricted")
	}

	// Dual-key rename updates both node and device; node revoke preserves device.
	dualKey := testKey(t)
	mustAddDevice(t, s, room.ID, dualKey, "dual")
	mustAddNode(t, s, room.ID, dualKey, "dual")
	if out := mustRunSSH(t, c, "node edit dual --name dual2"); out != "renamed dual -> dual2\n" {
		t.Fatalf("dual rename = %q", out)
	}
	r, _, _ := s.Mesh.Store.Room(room.ID)
	if nd, ok := r.Node("dual2"); !ok || nd.Key != dualKey {
		t.Fatalf("dual node after rename = (%+v, %v)", nd, ok)
	}
	if dev, ok := r.Device("dual2"); !ok || dev.Key != dualKey {
		t.Fatalf("dual device after rename = (%+v, %v)", dev, ok)
	}
	rev := mustRunSSHJSON[struct {
		Name    string `json:"name"`
		Revoked bool   `json:"revoked"`
	}](t, c, "node revoke dual2 --json")
	if rev.Name != "dual2" || !rev.Revoked {
		t.Fatalf("revoke json = %+v", rev)
	}
	r, _, _ = s.Mesh.Store.Room(room.ID)
	if _, ok := r.Node("dual2"); ok {
		t.Fatal("dual2 node still present after revoke")
	}
	if _, ok := r.DeviceByKey(dualKey); !ok {
		t.Fatal("dual2 device lost after node revoke")
	}

	// Revoking an online node disconnects it without --force.
	connectFakeNode(t, s, k1)
	waitFor(t, "gpu2 online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })
	if out := mustRunSSH(t, c, "node revoke gpu2"); out != "revoked node gpu2\n" {
		t.Fatalf("revoke online gpu2 = %q", out)
	}
	waitFor(t, "gpu2 disconnected", func() bool { return len(s.Mesh.Online(room.ID)) == 0 })

	// Usage / flag errors (exit 2) and business errors (exit 1).
	mustAddNode(t, s, room.ID, testKey(t), "box1")
	mustAddNode(t, s, room.ID, testKey(t), "box2")
	for _, tc := range []struct {
		cmd        string
		wantCode   int
		wantStderr string
	}{
		{"node add --bogus", 2, "unknown flag --bogus"},
		{"node add --note hi", 2, "unknown flag --note"},
		{"node add --key", 2, "--key requires a value"},
		{"node edit", 2, "missing node name"},
		{"node edit box1", 2, "at least one of --name or --restricted is required"},
		{"node edit box1 --note hi", 2, "unknown flag --note"},
		{"node edit box1 --restricted=maybe", 2, "boolean"},
		{"node edit box1 --bogus", 2, "unknown flag --bogus"},
		{"node revoke", 2, "missing node name"},
		{"node revoke box1 --force", 2, "unknown flag --force"},
		{"node revoke box1 -f", 2, "unknown flag -f"},
		{"node revoke box1 extra", 2, `unexpected argument "extra"`},
		{"node edit nope --restricted=true", 1, store.ErrNoMember.Error()},
		{"node edit box1 --name box2", 1, store.ErrNameTaken.Error()},
		{"node edit box1 --name BAD_NAME", 1, store.ErrBadName.Error()},
		{"node revoke ghost", 1, store.ErrNoMember.Error()},
	} {
		if out, stderr, code := runSSH(t, c, tc.cmd); code != tc.wantCode || out != "" || !strings.Contains(stderr, tc.wantStderr) {
			t.Errorf("%q = (%d, %q, %q); want exit %d containing %q", tc.cmd, code, out, stderr, tc.wantCode, tc.wantStderr)
		}
	}

	// Auth gates: node-only and unknown key -> exit 1.
	nodeSigner, nodeKey := mintSigner(t)
	mustAddNode(t, s, room.ID, nodeKey, "gpu")
	unknownSigner, _ := mintSigner(t)
	for _, tc := range []struct {
		name       string
		cl         *gossh.Client
		wantStderr string
	}{
		{"node-only", dialSSH(t, addr, nodeSigner), "not a device"},
		{"unknown", dialSSH(t, addr, unknownSigner), "not in a room"},
	} {
		for _, cmd := range []string{"node add --key " + testKey(t) + " --name x", "node edit gpu --restricted=true", "node revoke gpu"} {
			if out, stderr, code := runSSH(t, tc.cl, cmd); code != 1 || out != "" || !strings.Contains(stderr, tc.wantStderr) {
				t.Errorf("%s %q = (%d, %q, %q); want exit 1 containing %q", tc.name, cmd, code, out, stderr, tc.wantStderr)
			}
		}
	}
}

func TestAtomicSSHMutationsSingleRev(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)
	adminSigner, _ := mintSigner(t)
	c := dialSSH(t, addr, adminSigner)

	created := mustRunSSHJSON[struct {
		Room string `json:"room"`
		Self string `json:"self"`
		Rev  uint64 `json:"rev"`
	}](t, c, "room create --name my-laptop --json")
	if created.Self != "my-laptop" || created.Rev != 1 {
		t.Fatalf("room create = %+v", created)
	}

	mustRunSSH(t, c, "node add --key "+testKey(t)+" --name box1 --restricted --json")
	room, ok, err := s.Mesh.Store.Room(created.Room)
	if err != nil || !ok || room.Rev != 2 {
		t.Fatalf("Rev after node add = (%d, ok=%v, err=%v), want 2", room.Rev, ok, err)
	}
	if nd, exists := room.Node("box1"); !exists || !nd.Restricted {
		t.Fatalf("added node = (%+v, %v)", nd, exists)
	}

	mustRunSSH(t, c, "node edit box1 --name box2 --restricted=false --json")
	room, _, _ = s.Mesh.Store.Room(created.Room)
	if nd, exists := room.Node("box2"); room.Rev != 3 || !exists || nd.Restricted {
		t.Fatalf("after combined node edit: rev=%d nd=(%+v, %v)", room.Rev, nd, exists)
	}

	// True no-op node edit must not bump Rev.
	mustRunSSH(t, c, "node edit box2 --name box2 --restricted=false --json")
	room, _, _ = s.Mesh.Store.Room(created.Room)
	if room.Rev != 3 {
		t.Fatalf("Rev after no-op node edit = %d, want 3", room.Rev)
	}
}

// ── TUI Entry Gate, PairLink & Invite Error Copy ───────────────────────────

func TestTUIEntryGateAndShellDirectly(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	sshSigner, sshKey := mintSigner(t)
	room := mustCreateRoom(t, s, sshKey)
	bothSigner, bothKey := mintSigner(t)
	mustAddDevice(t, s, room.ID, bothKey, "laptop")
	mustAddNode(t, s, room.ID, bothKey, "laptop")
	enrolledSigner, enrolledKey := mintSigner(t)
	mustEnrollDevice(t, s, room.ID, enrolledKey, "iphone")
	nodeSigner, nodeKey := mintSigner(t)
	mustAddNode(t, s, room.ID, nodeKey, "gpu")

	for _, c := range []struct {
		name   string
		signer gossh.Signer
		open   bool
	}{
		{"creator device", sshSigner, true},
		{"enrolled device", enrolledSigner, true},
		{"device+node", bothSigner, true},
		{"node-only", nodeSigner, false},
	} {
		out, stderr, code := openTUIShell(t, addr, c.signer)
		if c.open && (code != 0 || !strings.Contains(out, "tunn.sh")) {
			t.Errorf("%s TUI = (%d, %q, %q); want TUI", c.name, code, out, stderr)
		}
		if !c.open && (code != 1 || out != "" || !strings.Contains(stderr, "not a device")) {
			t.Errorf("%s TUI = (%d, %q, %q); want exit 1 refusal", c.name, code, out, stderr)
		}
	}
	if out, stderr, code := openTUIShellWithPTY(t, addr, nodeSigner); code != 1 || out != "" || !strings.Contains(stderr, "not a device") {
		t.Errorf("node-only PTY TUI = (%d, %q, %q)", code, out, stderr)
	}

	// Direct shell() call accepts enrolled device and rejects node-only (both PTY and non-PTY).
	sess := &testSSHSession{pk: enrolledSigner.PublicKey()}
	s.shell(sess)
	if sess.exitCode != 0 || !strings.Contains(sess.out.String(), "tunn.sh") {
		t.Errorf("shell(enrolled) = (code=%d, out=%q, err=%q)", sess.exitCode, sess.out.String(), sess.err.String())
	}
	for _, isPty := range []bool{false, true} {
		ns := &testSSHSession{pk: nodeSigner.PublicKey(), pty: isPty}
		s.shell(ns)
		if ns.exitCode != 1 || ns.out.Len() != 0 || !strings.Contains(ns.err.String(), "not a device") {
			t.Errorf("shell(node-only, pty=%v) = (code=%d, out=%q, err=%q)", isPty, ns.exitCode, ns.out.String(), ns.err.String())
		}
	}
}

func TestPairLinkAndInviteErrorCopy(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{})
	if got := s.PairLink("s3cret"); got != "https://app.tunn.sh/#t=s3cret" || strings.Contains(got, "/pair#") || strings.Contains(got, "relay=") {
		t.Fatalf("default PairLink = %q", got)
	}
	sRelay := newSSHTestServer(t, Config{RelayURL: "wss://relay.example"})
	if got := sRelay.PairLink("s3cret"); !strings.HasPrefix(got, "https://app.tunn.sh/#") || !strings.Contains(got, "relay=wss%3A%2F%2Frelay.example") {
		t.Fatalf("non-default PairLink = %q", got)
	}

	key := testKey(t)
	room := mustCreateRoom(t, s, key)
	if got := s.inviteRoomID(store.ErrKeyTaken, key); got != room.ID {
		t.Fatalf("inviteRoomID(ErrKeyTaken) = %q, want %q", got, room.ID)
	}
	if reason := inviteReason(store.ErrKeyTaken, room.ID); !strings.Contains(reason, "room "+room.ID) || !strings.Contains(reason, "to release the key") {
		t.Fatalf("inviteReason = %q", reason)
	}
	if got := s.inviteRoomID(pair.ErrDenied, key); got != "" {
		t.Fatalf("inviteRoomID(ErrDenied) = %q, want empty", got)
	}
	if _, err := s.Mesh.Store.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	if got := s.inviteRoomID(store.ErrKeyTaken, key); got != "" {
		t.Fatalf("inviteRoomID after CloseRoom = %q, want empty", got)
	}
	if got := s.inviteRoomID(store.ErrKeyTaken, testKey(t)); got != "" {
		t.Fatalf("inviteRoomID(unknown) = %q, want empty", got)
	}
	if got := inviteReason(store.ErrKeyTaken, ""); got != "this machine's key already belongs to another room" {
		t.Fatalf("inviteReason fallback = %q", got)
	}
}

// ── Paired Device Commands & direct-tcpip Revocation ───────────────────────

type deviceServer struct {
	s      *Server
	addr   string
	room   string
	device gossh.Signer
}

func newDeviceServer(t *testing.T) *deviceServer {
	t.Helper()
	s, addr := startSSHTestServer(t)
	room := mustCreateRoom(t, s, testKey(t))
	gpu := testKey(t)
	mustAddNode(t, s, room.ID, gpu, "gpu")
	echoNode(connectFakeNode(t, s, gpu))
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })

	signer, _ := mintSigner(t)
	d := &deviceServer{s: s, addr: addr, room: room.ID, device: signer}
	d.pair(t)
	return d
}

func (d *deviceServer) pair(t *testing.T) {
	t.Helper()
	mustEnrollDevice(t, d.s, d.room, string(gossh.MarshalAuthorizedKey(d.device.PublicKey())), "app-ios")
}

// echoNode serves a fake node's tunnel: every ssh stream is echoed back.
func echoNode(sess *yamux.Session) {
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				if h, err := proto.ReadStreamHeader(st); err != nil || h.Kind != proto.StreamSSH {
					return
				}
				_, _ = io.Copy(st, st)
			}()
		}
	}()
}

func (d *deviceServer) client(t *testing.T) *gossh.Client {
	t.Helper()
	return dialSSH(t, d.addr, d.device)
}

func (d *deviceServer) run(t *testing.T, c *gossh.Client, cmd string) (string, string, int) {
	t.Helper()
	return runSSH(t, c, cmd)
}

func TestDeviceCommands(t *testing.T) {
	t.Parallel()
	d := newDeviceServer(t)
	c := d.client(t)

	out := mustRunSSH(t, c, "info --json")
	info, _ := decodeInfoByName(t, []byte(strings.TrimSpace(out)))
	if info.Room != d.room || len(info.Nodes) != 1 || info.Nodes[0].Name != "gpu" || info.Nodes[0].Status != nodeStatusOnline {
		t.Fatalf("info --json = %+v", info)
	}
	if out, _, code := d.run(t, c, "help"); code != 0 || !strings.Contains(out, "tunn.sh") {
		t.Fatalf("help = (%d, %q)", code, out)
	}
	if _, stderr, code := d.run(t, c, "diag"); code != 2 {
		t.Errorf("diag with no args = (%d, %q), want 2", code, stderr)
	}
	if _, stderr, code := d.run(t, c, "signal"); code != 0 {
		t.Errorf("signal EOF = (%d, %q), want 0", code, stderr)
	}

	var reqBuf bytes.Buffer
	if err := proto.WriteSignalReq(&reqBuf, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
		t.Fatal(err)
	}
	sigOut, sigErr, sigCode := runSSHInput(t, c, "signal", &reqBuf)
	if sigCode != 0 {
		t.Fatalf("signal resolve = (%d, stderr=%q)", sigCode, sigErr)
	}
	var resp proto.SignalResp
	if err := proto.ReadSignalResp(strings.NewReader(sigOut), &resp); err != nil || !resp.OK || !strings.Contains(string(resp.Payload), `"gpu"`) {
		t.Fatalf("signal resolve resp = (%+v, %v)", resp, err)
	}

	if out, stderr, code := d.run(t, c, ""); code != 0 || !strings.Contains(out, "tunn.sh") {
		t.Errorf("enrolled device TUI = (%d, %q, %q)", code, out, stderr)
	}
	if out := mustRunSSH(t, c, "node edit gpu --restricted=true"); out != "updated gpu\n" {
		t.Errorf("enrolled device node edit = %q", out)
	}
}

func directTCPIP(t *testing.T, c *gossh.Client, name string) net.Conn {
	t.Helper()
	conn, err := c.Dial("tcp", name+":22")
	if err != nil {
		t.Fatalf("direct-tcpip %s: %v", name, err)
	}
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping\n" {
		t.Fatalf("echo through direct-tcpip: %q, %v", buf, err)
	}
	return conn
}

func ended(conn net.Conn) bool {
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := io.ReadAll(conn)
	return err == nil
}

func TestDeviceDirectTCPIP(t *testing.T) {
	t.Parallel()
	d := newDeviceServer(t)
	c := d.client(t)

	if _, err := c.Dial("tcp", "nope:22"); err == nil {
		t.Fatal("direct-tcpip to unknown node opened")
	}

	conn := directTCPIP(t, c, "gpu")
	// Unrelated room change leaves device session alive.
	if _, err := d.s.Mesh.SetNodeRestricted(d.room, "gpu", true); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("more\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "more\n" {
		t.Fatalf("device session did not survive unrelated room change: %q, %v", buf, err)
	}
	if err := d.s.Mesh.RemoveDevice(d.room, "app-ios"); err != nil {
		t.Fatal(err)
	}
	if !ended(conn) {
		t.Fatal("revoked device direct-tcpip session outlived revocation")
	}
	if _, err := c.Dial("tcp", "gpu:22"); err == nil {
		t.Fatal("revoked device opened direct-tcpip")
	}

	d.pair(t)
	conn = directTCPIP(t, c, "gpu")
	if err := d.s.Mesh.CloseRoom(d.room); err != nil {
		t.Fatal(err)
	}
	if !ended(conn) {
		t.Fatal("device direct-tcpip session outlived room close")
	}
}
