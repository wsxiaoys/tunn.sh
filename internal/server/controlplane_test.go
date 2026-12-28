package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"golang.org/x/time/rate"

	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

func TestRoomCreateAndClose(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	signer, _ := mintSigner(t)
	c := dialSSH(t, addr, signer)

	// Invalid --name -> exit 1 (ErrBadName) without creating a room.
	out, stderr, code := runSSH(t, c, "room create --name BAD_NAME")
	if code != 1 || out != "" || !strings.Contains(stderr, store.ErrBadName.Error()) {
		t.Fatalf("room create bad name = (%d, %q, %q)", code, out, stderr)
	}

	// Happy path with --name and --json.
	out, stderr, code = runSSH(t, c, "room create --name laptop --json")
	if code != 0 || stderr != "" {
		t.Fatalf("room create = (%d, %q, %q)", code, out, stderr)
	}
	var created struct {
		Room string `json:"room"`
		Self string `json:"self"`
		Rev  uint64 `json:"rev"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &created); err != nil {
		t.Fatalf("unmarshal room create json: %v (%q)", err, out)
	}
	if created.Room == "" || created.Self != "laptop" || created.Rev < 1 {
		t.Fatalf("room create json = %+v", created)
	}

	// Second create on the same key -> exit 1 (ErrRoomCreated).
	out, stderr, code = runSSH(t, c, "room create --json")
	if code != 1 || out != "" || !strings.Contains(stderr, store.ErrRoomCreated.Error()) {
		t.Fatalf("second room create = (%d, %q, %q)", code, out, stderr)
	}

	// room close without --confirm -> exit 2.
	out, stderr, code = runSSH(t, c, "room close")
	if code != 2 || out != "" || !strings.Contains(stderr, "--confirm") {
		t.Fatalf("room close no confirm = (%d, %q, %q)", code, out, stderr)
	}

	// room close with wrong id -> exit 1 naming required room id.
	out, stderr, code = runSSH(t, c, "room close --confirm wrong-room-id")
	if code != 1 || out != "" || !strings.Contains(stderr, created.Room) {
		t.Fatalf("room close wrong confirm = (%d, %q, %q)", code, out, stderr)
	}

	// room close with node-only key and unknown/no-room key -> exit 1 (permission denied).
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(created.Room, nodeKey, "worker"); err != nil {
		t.Fatal(err)
	}
	cNode := dialSSH(t, addr, nodeSigner)
	out, stderr, code = runSSH(t, cNode, "room close --confirm "+created.Room)
	if code != 1 || out != "" || !strings.Contains(stderr, "only a device key") {
		t.Fatalf("node-only room close = (%d, %q, %q)", code, out, stderr)
	}
	unknownSigner, _ := mintSigner(t)
	cUnk := dialSSH(t, addr, unknownSigner)
	out, stderr, code = runSSH(t, cUnk, "room close --confirm "+created.Room)
	if code != 1 || out != "" || !strings.Contains(stderr, "permission denied") {
		t.Fatalf("unknown key room close = (%d, %q, %q)", code, out, stderr)
	}

	// room close with right id -> closed, and key is free to room create again.
	out, stderr, code = runSSH(t, c, "room close --confirm "+created.Room+" --json")
	if code != 0 || stderr != "" {
		t.Fatalf("room close = (%d, %q, %q)", code, out, stderr)
	}
	var closed struct {
		Room   string `json:"room"`
		Closed bool   `json:"closed"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &closed); err != nil {
		t.Fatalf("unmarshal room close json: %v (%q)", err, out)
	}
	if closed.Room != created.Room || !closed.Closed {
		t.Fatalf("room close json = %+v", closed)
	}

	// Key is free to create a new room.
	out, stderr, code = runSSH(t, c, "room create --json")
	if code != 0 || stderr != "" {
		t.Fatalf("room create after close = (%d, %q, %q)", code, out, stderr)
	}
	var recreated struct {
		Room string `json:"room"`
		Self string `json:"self"`
		Rev  uint64 `json:"rev"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &recreated); err != nil {
		t.Fatalf("unmarshal recreated json: %v", err)
	}
	if recreated.Room == "" || recreated.Room == created.Room || recreated.Self == "" || recreated.Rev != 1 {
		t.Fatalf("recreated json = %+v", recreated)
	}
}

func TestRoomCreateRateLimit(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{})
	s.roomCreateLimiter = newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP:   rate.Every(time.Hour),
		burstPerIP:  2,
		rateGlobal:  rate.Every(time.Second),
		burstGlobal: 10,
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	for i := 0; i < 2; i++ {
		signer, _ := mintSigner(t)
		c := dialSSH(t, addr, signer)
		_, stderr, code := runSSH(t, c, "room create --json")
		if code != 0 {
			t.Fatalf("create %d = (%d, %q)", i, code, stderr)
		}
	}

	// Third create from the same loopback IP hits the limiter.
	signer3, _ := mintSigner(t)
	c3 := dialSSH(t, addr, signer3)
	out, stderr, code := runSSH(t, c3, "room create --json")
	if code != 1 || out != "" || !strings.Contains(stderr, "too many rooms created recently") {
		t.Fatalf("rate-limited room create = (%d, %q, %q)", code, out, stderr)
	}
}

func TestDeviceCommandsCRUD(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	ownerSigner, ownerKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(ownerKey)
	if err != nil {
		t.Fatal(err)
	}
	ownerName := room.Devices[0].Name

	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "worker"); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	c := dialSSH(t, addr, ownerSigner)

	// Revoking the last device fails with exit 1 and close-the-room message.
	out, stderr, code := runSSH(t, c, "device revoke "+ownerName)
	if code != 1 || out != "" || !strings.Contains(stderr, "close the room") {
		t.Fatalf("revoke last device = (%d, %q, %q)", code, out, stderr)
	}

	// Strict naming on device add: ErrBadName and ErrNameTaken.
	k1 := testKey(t)
	out, stderr, code = runSSH(t, c, "device add --key "+k1+" --name BAD_NAME")
	if code != 1 || out != "" || !strings.Contains(stderr, store.ErrBadName.Error()) {
		t.Fatalf("device add bad name = (%d, %q, %q)", code, out, stderr)
	}
	out, stderr, code = runSSH(t, c, "device add --key "+k1+" --name "+ownerName)
	if code != 1 || out != "" || !strings.Contains(stderr, store.ErrNameTaken.Error()) {
		t.Fatalf("device add taken name = (%d, %q, %q)", code, out, stderr)
	}

	// device add with --key and --json.
	out, stderr, code = runSSH(t, c, "device add --key "+k1+" --name phone --json")
	if code != 0 || stderr != "" {
		t.Fatalf("device add = (%d, %q, %q)", code, out, stderr)
	}
	var added deviceJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &added); err != nil {
		t.Fatalf("unmarshal device add: %v (%q)", err, out)
	}
	if added.Name != "phone" || added.Fingerprint == "" {
		t.Fatalf("device add json = %+v", added)
	}

	// device add from stdin.
	k2 := testKey(t)
	out, stderr, code = runSSHWithStdin(t, c, "device add --name tablet --json", k2+"\n")
	if code != 0 || stderr != "" {
		t.Fatalf("device add stdin = (%d, %q, %q)", code, out, stderr)
	}
	var added2 deviceJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &added2); err != nil {
		t.Fatalf("unmarshal device add stdin: %v", err)
	}
	if added2.Name != "tablet" {
		t.Fatalf("device add stdin json = %+v", added2)
	}

	// device edit missing --name -> exit 2.
	out, stderr, code = runSSH(t, c, "device edit phone")
	if code != 2 || out != "" || !strings.Contains(stderr, "--name") {
		t.Fatalf("device edit no --name = (%d, %q, %q)", code, out, stderr)
	}

	// device edit --name --json.
	out, stderr, code = runSSH(t, c, "device edit phone --name iphone --json")
	if code != 0 || stderr != "" {
		t.Fatalf("device edit = (%d, %q, %q)", code, out, stderr)
	}
	var edited deviceJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &edited); err != nil {
		t.Fatalf("unmarshal device edit: %v", err)
	}
	if edited.Name != "iphone" {
		t.Fatalf("device edit json = %+v", edited)
	}

	// device revoke non-last device succeeds.
	out, stderr, code = runSSH(t, c, "device revoke iphone --json")
	if code != 0 || stderr != "" {
		t.Fatalf("device revoke = (%d, %q, %q)", code, out, stderr)
	}
	var rev struct {
		Name    string `json:"name"`
		Revoked bool   `json:"revoked"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rev); err != nil {
		t.Fatalf("unmarshal device revoke: %v", err)
	}
	if rev.Name != "iphone" || !rev.Revoked {
		t.Fatalf("device revoke json = %+v", rev)
	}

	// Auth gates: node-only and unknown key refused.
	cNode := dialSSH(t, addr, nodeSigner)
	cUnk := dialSSH(t, addr, unknownSigner)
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
	room, err := s.Mesh.Store.CreateRoom(ownerKey)
	if err != nil {
		t.Fatal(err)
	}
	otherSigner, otherKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(otherKey); err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "worker"); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	c := dialSSH(t, addr, ownerSigner)
	cOther := dialSSH(t, addr, otherSigner)
	cNode := dialSSH(t, addr, nodeSigner)
	cUnk := dialSSH(t, addr, unknownSigner)

	// Missing / invalid --kind -> exit 2.
	for _, cmd := range []string{"invite create", "invite create --kind bogus"} {
		if _, _, code := runSSH(t, c, cmd); code != 2 {
			t.Errorf("%q = %d, want 2", cmd, code)
		}
	}

	// 1) Node invite lifecycle: create -> waiting -> pending -> approve (--name, --restricted) -> approved.
	out, stderr, code := runSSH(t, c, "invite create --kind node --json")
	if code != 0 || stderr != "" {
		t.Fatalf("invite create node = (%d, %q, %q)", code, out, stderr)
	}
	var nodeInv struct {
		Secret    string    `json:"secret"`
		Kind      pair.Kind `json:"kind"`
		Code      string    `json:"code"`
		Link      string    `json:"link"`
		Command   string    `json:"command"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &nodeInv); err != nil {
		t.Fatalf("unmarshal node invite: %v (%q)", err, out)
	}
	if nodeInv.Kind != pair.KindNode || len(nodeInv.Code) != 11 || nodeInv.Code[5] != '-' || nodeInv.Link != "" || !strings.Contains(nodeInv.Command, "connect --code "+nodeInv.Code+" | sh") {
		t.Fatalf("node invite = %+v", nodeInv)
	}

	// Lower-case dashed code resolves.
	typedCode := strings.ToLower(nodeInv.Code)
	out, stderr, code = runSSH(t, c, "invite status "+typedCode+" --json")
	if code != 0 || stderr != "" {
		t.Fatalf("invite status waiting = (%d, %q, %q)", code, out, stderr)
	}
	var st struct {
		Secret string    `json:"secret"`
		Kind   pair.Kind `json:"kind"`
		State  string    `json:"state"`
		Claim  *struct {
			Fingerprint string `json:"fingerprint"`
			Label       string `json:"label"`
		} `json:"claim"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if st.State != pair.StateWaiting || st.Claim != nil || st.Name != "" {
		t.Fatalf("waiting status = %+v", st)
	}

	// Approve while waiting -> exit 1 ("nothing is waiting").
	if _, stderr, code := runSSH(t, c, "invite approve "+typedCode); code != 1 || !strings.Contains(stderr, "nothing is waiting") {
		t.Fatalf("approve waiting = (%d, %q)", code, stderr)
	}

	// Claim the node invite in background.
	joinKey := testKey(t)
	pending := make(chan struct{})
	claimDone := make(chan error, 1)
	go func() {
		_, _, err := s.Pair.Claim(context.Background(), typedCode, pair.Claim{
			Kind:        pair.KindNode,
			Key:         joinKey,
			Fingerprint: "SHA256:joinfp",
			Label:       "suggested-box",
		}, func(string) { close(pending) })
		claimDone <- err
	}()
	<-pending

	// Status reports pending + claim.
	out, stderr, code = runSSH(t, c, "invite status "+typedCode+" --json")
	if code != 0 || stderr != "" {
		t.Fatalf("invite status pending = (%d, %q, %q)", code, out, stderr)
	}
	st = struct {
		Secret string    `json:"secret"`
		Kind   pair.Kind `json:"kind"`
		State  string    `json:"state"`
		Claim  *struct {
			Fingerprint string `json:"fingerprint"`
			Label       string `json:"label"`
		} `json:"claim"`
		Name string `json:"name"`
	}{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		t.Fatalf("unmarshal pending status: %v", err)
	}
	if st.State != pair.StatePending || st.Claim == nil || st.Claim.Fingerprint != "SHA256:joinfp" || st.Claim.Label != "suggested-box" {
		t.Fatalf("pending status = %+v", st)
	}

	// Unauthorized callers (foreign room, node-only, unknown) cannot inspect or decide.
	for _, cl := range []struct {
		name string
		c    interface{ Close() error }
		run  func(string) (string, string, int)
	}{
		{"foreign", cOther, func(cmd string) (string, string, int) { return runSSH(t, cOther, cmd) }},
		{"node-only", cNode, func(cmd string) (string, string, int) { return runSSH(t, cNode, cmd) }},
		{"unknown", cUnk, func(cmd string) (string, string, int) { return runSSH(t, cUnk, cmd) }},
	} {
		for _, sub := range []string{"status", "approve", "deny", "cancel"} {
			if _, _, code := cl.run("invite " + sub + " " + typedCode); code != 1 {
				t.Errorf("%s invite %s = %d, want 1", cl.name, sub, code)
			}
		}
	}

	// Approve node invite with --name and --restricted.
	out, stderr, code = runSSH(t, c, "invite approve "+typedCode+" --name gpu-box --restricted --json")
	if code != 0 || stderr != "" {
		t.Fatalf("invite approve node = (%d, %q, %q)", code, out, stderr)
	}
	var approved struct {
		Kind        pair.Kind `json:"kind"`
		Name        string    `json:"name"`
		Fingerprint string    `json:"fingerprint"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &approved); err != nil {
		t.Fatalf("unmarshal approve: %v (%q)", err, out)
	}
	if approved.Kind != pair.KindNode || approved.Name != "gpu-box" || approved.Fingerprint != "SHA256:joinfp" {
		t.Fatalf("approve json = %+v", approved)
	}
	if err := <-claimDone; err != nil {
		t.Fatalf("claim err = %v", err)
	}
	r, _, _ := s.Mesh.Store.Room(room.ID)
	nd, ok := r.Node("gpu-box")
	if !ok || !nd.Restricted {
		t.Fatalf("enrolled node = (%+v, %v), want restricted gpu-box", nd, ok)
	}

	// Status after approval reports approved + name.
	out, stderr, code = runSSH(t, c, "invite status "+typedCode+" --json")
	if code != 0 || stderr != "" {
		t.Fatalf("invite status approved = (%d, %q, %q)", code, out, stderr)
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		t.Fatalf("unmarshal approved status: %v", err)
	}
	if st.State != pair.StateApproved || st.Name != "gpu-box" {
		t.Fatalf("approved status = %+v", st)
	}

	// 2) Device invite: link starts with AppURL, case-sensitive secret, --restricted -> exit 2, approve succeeds.
	out, stderr, code = runSSH(t, c, "invite create --kind device --json")
	if code != 0 || stderr != "" {
		t.Fatalf("invite create device = (%d, %q, %q)", code, out, stderr)
	}
	var devInv struct {
		Secret  string    `json:"secret"`
		Kind    pair.Kind `json:"kind"`
		Code    string    `json:"code"`
		Link    string    `json:"link"`
		Command string    `json:"command"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &devInv); err != nil {
		t.Fatalf("unmarshal device invite: %v (%q)", err, out)
	}
	if devInv.Kind != pair.KindDevice || devInv.Secret == "" || !strings.HasPrefix(devInv.Link, s.AppURL) || devInv.Code != "" || devInv.Command != "" {
		t.Fatalf("device invite = %+v", devInv)
	}

	// Wrong-case device secret fails (not uppercased).
	altSecret := strings.ToUpper(devInv.Secret)
	if altSecret == devInv.Secret {
		altSecret = strings.ToLower(devInv.Secret)
	}
	if _, _, code := runSSH(t, c, "invite status "+altSecret); code != 1 {
		t.Fatalf("wrong-case device secret status = %d, want 1", code)
	}

	// --restricted on device invite -> exit 2.
	if _, _, code := runSSH(t, c, "invite approve "+devInv.Secret+" --restricted"); code != 2 {
		t.Fatalf("device invite --restricted = %d, want 2", code)
	}

	// Claim and approve device invite.
	devJoinKey := testKey(t)
	devPending := make(chan struct{})
	devDone := make(chan error, 1)
	go func() {
		_, _, err := s.Pair.Claim(context.Background(), devInv.Secret, pair.Claim{
			Kind:        pair.KindDevice,
			Key:         devJoinKey,
			Fingerprint: "SHA256:devfp",
			Label:       "iphone-app",
		}, func(string) { close(devPending) })
		devDone <- err
	}()
	<-devPending

	out, stderr, code = runSSH(t, c, "invite approve "+devInv.Secret+" --json")
	if code != 0 || stderr != "" {
		t.Fatalf("invite approve device = (%d, %q, %q)", code, out, stderr)
	}
	if err := <-devDone; err != nil {
		t.Fatalf("device claim err = %v", err)
	}

	// Device invite approve with explicit --name: invalid name -> exit 1 without consuming claim; valid name succeeds.
	dl2 := s.Pair.Create(room.ID, pair.KindDevice)
	devJoinKey2 := testKey(t)
	devPending2 := make(chan struct{})
	devDone2 := make(chan error, 1)
	go func() {
		_, _, err := s.Pair.Claim(context.Background(), dl2.Secret, pair.Claim{
			Kind:        pair.KindDevice,
			Key:         devJoinKey2,
			Fingerprint: "SHA256:devfp2",
			Label:       "ipad",
		}, func(string) { close(devPending2) })
		devDone2 <- err
	}()
	<-devPending2
	if _, stderr, code := runSSH(t, c, "invite approve "+dl2.Secret+" --name BAD_NAME"); code != 1 || !strings.Contains(stderr, store.ErrBadName.Error()) {
		t.Fatalf("device approve bad --name = (%d, %q)", code, stderr)
	}
	out, stderr, code = runSSH(t, c, "invite approve "+dl2.Secret+" --name ipad-pro --json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"name":"ipad-pro"`) {
		t.Fatalf("device approve explicit --name = (%d, %q, %q)", code, out, stderr)
	}
	if err := <-devDone2; err != nil {
		t.Fatalf("device claim 2 err = %v", err)
	}

	// Unknown flag on invite status -> exit 2.
	out, stderr, code = runSSH(t, c, "invite status --bogus")
	if code != 2 || out != "" || !strings.Contains(stderr, "unknown flag --bogus") {
		t.Fatalf("invite status --bogus = (%d, %q, %q)", code, out, stderr)
	}

	// 3) Deny, cancel, and first-decision-wins errors.
	dl := s.Pair.Create(room.ID, pair.KindDevice)
	out, stderr, code = runSSH(t, c, "invite deny "+dl.Secret+" --json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"state":"denied"`) {
		t.Fatalf("invite deny = (%d, %q, %q)", code, out, stderr)
	}
	out, stderr, code = runSSH(t, c, "invite status "+dl.Secret+" --json")
	if code != 0 || !strings.Contains(out, `"state":"denied"`) {
		t.Fatalf("status after deny = (%d, %q, %q)", code, out, stderr)
	}
	// Canceling an already-denied invite fails with exit 1 naming the actual state (text and --json).
	for _, cmd := range []string{"invite cancel " + dl.Secret, "invite cancel " + dl.Secret + " --json"} {
		out, stderr, code = runSSH(t, c, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, pair.StateDenied) {
			t.Fatalf("%q = (%d, %q, %q), want exit 1 naming %q", cmd, code, out, stderr, pair.StateDenied)
		}
	}

	cl := s.Pair.Create(room.ID, pair.KindDevice)
	out, stderr, code = runSSH(t, c, "invite cancel "+cl.Secret+" --json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"state":"canceled"`) {
		t.Fatalf("invite cancel = (%d, %q, %q)", code, out, stderr)
	}
	out, stderr, code = runSSH(t, c, "invite status "+cl.Secret+" --json")
	if code != 0 || !strings.Contains(out, `"state":"canceled"`) {
		t.Fatalf("status after cancel = (%d, %q, %q)", code, out, stderr)
	}
	// Denying an already-canceled invite fails with exit 1 naming the actual state (text and --json).
	for _, cmd := range []string{"invite deny " + cl.Secret, "invite deny " + cl.Secret + " --json"} {
		out, stderr, code = runSSH(t, c, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, pair.StateCanceled) {
			t.Fatalf("%q = (%d, %q, %q), want exit 1 naming %q", cmd, code, out, stderr, pair.StateCanceled)
		}
	}

	// Denying or canceling an already-approved invite fails with exit 1 naming approved (text and --json).
	for _, cmd := range []string{
		"invite deny " + devInv.Secret,
		"invite deny " + devInv.Secret + " --json",
		"invite cancel " + devInv.Secret,
		"invite cancel " + devInv.Secret + " --json",
	} {
		out, stderr, code = runSSH(t, c, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, pair.StateApproved) {
			t.Fatalf("%q = (%d, %q, %q), want exit 1 naming %q", cmd, code, out, stderr, pair.StateApproved)
		}
	}
}

