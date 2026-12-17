package server

import (
	"crypto/ed25519"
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
	tok, err := s1.mintTicketAt("amber-otter-123456", 7, now, 5*time.Minute)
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
	if claims.RoomID != "amber-otter-123456" || claims.ExpectedRev != 7 || claims.Exp != now.Add(5*time.Minute).Unix() {
		t.Fatalf("claims = %+v, want room=amber-otter-123456 rev=7 exp=%d", claims, now.Add(5*time.Minute).Unix())
	}

	// Reusable ticket (expectedRev == 0).
	reusable, err := s1.mintTicketAt("amber-otter-123456", 0, now, 5*time.Minute)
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
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			RoomID string   `json:"room_id"`
			Args   []string `json:"args"`
			Ticket string   `json:"ticket"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		capturedTicket = req.Ticket
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "rig ok\n")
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
		RigUpstream: upstream.URL,
		RigSecret:   "ticket-e2e-secret",
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	adminSigner, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}

	// 1. `ssh tunn.sh rig new` delivers a tk_... ticket in POST /v1/ssh/exec.
	adminClient := dialSSH(t, addr, adminSigner)
	out, errOut, code := runSSH(t, adminClient, "rig new")
	if code != 0 || out != "rig ok\n" || errOut != "" {
		t.Fatalf("rig new = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "rig ok\n")
	}
	if !strings.HasPrefix(capturedTicket, ticketPrefix) {
		t.Fatalf("capturedTicket = %q, want %q prefix", capturedTicket, ticketPrefix)
	}
	ticket := capturedTicket

	// 2. An already-enrolled node running `connect --ticket` gets alreadyNodeScript
	//    and does NOT burn the ticket.
	roomB, err := s.Mesh.Store.CreateRoom(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	existingNodeSigner, existingNodeKey := mintSigner(t)
	existingNode, err := s.Mesh.Enroll(roomB.ID, existingNodeKey)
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
	expiredTicket, err := s.mintTicketAt(room.ID, 0, time.Now().Add(-10*time.Minute), 5*time.Minute)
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
