package server

import (
	"crypto/ecdsa"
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
	hostKeyPEM, _ := mintHostKeyPEM(t)
	s1 := newSSHTestServer(t, Config{HostKeyPEM: hostKeyPEM})
	s2 := newSSHTestServer(t, Config{HostKeyPEM: hostKeyPEM})

	now := time.Unix(1700000000, 0)
	tok, err := s1.mintTicketAt("amber-otter-123456", 7, "", now, 5*time.Minute)
	if err != nil || !strings.HasPrefix(tok, ticketPrefix) {
		t.Fatalf("mintTicketAt = (%q, %v)", tok, err)
	}
	claims, err := s2.verifyTicket(tok, now.Add(time.Minute))
	if err != nil || claims.RoomID != "amber-otter-123456" || claims.ExpectedRev != 7 || claims.Exp != now.Add(5*time.Minute).Unix() || claims.Upstream != "" {
		t.Fatalf("verifyTicket on peer = (%+v, %v)", claims, err)
	}

	upTok, err := s1.mintTicketAt("amber-otter-123456", 7, "now", now, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if upClaims, err := s2.verifyTicket(upTok, now.Add(time.Minute)); err != nil || upClaims.Upstream != "now" || upClaims.RoomID != "amber-otter-123456" || upClaims.ExpectedRev != 7 {
		t.Fatalf("verifyTicket(upstream) = (%+v, %v)", upClaims, err)
	}

	reusable, err := s1.mintTicketAt("amber-otter-123456", 0, "", now, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if claims, err := s1.verifyTicket(reusable, now.Add(5*time.Minute)); err != nil || claims.ExpectedRev != 0 {
		t.Fatalf("verifyTicket(rev=0 at exp) = (%+v, %v)", claims, err)
	}

	if !claims.isRestricted() {
		t.Fatalf("default ticketClaims.isRestricted() = false, want true")
	}
	// Explicit Restricted: false and Restricted: true round-trip cleanly.
	for _, wantRes := range []bool{false, true} {
		v := wantRes
		c := ticketClaims{RoomID: "amber-otter-123456", Exp: now.Add(5 * time.Minute).Unix(), Restricted: &v}
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		var got ticketClaims
		if err := json.Unmarshal(b, &got); err != nil || got.Restricted == nil || got.isRestricted() != wantRes {
			t.Fatalf("Restricted=%v round-trip = (%+v, %v)", wantRes, got, err)
		}
	}

	if _, err := s1.verifyTicket(tok, now.Add(5*time.Minute+time.Second)); !errors.Is(err, errTicketExpired) {
		t.Fatalf("expired = %v, want errTicketExpired", err)
	}

	rest := strings.TrimPrefix(tok, ticketPrefix)
	payload, sig, _ := strings.Cut(rest, ".")
	tamperedJSON, _ := json.Marshal(ticketClaims{RoomID: "other-room-000000", Exp: now.Add(5 * time.Minute).Unix(), ExpectedRev: 7})
	badSigBytes, _ := base64.RawURLEncoding.DecodeString(sig)
	badSigBytes[0] ^= 0xff

	for _, bad := range []string{
		ticketPrefix + base64.RawURLEncoding.EncodeToString(tamperedJSON) + "." + sig,
		ticketPrefix + payload + "." + base64.RawURLEncoding.EncodeToString(badSigBytes),
		"", "notk_" + rest, "tk_", "tk_onlypayload", "tk_.onlysig", "tk_" + payload + "." + sig + ".extra",
	} {
		if _, err := s1.verifyTicket(bad, now); !errors.Is(err, errTicketInvalid) {
			t.Errorf("verifyTicket(%q) = %v, want errTicketInvalid", bad, err)
		}
	}
}

func TestConnectTicketE2E(t *testing.T) {
	t.Parallel()
	var capturedTicket, capturedUser string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			User   string `json:"user"`
			Ticket string `json:"ticket"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		capturedUser, capturedTicket = req.User, req.Ticket
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "exec ok\n")
	}))
	t.Cleanup(upstream.Close)

	dir := t.TempDir()
	clientBin := filepath.Join(dir, "tunn")
	_ = os.WriteFile(clientBin, []byte("fake-tunn-client"), 0o755)
	s := newSSHTestServer(t, Config{
		RoomsDir:      filepath.Join(dir, "rooms"),
		ClientPath:    clientBin,
		ExecUpstreams: map[string]ExecUpstreamSpec{"ops": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}}},
	})
	addr := listenSSHTest(t, s, false).Addr().String()
	adminSigner, adminKey := mintSigner(t)
	room := mustCreateRoom(t, s, adminKey)

	// 1. ssh ops@tunn.sh new delivers tk_... ticket.
	if out := mustRunSSH(t, dialSSHAs(t, addr, "ops", adminSigner), "new"); out != "exec ok\n" {
		t.Fatalf("ops new = %q", out)
	}
	if capturedUser != "ops" || !strings.HasPrefix(capturedTicket, ticketPrefix) {
		t.Fatalf("captured = (%q, %q)", capturedUser, capturedTicket)
	}
	if claims, err := s.verifyTicket(capturedTicket, time.Now()); err != nil || claims.Upstream != "ops" {
		t.Fatalf("verifyTicket = (%+v, %v)", claims, err)
	}
	ticket := capturedTicket

	// 2. Already-enrolled node gets alreadyNodeScript and does NOT burn ticket.
	roomB := mustCreateRoom(t, s, testKey(t))
	existingNodeSigner, existingNodeKey := mintSigner(t)
	existingNode, err := s.Mesh.EnrollNode(roomB.ID, existingNodeKey, store.EnrollNodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if out, _, code := runSSH(t, dialSSH(t, addr, existingNodeSigner), "connect --ticket "+ticket); code != 0 || !strings.Contains(out, roomB.ID) || !strings.Contains(out, existingNode.Name) || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("already-enrolled connect --ticket = (%d, %q)", code, out)
	}

	// 3. Fresh key redeems ticket -> Restricted=true, Upstream="ops/<name>".
	node1Signer, node1Key := mintSigner(t)
	if out := mustRunSSH(t, dialSSH(t, addr, node1Signer), "connect --ticket "+ticket); !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("node1 bootstrap missing:\n%s", out)
	}
	res, ok, err := s.Mesh.Store.Lookup(node1Key)
	if err != nil || !ok || !res.IsNode() || res.Room.ID != room.ID || !res.Node.Restricted || res.Node.Upstream != "ops/"+res.Node.Name {
		t.Fatalf("node1 Lookup = (%+v, %v, %v)", res, ok, err)
	}

	// 4. Replay, expired, tampered, and --code + --ticket together rejected.
	node2Signer, node2Key := mintSigner(t)
	node2Client := dialSSH(t, addr, node2Signer)
	expiredTicket, _ := s.mintTicketAt(room.ID, 0, "", time.Now().Add(-10*time.Minute), 5*time.Minute)
	for _, tc := range []struct {
		name, cmd, wantSub string
		wantCode           int
	}{
		{"replay", "connect --ticket=" + ticket, "already been used or expired", 0},
		{"expired", "connect --ticket " + expiredTicket, "expired", 0},
		{"tampered", "connect --ticket " + ticket + "x", "invalid", 0},
		{"code_and_ticket", "connect --code ABCD-EFGH --ticket " + ticket, "cannot be used together", 2},
	} {
		out, _, code := runSSH(t, node2Client, tc.cmd)
		if code != tc.wantCode || !strings.Contains(out, tc.wantSub) || strings.Contains(out, `exec "$bin" connect --relay`) {
			t.Errorf("%s = (%d, %q), want code=%d sub=%q", tc.name, code, out, tc.wantCode, tc.wantSub)
		}
		if tc.wantCode == 0 && !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
			t.Errorf("%s script does not end with exit 1", tc.name)
		}
	}
	if _, ok, _ := s.Mesh.Store.Lookup(node2Key); ok {
		t.Fatal("node2 unexpectedly enrolled")
	}
}

func TestConnectTicketDefaultsToRestricted(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)
	mustAddNode(t, h.s, h.room.ID, testKey(t), "peer")
	ticket, err := h.s.mintTicket(h.room.ID, 0, "", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	nodeSigner, nodeKey := mintSigner(t)
	nodeClient := dialSSH(t, h.addr, nodeSigner)
	if out := mustRunSSH(t, nodeClient, "connect --ticket "+ticket); !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("connect --ticket unexpected:\n%s", out)
	}
	res, ok, err := h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || !res.IsNode() || !res.Node.Restricted {
		t.Fatalf("ticket-enrolled Lookup = (%+v, %v, %v)", res, ok, err)
	}
	nodeName := res.Node.Name

	// Restricted node sees only itself and gets ErrRestricted on Resolve.
	gotInfo, _ := decodeInfoByName(t, []byte(mustRunSSH(t, nodeClient, "info --json")))
	if len(gotInfo.Nodes) != 1 || gotInfo.Nodes[0].Name != nodeName || !gotInfo.Nodes[0].Restricted {
		t.Fatalf("restricted info = %+v", gotInfo.Nodes)
	}
	if _, err := h.s.Mesh.Resolve(nodeKey, "peer"); !errors.Is(err, mesh.ErrRestricted) {
		t.Fatalf("Resolve(restricted -> peer) = %v, want ErrRestricted", err)
	}

	// Repeat ticket / EnrollNode preserves Restricted=true.
	if out, _, code := runSSH(t, nodeClient, "connect --ticket "+ticket); code != 0 || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("repeat ticket = (%d, %q)", code, out)
	}
	if nd, err := h.s.Mesh.EnrollNode(h.room.ID, nodeKey, store.EnrollNodeOptions{}); err != nil || !nd.Restricted {
		t.Fatalf("EnrollNode preserved Restricted = (%+v, %v)", nd, err)
	}

	// Unrestricting restores visibility and Resolve, and repeat ticket preserves Restricted=false.
	if nd, err := h.s.Mesh.SetNodeRestricted(h.room.ID, nodeName, false); err != nil || nd.Restricted {
		t.Fatalf("SetNodeRestricted(false) = (%+v, %v)", nd, err)
	}
	gotInfo, _ = decodeInfoByName(t, []byte(mustRunSSH(t, nodeClient, "info --json")))
	if len(gotInfo.Nodes) != 1 || gotInfo.Nodes[0].Name != "peer" {
		t.Fatalf("unrestricted info = %+v, want [peer]", gotInfo.Nodes)
	}
	_, adminNodes := decodeInfoByName(t, []byte(mustRunSSH(t, dialSSH(t, h.addr, h.adminSigner), "info --json")))
	if nd, ok := adminNodes[nodeName]; !ok || nd.Restricted {
		t.Fatalf("admin info for %s = (%+v, %v)", nodeName, nd, ok)
	}
	if _, err := h.s.Mesh.Resolve(nodeKey, "peer"); errors.Is(err, mesh.ErrRestricted) {
		t.Fatalf("Resolve(unrestricted -> peer) still ErrRestricted")
	}
	if nd, err := h.s.Mesh.EnrollNode(h.room.ID, nodeKey, store.EnrollNodeOptions{Restricted: true}); err != nil || nd.Restricted {
		t.Fatalf("EnrollNode(unrestricted, restricted=true) = (%+v, %v), want preserved false", nd, err)
	}
}

func TestCmdTicketMetricsAndRateLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clientBin := filepath.Join(dir, "tunn")
	_ = os.WriteFile(clientBin, []byte("fake-tunn-client"), 0o755)
	s := newSSHTestServer(t, Config{RoomsDir: filepath.Join(dir, "rooms"), ClientPath: clientBin, MetricsAddr: "127.0.0.1:0"})
	s.ticketLimiter = newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP: rate.Every(time.Hour), burstPerIP: 4, rateGlobal: rate.Every(time.Millisecond), burstGlobal: 100,
	})
	addr := listenSSHTest(t, s, false).Addr().String()
	room := mustCreateRoom(t, s, testKey(t))

	singleUse, _ := s.mintTicket(room.ID, room.Rev, "", 5*time.Minute)
	expired, _ := s.mintTicketAt(room.ID, 0, "", time.Now().Add(-10*time.Minute), 5*time.Minute)
	reusable, _ := s.mintTicket(room.ID, 0, "", 5*time.Minute)

	n1, _ := mintSigner(t)
	if out := mustRunSSH(t, dialSSH(t, addr, n1), "connect --ticket "+singleUse); !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("valid ticket failed")
	}
	n2, _ := mintSigner(t)
	c2 := dialSSH(t, addr, n2)
	for _, tc := range []struct{ tok, wantSub, metricResult string }{
		{singleUse, "exit 1", "rev_mismatch"},
		{expired, "expired", "expired"},
		{"tk_notvalid.sig", "invalid", "invalid"},
	} {
		if out, _, code := runSSH(t, c2, "connect --ticket "+tc.tok); code != 0 || !strings.Contains(out, tc.wantSub) {
			t.Fatalf("ticket %s = (%d, %q)", tc.metricResult, code, out)
		}
		if got := gatherMetricValue(t, s, "tunn_pair_attempts_total", map[string]string{"result": tc.metricResult}); got != 1 {
			t.Fatalf("tunn_pair_attempts_total{%s} = %v, want 1", tc.metricResult, got)
		}
	}
	if got := gatherMetricValue(t, s, "tunn_pair_attempts_total", map[string]string{"result": "ok"}); got != 1 {
		t.Fatalf("tunn_pair_attempts_total{ok} = %v, want 1", got)
	}

	// 5th attempt hits per-IP rate limit without enrolling key.
	n3, n3Key := mintSigner(t)
	if out, _, code := runSSH(t, dialSSH(t, addr, n3), "connect --ticket "+reusable); code != 0 || !strings.Contains(out, "too many ticket attempts") || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("rate-limited ticket = (%d, %q)", code, out)
	}
	if got := gatherMetricValue(t, s, "tunn_pair_attempts_total", map[string]string{"result": "rate_limited_ip"}); got != 1 {
		t.Fatalf("tunn_pair_attempts_total{rate_limited_ip} = %v, want 1", got)
	}
	if _, ok, _ := s.Mesh.Store.Lookup(n3Key); ok {
		t.Fatal("rate-limited key unexpectedly enrolled")
	}
}

func TestConnectTicketUpstreamResolution(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(upstream.Close)

	dir := t.TempDir()
	clientBin := filepath.Join(dir, "tunn")
	_ = os.WriteFile(clientBin, []byte("fake-tunn-client"), 0o755)
	s := newSSHTestServer(t, Config{
		RoomsDir:      filepath.Join(dir, "rooms"),
		ClientPath:    clientBin,
		ExecUpstreams: map[string]ExecUpstreamSpec{"now": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}}},
	})
	addr := listenSSHTest(t, s, false).Addr().String()
	room := mustCreateRoom(t, s, testKey(t))

	for _, tc := range []struct{ name, ticketUp, wantUp string }{
		{"configured", "now", "now"},
		{"unconfigured", "unknown-svc", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok, err := s.mintTicket(room.ID, 0, tc.ticketUp, 5*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			signer, key := mintSigner(t)
			if out := mustRunSSH(t, dialSSH(t, addr, signer), "connect --ticket "+tok); !strings.Contains(out, `exec "$bin" connect --relay`) {
				t.Fatalf("connect --ticket unexpected:\n%s", out)
			}
			res, ok, err := s.Mesh.Store.Lookup(key)
			if err != nil || !ok || !res.IsNode() {
				t.Fatalf("Lookup = (%+v, %v, %v)", res, ok, err)
			}
			want := tc.wantUp
			if want != "" {
				want += "/" + res.Node.Name
			}
			if res.Node.Upstream != want {
				t.Fatalf("Node.Upstream = %q, want %q", res.Node.Upstream, want)
			}
		})
	}
}

func TestExposeHostKeyDerivationAndDomainSeparation(t *testing.T) {
	t.Parallel()
	pem1, _ := mintHostKeyPEM(t)
	pem2, _ := mintHostKeyPEM(t)
	s1 := newSSHTestServer(t, Config{HostKeyPEM: pem1})
	s2 := newSSHTestServer(t, Config{HostKeyPEM: pem1})
	sOther := newSSHTestServer(t, Config{HostKeyPEM: pem2})

	if len(s1.exposeHostKey) != 32 || string(s1.exposeHostKey) == string(s1.ticketKey) {
		t.Fatalf("exposeHostKey invalid or collided with ticketKey (len=%d)", len(s1.exposeHostKey))
	}
	lbl1 := mustExposeLabel(t, s1, "amber-otter-3k9m2a", "web")
	lbl2 := mustExposeLabel(t, s2, "amber-otter-3k9m2a", "web")
	lblOther := mustExposeLabel(t, sOther, "amber-otter-3k9m2a", "web")
	if lbl1 != lbl2 || lbl1 == lblOther {
		t.Fatalf("labels = (%q, %q, %q), want lbl1==lbl2!=lblOther", lbl1, lbl2, lblOther)
	}

	// Ephemeral host key derives valid 32-byte key.
	sEph, err := New(Config{Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	defer sEph.Close()
	if len(sEph.exposeHostKey) != 32 {
		t.Fatalf("ephemeral exposeHostKey len = %d, want 32", len(sEph.exposeHostKey))
	}
	mustExposeLabel(t, sEph, "amber-otter-3k9m2a", "web")

	// Non-Ed25519 (ECDSA) host key derives deterministic exposeHostKey via PKCS#8 IKM.
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecBlock, err := gossh.MarshalPrivateKey(ecPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	ecPEM := pem.EncodeToMemory(ecBlock)
	sEC1 := newSSHTestServer(t, Config{HostKeyPEM: ecPEM})
	sEC2 := newSSHTestServer(t, Config{HostKeyPEM: ecPEM})
	if mustExposeLabel(t, sEC1, "amber-otter-3k9m2a", "web") != mustExposeLabel(t, sEC2, "amber-otter-3k9m2a", "web") {
		t.Fatal("ECDSA edges derived different labels")
	}
}