func TestMgmtArgsEndOfFlags(t *testing.T) {
	t.Parallel()
	spec := mgmtSpec{
		minPos:  1,
		maxPos:  1,
		posName: "invite secret",
		flags: map[string]mgmtFlagKind{
			"--json": flagBool,
			"--note": flagSpan,
		},
	}

	// `--` makes a following `-xyz` token positional.
	p, err := parseMgmtArgs("invite status -- -xyz", 2, spec)
	if err != nil {
		t.Fatalf("parseMgmtArgs(-- -xyz) err = %v", err)
	}
	if p.help || p.arg(0) != "-xyz" || len(p.pos) != 1 {
		t.Fatalf("parseMgmtArgs(-- -xyz) = %+v", p)
	}

	// Flags before `--` are parsed normally; tokens after `--` are positional (including `-h` and `--json`).
	p, err = parseMgmtArgs("invite status --json -- -h", 2, spec)
	if err != nil {
		t.Fatalf("parseMgmtArgs(--json -- -h) err = %v", err)
	}
	if p.help || !p.flag("--json") || p.arg(0) != "-h" {
		t.Fatalf("parseMgmtArgs(--json -- -h) = %+v", p)
	}

	// Span flag stops at unquoted `--` so trailing `-xyz` becomes positional.
	p, err = parseMgmtArgs("invite status --note hello world -- -xyz", 2, spec)
	if err != nil {
		t.Fatalf("parseMgmtArgs(--note ... -- -xyz) err = %v", err)
	}
	if p.str("--note") != "hello world" || p.arg(0) != "-xyz" {
		t.Fatalf("parseMgmtArgs(--note ... -- -xyz) = %+v", p)
	}

	// maxPos still enforced after `--`.
	if _, err := parseMgmtArgs("invite status -- -a -b", 2, spec); err == nil || !strings.Contains(err.Error(), "unexpected argument") {
		t.Fatalf("parseMgmtArgs(-- -a -b) err = %v, want unexpected argument", err)
	}

	// Unknown flags before `--` still error.
	for _, raw := range []string{"invite status --bogus", "invite status --bogus -- -xyz", "invite status -f -- -xyz"} {
		if _, err := parseMgmtArgs(raw, 2, spec); err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Fatalf("parseMgmtArgs(%q) err = %v, want unknown flag", raw, err)
		}
	}

	// `-h` / `--help` before `--` still triggers help.
	for _, raw := range []string{"invite status -h -- -xyz", "invite status --help -- -xyz"} {
		p, err := parseMgmtArgs(raw, 2, spec)
		if err != nil || !p.help {
			t.Fatalf("parseMgmtArgs(%q) = (%+v, %v), want help=true", raw, p, err)
		}
	}
}

