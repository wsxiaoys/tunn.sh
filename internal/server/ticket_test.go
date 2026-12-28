package server

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

func TestTicketMintVerify(t *testing.T) {
	t.Parallel()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	hostKeyPEM := pem.EncodeToMemory(block)

	s1, err := New(Config{HostKeyPEM: hostKeyPEM, Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()

	// A second edge sharing the same host key must verify tickets minted by s1.
	s2, err := New(Config{HostKeyPEM: hostKeyPEM, Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	now := time.Unix(1700000000, 0)
	tok, err := s1.mintTicketAt("amber-otter-123456", 7, "", now, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintTicketAt: %v", err)
	}
	if !strings.HasPrefix(tok, ticketPrefix) {
		t.Fatalf("ticket %q missing %q prefix", tok, ticketPrefix)
	}

	claims, err := s2.verifyTicket(tok, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("verifyTicket on peer edge: %v", err)
	}
	if claims.RoomID != "amber-otter-123456" || claims.ExpectedRev != 7 || claims.Exp != now.Add(5*time.Minute).Unix() || claims.Upstream != "" {
		t.Fatalf("claims = %+v, want room=amber-otter-123456 rev=7 exp=%d upstream=\"\"", claims, now.Add(5*time.Minute).Unix())
	}

	// Ticket with upstream claim `u` round-trips through verifyTicket.
	upTok, err := s1.mintTicketAt("amber-otter-123456", 7, "now", now, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintTicketAt(upstream): %v", err)
	}
	upClaims, err := s2.verifyTicket(upTok, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("verifyTicket(upstream): %v", err)
	}
	if upClaims.Upstream != "now" || upClaims.RoomID != "amber-otter-123456" || upClaims.ExpectedRev != 7 {
		t.Fatalf("upClaims = %+v, want upstream=now room=amber-otter-123456 rev=7", upClaims)
	}

	// Reusable ticket (expectedRev == 0).
	reusable, err := s1.mintTicketAt("amber-otter-123456", 0, "", now, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintTicketAt(rev=0): %v", err)
	}
	claims, err = s1.verifyTicket(reusable, now.Add(5*time.Minute))
	if err != nil || claims.ExpectedRev != 0 {
		t.Fatalf("verifyTicket(rev=0, at exact exp) = (%+v, %v), want valid rev=0", claims, err)
	}

	// Expired ticket.
	if _, err := s1.verifyTicket(tok, now.Add(5*time.Minute+time.Second)); !errors.Is(err, errTicketExpired) {
		t.Fatalf("verifyTicket(expired) = %v, want errTicketExpired", err)
	}

	// Tampered payload.
	rest := strings.TrimPrefix(tok, ticketPrefix)
	payload, sig, _ := strings.Cut(rest, ".")
	tamperedJSON, _ := json.Marshal(ticketClaims{RoomID: "other-room-000000", Exp: now.Add(5 * time.Minute).Unix(), ExpectedRev: 7})
	tamperedPayload := ticketPrefix + base64.RawURLEncoding.EncodeToString(tamperedJSON) + "." + sig
	if _, err := s1.verifyTicket(tamperedPayload, now); !errors.Is(err, errTicketInvalid) {
		t.Fatalf("verifyTicket(tampered payload) = %v, want errTicketInvalid", err)
	}

	// Tampered signature.
	badSigBytes, _ := base64.RawURLEncoding.DecodeString(sig)
	badSigBytes[0] ^= 0xff
	tamperedSig := ticketPrefix + payload + "." + base64.RawURLEncoding.EncodeToString(badSigBytes)
	if _, err := s1.verifyTicket(tamperedSig, now); !errors.Is(err, errTicketInvalid) {
		t.Fatalf("verifyTicket(tampered sig) = %v, want errTicketInvalid", err)
	}

	// Bad prefix / malformed strings.
	for _, bad := range []string{
		"",
		"notk_" + rest,
		"tk_",
		"tk_onlypayload",
		"tk_.onlysig",
		"tk_" + payload + "." + sig + ".extra",
	} {
		if _, err := s1.verifyTicket(bad, now); !errors.Is(err, errTicketInvalid) {
			t.Errorf("verifyTicket(%q) = %v, want errTicketInvalid", bad, err)
		}
	}
}

func TestConnectTicketE2E(t *testing.T) {
	t.Parallel()

	var capturedTicket string
	var capturedUser string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			User   string   `json:"user"`
			RoomID string   `json:"room_id"`
			Args   []string `json:"args"`
			Ticket string   `json:"ticket"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		capturedUser = req.User
		capturedTicket = req.Ticket
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "exec ok\n")
	}))
	t.Cleanup(upstream.Close)

	dir := t.TempDir()
	clientBin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(clientBin, []byte("fake-tunn-client"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newSSHTestServer(t, Config{
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    filepath.Join(dir, "rooms"),
		ClientPath:  clientBin,
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"ops": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	adminSigner, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}

	// 1. `ssh ops@tunn.sh new` delivers a tk_... ticket in POST /v1/exec.
	adminClient := dialSSHAs(t, addr, "ops", adminSigner)
	out, errOut, code := runSSH(t, adminClient, "new")
	if code != 0 || out != "exec ok\n" || errOut != "" {
		t.Fatalf("ops new = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "exec ok\n")
	}
	if capturedUser != "ops" {
		t.Fatalf("capturedUser = %q, want %q", capturedUser, "ops")
	}
	if !strings.HasPrefix(capturedTicket, ticketPrefix) {
		t.Fatalf("capturedTicket = %q, want %q prefix", capturedTicket, ticketPrefix)
	}
	claims, err := s.verifyTicket(capturedTicket, time.Now())
	if err != nil || claims.Upstream != "ops" {
		t.Fatalf("verifyTicket(capturedTicket) = (%+v, %v), want Upstream=ops", claims, err)
	}
	ticket := capturedTicket

	// 2. An already-enrolled node running `connect --ticket` gets alreadyNodeScript
	//    and does NOT burn the ticket.
	roomB, err := s.Mesh.Store.CreateRoom(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	existingNodeSigner, existingNodeKey := mintSigner(t)
	existingNode, err := s.Mesh.EnrollNode(roomB.ID, existingNodeKey, store.EnrollNodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	existingNodeClient := dialSSH(t, addr, existingNodeSigner)
	out, _, code = runSSH(t, existingNodeClient, "connect --ticket "+ticket)
	if code != 0 || !strings.Contains(out, roomB.ID) || !strings.Contains(out, existingNode.Name) || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("already-enrolled node connect --ticket = (%d, %q), want alreadyNodeScript", code, out)
	}

	// 3. A fresh unknown SSH key redeems the ticket, gets enrolled, and receives bootstrapScript.
	node1Signer, node1Key := mintSigner(t)
	node1Client := dialSSH(t, addr, node1Signer)
	out, errOut, code = runSSH(t, node1Client, "connect --ticket "+ticket)
	if code != 0 || errOut != "" {
		t.Fatalf("node1 connect --ticket = (%d, stderr=%q, stdout=%q)", code, errOut, out)
	}
	if !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("node1 did not receive bootstrapScript:\n%s", out)
	}
	res, ok, err := s.Mesh.Store.Lookup(node1Key)
	if err != nil || !ok || !res.IsNode() || res.Room.ID != room.ID {
		t.Fatalf("node1 Lookup = (%+v, ok=%v, err=%v), want enrolled node in room %s", res, ok, err, room.ID)
	}
	if !res.Node.Restricted {
		t.Fatalf("ticket-enrolled node1 Restricted = false, want true")
	}
	if wantUpstream := "ops/" + res.Node.Name; res.Node.Upstream != wantUpstream {
		t.Fatalf("ticket-enrolled node1 Upstream = %q, want %q", res.Node.Upstream, wantUpstream)
	}

	// 4. A second unknown SSH key replaying the same ticket is rejected (single-use via Room.Rev).
	node2Signer, node2Key := mintSigner(t)
	node2Client := dialSSH(t, addr, node2Signer)
	out, _, code = runSSH(t, node2Client, "connect --ticket="+ticket)
	if code != 0 || !strings.Contains(out, "already been used or expired") || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("node2 replay = (%d, %q), want single-use rejection script", code, out)
	}
	if strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("node2 replay unexpectedly got bootstrapScript:\n%s", out)
	}
	if _, ok, err := s.Mesh.Store.Lookup(node2Key); err != nil || ok {
		t.Fatalf("node2 Lookup = (ok=%v, err=%v), want not enrolled", ok, err)
	}

	// 5. Expired ticket is rejected.
	expiredTicket, err := s.mintTicketAt(room.ID, 0, "", time.Now().Add(-10*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	out, _, code = runSSH(t, node2Client, "connect --ticket "+expiredTicket)
	if code != 0 || !strings.Contains(out, "expired") || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("expired ticket = (%d, %q), want expired rejection script", code, out)
	}

	// 6. Tampered ticket is rejected.
	out, _, code = runSSH(t, node2Client, "connect --ticket "+ticket+"x")
	if code != 0 || !strings.Contains(out, "invalid") || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("tampered ticket = (%d, %q), want invalid rejection script", code, out)
	}

	// 7. --code and --ticket together are rejected with exit 2.
	out, _, code = runSSH(t, node2Client, "connect --code ABCD-EFGH --ticket "+ticket)
	if code != 2 || !strings.Contains(out, "cannot be used together") {
		t.Fatalf("--code + --ticket = (%d, %q), want exit 2 rejection", code, out)
	}
}

func TestConnectTicketDefaultsToRestricted(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// Add an existing unrestricted node in the room so we can verify visibility
	// and Resolve isolation for a newly ticket-enrolled node.
	_, peerKey := mintSigner(t)
	if _, err := h.s.Mesh.AddNode(h.room.ID, peerKey, "peer"); err != nil {
		t.Fatal(err)
	}

	// Mint a reusable ticket (expectedRev=0) for this room.
	ticket, err := h.s.mintTicket(h.room.ID, 0, "", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Unknown key enrolling via `connect --ticket` becomes Restricted=true.
	nodeSigner, nodeKey := mintSigner(t)
	nodeClient := dialSSH(t, h.addr, nodeSigner)
	out, stderr, code := runSSH(t, nodeClient, "connect --ticket "+ticket)
	if code != 0 || stderr != "" || !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("connect --ticket = (%d, stderr=%q, stdout=%q), want bootstrapScript", code, stderr, out)
	}
	res, ok, err := h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || !res.IsNode() || !res.Node.Restricted {
		t.Fatalf("ticket-enrolled node Lookup = (%+v, ok=%v, err=%v), want Restricted=true", res, ok, err)
	}
	nodeName := res.Node.Name

	// 2. `ssh tunn.sh info --json` from the ticket-enrolled node reports only
	//    itself with restricted: true (hiding peer).
	infoOut, infoErr, infoCode := runSSH(t, nodeClient, "info --json")
	if infoCode != 0 || infoErr != "" {
		t.Fatalf("info --json = (%d, stderr=%q, stdout=%q)", infoCode, infoErr, infoOut)
	}
	var gotInfo infoOutput
	if err := json.Unmarshal([]byte(infoOut), &gotInfo); err != nil {
		t.Fatalf("unmarshal info --json: %v\n%s", err, infoOut)
	}
	if len(gotInfo.Nodes) != 1 || gotInfo.Nodes[0].Name != nodeName || !gotInfo.Nodes[0].Restricted {
		t.Fatalf("ticket-enrolled info --json nodes = %+v, want only %q with restricted=true", gotInfo.Nodes, nodeName)
	}

	// 3. Restricted ticket-enrolled node cannot resolve other nodes (ErrRestricted).
	if _, err := h.s.Mesh.Resolve(nodeKey, "peer"); !errors.Is(err, mesh.ErrRestricted) {
		t.Fatalf("Resolve(restricted node -> peer) = %v, want mesh.ErrRestricted", err)
	}

	// 4. Re-running `connect --ticket` (and direct EnrollAtRevRestricted) on an
	//    already-enrolled restricted node preserves Restricted=true.
	out, _, code = runSSH(t, nodeClient, "connect --ticket "+ticket)
	if code != 0 || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("already-enrolled restricted node connect --ticket = (%d, %q), want alreadyNodeScript", code, out)
	}
	if nd, err := h.s.Mesh.EnrollNode(h.room.ID, nodeKey, store.EnrollNodeOptions{}); err != nil || !nd.Restricted {
		t.Fatalf("EnrollNode(existing restricted, restricted=false) = (%+v, %v), want preserved Restricted=true", nd, err)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey); err != nil || !ok || !lr.Node.Restricted {
		t.Fatalf("after repeat ticket, Lookup = (%+v, ok=%v, err=%v), want Restricted=true", lr, ok, err)
	}

	// 5. Manual SetNodeRestricted(false) turns the ticket-enrolled node back to
	//    unrestricted; it now sees peer in info --json and is no longer blocked
	//    with ErrRestricted on Resolve.
	if nd, err := h.s.Mesh.SetNodeRestricted(h.room.ID, nodeName, false); err != nil || nd.Restricted {
		t.Fatalf("SetNodeRestricted(false) = (%+v, %v), want Restricted=false", nd, err)
	}
	infoOut, infoErr, infoCode = runSSH(t, nodeClient, "info --json")
	if infoCode != 0 || infoErr != "" {
		t.Fatalf("unrestricted info --json = (%d, stderr=%q, stdout=%q)", infoCode, infoErr, infoOut)
	}
	gotInfo = infoOutput{}
	if err := json.Unmarshal([]byte(infoOut), &gotInfo); err != nil {
		t.Fatalf("unmarshal unrestricted info --json: %v\n%s", err, infoOut)
	}
	if len(gotInfo.Nodes) != 1 || gotInfo.Nodes[0].Name != "peer" {
		t.Fatalf("unrestricted node info --json nodes = %+v, want [peer]", gotInfo.Nodes)
	}
	adminClient := dialSSH(t, h.addr, h.adminSigner)
	adminInfoOut, adminInfoErr, adminInfoCode := runSSH(t, adminClient, "info --json")
	if adminInfoCode != 0 || adminInfoErr != "" {
		t.Fatalf("admin info --json = (%d, stderr=%q, stdout=%q)", adminInfoCode, adminInfoErr, adminInfoOut)
	}
	var adminInfo infoOutput
	if err := json.Unmarshal([]byte(adminInfoOut), &adminInfo); err != nil {
		t.Fatalf("unmarshal admin info --json: %v\n%s", err, adminInfoOut)
	}
	foundUnrestricted := false
	for _, n := range adminInfo.Nodes {
		if n.Name == nodeName {
			foundUnrestricted = true
			if n.Restricted {
				t.Fatalf("unrestricted node %q still has restricted=true in admin info --json", nodeName)
			}
		}
	}
	if !foundUnrestricted {
		t.Fatalf("admin info --json missing node %q: %+v", nodeName, adminInfo.Nodes)
	}
	if _, err := h.s.Mesh.Resolve(nodeKey, "peer"); errors.Is(err, mesh.ErrRestricted) {
		t.Fatalf("Resolve(unrestricted node -> peer) = %v, should not be ErrRestricted", err)
	}

	// 6. Re-running `connect --ticket` (and direct EnrollAtRevRestricted with true)
	//    on an already-enrolled unrestricted node preserves Restricted=false.
	out, _, code = runSSH(t, nodeClient, "connect --ticket "+ticket)
	if code != 0 || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("already-enrolled unrestricted node connect --ticket = (%d, %q), want alreadyNodeScript", code, out)
	}
	if nd, err := h.s.Mesh.EnrollNode(h.room.ID, nodeKey, store.EnrollNodeOptions{Restricted: true}); err != nil || nd.Restricted {
		t.Fatalf("EnrollNode(existing unrestricted, restricted=true) = (%+v, %v), want preserved Restricted=false", nd, err)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey); err != nil || !ok || lr.Node.Restricted {
		t.Fatalf("after repeat ticket on unrestricted node, Lookup = (%+v, ok=%v, err=%v), want Restricted=false", lr, ok, err)
	}
}

func TestCmdTicketMetricsAndRateLimit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	clientBin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(clientBin, []byte("fake-tunn-client"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newSSHTestServer(t, Config{
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    filepath.Join(dir, "rooms"),
		ClientPath:  clientBin,
		MetricsAddr: "127.0.0.1:0",
	})
	// Allow 4 attempts from the same IP bucket, then reject the 5th.
	s.ticketLimiter = newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP:   rate.Every(time.Hour),
		burstPerIP:  4,
		rateGlobal:  rate.Every(time.Millisecond),
		burstGlobal: 100,
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	_, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	singleUse, err := s.mintTicket(room.ID, room.Rev, "", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := s.mintTicketAt(room.ID, 0, "", time.Now().Add(-10*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Valid single-use ticket -> result="ok".
	n1Signer, _ := mintSigner(t)
	n1Client := dialSSH(t, addr, n1Signer)
	out, _, code := runSSH(t, n1Client, "connect --ticket "+singleUse)
	if code != 0 || !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("valid ticket = (%d, %q), want bootstrapScript", code, out)
	}
	if got := gatherMetricValue(t, s, "tunn_pair_attempts_total", map[string]string{"result": "ok"}); got != 1 {
		t.Fatalf("tunn_pair_attempts_total{ok} = %v, want 1", got)
	}

	// 2. Replayed single-use ticket -> result="rev_mismatch" (exit 0 error script).
	n2Signer, _ := mintSigner(t)
	n2Client := dialSSH(t, addr, n2Signer)
	out, _, code = runSSH(t, n2Client, "connect --ticket "+singleUse)
	if code != 0 || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("replayed ticket = (%d, %q), want exit-1 script with SSH exit 0", code, out)
	}
	if got := gatherMetricValue(t, s, "tunn_pair_attempts_total", map[string]string{"result": "rev_mismatch"}); got != 1 {
		t.Fatalf("tunn_pair_attempts_total{rev_mismatch} = %v, want 1", got)
	}

	// 3. Expired ticket -> result="expired".
	out, _, code = runSSH(t, n2Client, "connect --ticket "+expired)
	if code != 0 || !strings.Contains(out, "expired") {
		t.Fatalf("expired ticket = (%d, %q), want expired error script", code, out)
	}
	if got := gatherMetricValue(t, s, "tunn_pair_attempts_total", map[string]string{"result": "expired"}); got != 1 {
		t.Fatalf("tunn_pair_attempts_total{expired} = %v, want 1", got)
	}

	// 4. Invalid ticket -> result="invalid".
	out, _, code = runSSH(t, n2Client, "connect --ticket tk_notvalid.sig")
	if code != 0 || !strings.Contains(out, "invalid") {
		t.Fatalf("invalid ticket = (%d, %q), want invalid error script", code, out)
	}
	if got := gatherMetricValue(t, s, "tunn_pair_attempts_total", map[string]string{"result": "invalid"}); got != 1 {
		t.Fatalf("tunn_pair_attempts_total{invalid} = %v, want 1", got)
	}

	// 5. 5th attempt from the same IP hits the per-IP rate limit -> result="rate_limited_ip"
	//    and does not enroll the key even with a valid reusable ticket.
	reusable, err := s.mintTicket(room.ID, 0, "", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	n3Signer, n3Key := mintSigner(t)
	n3Client := dialSSH(t, addr, n3Signer)
	out, _, code = runSSH(t, n3Client, "connect --ticket "+reusable)
	if code != 0 || !strings.Contains(out, "too many ticket attempts") || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("rate-limited ticket = (%d, %q), want rate-limit error script", code, out)
	}
	if got := gatherMetricValue(t, s, "tunn_pair_attempts_total", map[string]string{"result": "rate_limited_ip"}); got != 1 {
		t.Fatalf("tunn_pair_attempts_total{rate_limited_ip} = %v, want 1", got)
	}
	if _, ok, err := s.Mesh.Store.Lookup(n3Key); err != nil || ok {
		t.Fatalf("rate-limited key Lookup = (ok=%v, err=%v), want not enrolled", ok, err)
	}
}

func TestConnectTicketUpstreamResolution(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	dir := t.TempDir()
	clientBin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(clientBin, []byte("fake-tunn-client"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newSSHTestServer(t, Config{
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    filepath.Join(dir, "rooms"),
		ClientPath:  clientBin,
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"now": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	_, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name           string
		ticketUpstream string
		wantUpstream   string
	}{
		{name: "configured", ticketUpstream: "now", wantUpstream: "now"},
		{name: "unconfigured", ticketUpstream: "unknown-svc", wantUpstream: ""},
		{name: "empty", ticketUpstream: "", wantUpstream: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok, err := s.mintTicket(room.ID, 0, tc.ticketUpstream, 5*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			signer, key := mintSigner(t)
			cl := dialSSH(t, addr, signer)
			out, stderr, code := runSSH(t, cl, "connect --ticket "+tok)
			if code != 0 || stderr != "" || !strings.Contains(out, `exec "$bin" connect --relay`) {
				t.Fatalf("connect --ticket = (%d, stderr=%q, out=%q)", code, stderr, out)
			}
			res, ok, err := s.Mesh.Store.Lookup(key)
			if err != nil || !ok || !res.IsNode() {
				t.Fatalf("Lookup = (%+v, ok=%v, err=%v)", res, ok, err)
			}
			wantUpstream := tc.wantUpstream
			if wantUpstream != "" {
				wantUpstream = wantUpstream + "/" + res.Node.Name
			}
			if res.Node.Upstream != wantUpstream {
				t.Fatalf("Node.Upstream = %q, want %q", res.Node.Upstream, wantUpstream)
			}
		})
	}
}

func TestExposeHostKeyDerivationAndDomainSeparation(t *testing.T) {
	t.Parallel()

	_, priv1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block1, err := gossh.MarshalPrivateKey(priv1, "")
	if err != nil {
		t.Fatal(err)
	}
	pem1 := pem.EncodeToMemory(block1)

	_, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block2, err := gossh.MarshalPrivateKey(priv2, "")
	if err != nil {
		t.Fatal(err)
	}
	pem2 := pem.EncodeToMemory(block2)

	s1, err := New(Config{HostKeyPEM: pem1, Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()

	s2, err := New(Config{HostKeyPEM: pem1, Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	sOther, err := New(Config{HostKeyPEM: pem2, Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	defer sOther.Close()

	if len(s1.exposeHostKey) != 32 {
		t.Fatalf("len(exposeHostKey) = %d, want 32", len(s1.exposeHostKey))
	}
	if string(s1.exposeHostKey) == string(s1.ticketKey) {
		t.Fatal("exposeHostKey must be domain-separated from ticketKey")
	}

	lbl1, err := s1.Expose.BuildHostLabel("amber-otter-3k9m2a", "web")
	if err != nil {
		t.Fatalf("s1 BuildHostLabel: %v", err)
	}
	lbl2, err := s2.Expose.BuildHostLabel("amber-otter-3k9m2a", "web")
	if err != nil {
		t.Fatalf("s2 BuildHostLabel: %v", err)
	}
	lblOther, err := sOther.Expose.BuildHostLabel("amber-otter-3k9m2a", "web")
	if err != nil {
		t.Fatalf("sOther BuildHostLabel: %v", err)
	}
	if lbl1 != lbl2 {
		t.Fatalf("edges sharing host key derived different labels: %q vs %q", lbl1, lbl2)
	}
	if lbl1 == lblOther {
		t.Fatalf("edges with different host keys derived identical label %q", lbl1)
	}
	if strings.Contains(lbl1, "amber-otter-3k9m2a") {
		t.Fatalf("label %q leaked roomID", lbl1)
	}

	// Ephemeral host key (neither HostKeyPEM nor HostKeyPath set) derives a valid 32-byte key.
	sEph, err := New(Config{Public: "tunn.sh"})
	if err != nil {
		t.Fatalf("New(ephemeral): %v", err)
	}
	defer sEph.Close()
	if len(sEph.exposeHostKey) != 32 {
		t.Fatalf("ephemeral exposeHostKey len = %d, want 32", len(sEph.exposeHostKey))
	}
	if _, err := sEph.Expose.BuildHostLabel("amber-otter-3k9m2a", "web"); err != nil {
		t.Fatalf("ephemeral BuildHostLabel: %v", err)
	}

	// Non-Ed25519 (ECDSA) host key also derives deterministic exposeHostKey via PKCS#8 IKM.
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecBlock, err := gossh.MarshalPrivateKey(ecPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	ecPEM := pem.EncodeToMemory(ecBlock)
	sEC1, err := New(Config{HostKeyPEM: ecPEM, Public: "tunn.sh"})
	if err != nil {
		t.Fatalf("New(ecdsa 1): %v", err)
	}
	defer sEC1.Close()
	sEC2, err := New(Config{HostKeyPEM: ecPEM, Public: "tunn.sh"})
	if err != nil {
		t.Fatalf("New(ecdsa 2): %v", err)
	}
	defer sEC2.Close()
	ecLbl1, err := sEC1.Expose.BuildHostLabel("amber-otter-3k9m2a", "web")
	if err != nil {
		t.Fatalf("sEC1 BuildHostLabel: %v", err)
	}
	ecLbl2, err := sEC2.Expose.BuildHostLabel("amber-otter-3k9m2a", "web")
	if err != nil {
		t.Fatalf("sEC2 BuildHostLabel: %v", err)
	}
	if ecLbl1 != ecLbl2 {
		t.Fatalf("ECDSA edges derived different labels: %q vs %q", ecLbl1, ecLbl2)
	}
}