func TestInviteDashLeadingSecret(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	s := newSSHTestServer(t, Config{RedisURL: "redis://" + mr.Addr()})
	addr := listenSSHTest(t, s, false).Addr().String()

	ownerSigner, ownerKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(ownerKey)
	if err != nil {
		t.Fatal(err)
	}
	c := dialSSH(t, addr, ownerSigner)

	seedDeviceLink := func(secret string) {
		t.Helper()
		b, err := json.Marshal(struct {
			Room    string    `json:"room"`
			Kind    pair.Kind `json:"kind"`
			Expires time.Time `json:"expires"`
		}{
			Room:    room.ID,
			Kind:    pair.KindDevice,
			Expires: time.Now().Add(pair.TTL),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := mr.Set("tunn:pair:"+secret, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	// 1) Status + claim + approve with a dash-leading secret via `--`.
	approveSecret := "-dashApprove0123456789"
	seedDeviceLink(approveSecret)

	// Without `--`, a dash-leading token is still rejected as an unknown flag (exit 2).
	if _, stderr, code := runSSH(t, c, "invite status "+approveSecret); code != 2 || !strings.Contains(stderr, "unknown flag") {
		t.Fatalf("invite status without -- = (%d, %q), want exit 2 unknown flag", code, stderr)
	}

	out, stderr, code := runSSH(t, c, "invite status --json -- "+approveSecret)
	if code != 0 || stderr != "" {
		t.Fatalf("invite status -- %s = (%d, %q, %q)", approveSecret, code, out, stderr)
	}
	var st struct {
		Secret string    `json:"secret"`
		Kind   pair.Kind `json:"kind"`
		State  string    `json:"state"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		t.Fatalf("unmarshal status json: %v (%q)", err, out)
	}
	if st.Secret != approveSecret || st.Kind != pair.KindDevice || st.State != pair.StateWaiting {
		t.Fatalf("status json = %+v", st)
	}

	joinKey := testKey(t)
	pending := make(chan struct{})
	claimDone := make(chan error, 1)
	go func() {
		_, _, err := s.Pair.Claim(context.Background(), approveSecret, pair.Claim{
			Kind:        pair.KindDevice,
			Key:         joinKey,
			Fingerprint: "SHA256:dashfp",
			Label:       "dash-phone",
		}, func(string) { close(pending) })
		claimDone <- err
	}()
	<-pending

	out, stderr, code = runSSH(t, c, "invite approve --json -- "+approveSecret)
	if code != 0 || stderr != "" || !strings.Contains(out, `"name":"dash-phone"`) {
		t.Fatalf("invite approve -- %s = (%d, %q, %q)", approveSecret, code, out, stderr)
	}
	if err := <-claimDone; err != nil {
		t.Fatalf("claim err = %v", err)
	}

	// 2) Deny with a dash-leading secret via `--`.
	denySecret := "-dashDeny0123456789abc"
	seedDeviceLink(denySecret)
	out, stderr, code = runSSH(t, c, "invite deny --json -- "+denySecret)
	if code != 0 || stderr != "" || !strings.Contains(out, `"state":"denied"`) {
		t.Fatalf("invite deny -- %s = (%d, %q, %q)", denySecret, code, out, stderr)
	}

	// 3) Cancel with a dash-leading secret via `--`.
	cancelSecret := "-dashCancel0123456789a"
	seedDeviceLink(cancelSecret)
	out, stderr, code = runSSH(t, c, "invite cancel --json -- "+cancelSecret)
	if code != 0 || stderr != "" || !strings.Contains(out, `"state":"canceled"`) {
		t.Fatalf("invite cancel -- %s = (%d, %q, %q)", cancelSecret, code, out, stderr)
	}
}

func TestHelpAndSubcommandHelp(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	signer, key := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(key); err != nil {
		t.Fatal(err)
	}
	c := dialSSH(t, addr, signer)

	out, stderr, code := runSSH(t, c, "help")
	if code != 0 || stderr != "" {
		t.Fatalf("help = (%d, %q, %q)", code, out, stderr)
	}
	for _, want := range []string{"ssh tunn.sh room", "ssh tunn.sh node", "ssh tunn.sh device", "ssh tunn.sh invite", "info [--json] [--watch]"} {
		if !strings.Contains(out, want) {
			t.Errorf("help missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "node <set|rm>") {
		t.Errorf("help still contains removed node <set|rm>:\n%s", out)
	}

	// Every management command and subcommand's --help exits 0.
	for _, cmd := range []string{
		"room --help",
		"room create --help",
		"room close --help",
		"node --help",
		"node add --help",
		"node edit --help",
		"node revoke --help",
		"device --help",
		"device add --help",
		"device edit --help",
		"device revoke --help",
		"invite --help",
		"invite create --help",
		"invite status --help",
		"invite approve --help",
		"invite deny --help",
		"invite cancel --help",
	} {
		out, stderr, code := runSSH(t, c, cmd)
		if code != 0 || stderr != "" || out == "" {
			t.Errorf("%q = (%d, %q, %q); want exit 0 with help on stdout", cmd, code, out, stderr)
		}
	}
}
