package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func mintECDSAP384Signer(t *testing.T) (gossh.Signer, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if got := signer.PublicKey().Type(); got != gossh.KeyAlgoECDSA384 {
		t.Fatalf("signer key type = %q, want %q", got, gossh.KeyAlgoECDSA384)
	}
	return signer, store.KeyString(signer.PublicKey())
}

// TestECDSAP384RoomAuthInfoAndJump verifies end-to-end :22 room creation,
// device enrollment, `info --json`, and `direct-tcpip` jump relay to an online
// node for an OpenSSH 10.7 default ecdsa-sha2-nistp384 caller key.
func TestECDSAP384RoomAuthInfoAndJump(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	ownerSigner, _ := mintECDSAP384Signer(t)
	dev2Signer, dev2Key := mintECDSAP384Signer(t)
	unknownSigner, _ := mintECDSAP384Signer(t)

	// 1. Create a room via :22 using the P-384 caller key.
	cOwner := dialSSH(t, addr, ownerSigner)
	type roomCreateResp struct {
		Room string `json:"room"`
		Self string `json:"self"`
		Rev  uint64 `json:"rev"`
	}
	created := mustRunSSHJSON[roomCreateResp](t, cOwner, "room create --name p384-laptop --json")
	if created.Room == "" || created.Self != "p384-laptop" || created.Rev < 1 {
		t.Fatalf("room create(P-384) = %+v", created)
	}

	// 2. Enroll a second P-384 device key via SSH CLI and authenticate as it.
	added := mustRunSSHJSON[deviceJSON](t, cOwner, "device add --key "+dev2Key+" --name p384-desk --json")
	if added.Name != "p384-desk" || added.Fingerprint != gossh.FingerprintSHA256(dev2Signer.PublicKey()) {
		t.Fatalf("device add(P-384) = %+v", added)
	}

	// 3. Connect an online node whose SSH stream echoes payloads back.
	nodeKey := testKey(t)
	mustAddNode(t, s, created.Room, nodeKey, "workstation-a")
	nodeSess := connectFakeNode(t, s, nodeKey)
	waitFor(t, "workstation-a online", func() bool { return len(s.Mesh.Online(created.Room)) == 1 })
	go func() {
		for {
			st, err := nodeSess.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				h, err := proto.ReadStreamHeader(st)
				if err != nil || h.Kind != proto.StreamSSH {
					return
				}
				_, _ = io.Copy(st, st)
			}()
		}
	}()

	// 4. Run `info --json` over :22 as both P-384 devices.
	cDev2 := dialSSH(t, addr, dev2Signer)
	for label, tc := range map[string]struct {
		client   *gossh.Client
		wantSelf string
	}{
		"owner":   {cOwner, "p384-laptop"},
		"device2": {cDev2, "p384-desk"},
	} {
		out := mustRunSSH(t, tc.client, "info --json")
		var info infoOutput
		if err := json.Unmarshal([]byte(out), &info); err != nil {
			t.Fatalf("%s info --json unmarshal: %v\n%s", label, err, out)
		}
		if info.Room != created.Room || info.Self != tc.wantSelf {
			t.Fatalf("%s info = (room=%q self=%q), want (%q, %q)", label, info.Room, info.Self, created.Room, tc.wantSelf)
		}
		if len(info.Nodes) != 1 || info.Nodes[0].Name != "workstation-a" || info.Nodes[0].Status != "online" {
			t.Fatalf("%s info.Nodes = %+v, want workstation-a online", label, info.Nodes)
		}
	}

	// 5. Open a direct-tcpip jump stream (`ssh -J` / `tunn dial` relay path)
	//    authenticated with the P-384 key and verify bidirectional data transfer.
	ch, err := cDev2.Dial("tcp", "workstation-a.tunn:22")
	if err != nil {
		t.Fatalf("P-384 direct-tcpip dial to workstation-a.tunn: %v", err)
	}
	const payload = "hello-p384-jump-relay"
	if _, err := io.WriteString(ch, payload); err != nil {
		_ = ch.Close()
		t.Fatalf("write to jump stream: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(ch, got); err != nil {
		_ = ch.Close()
		t.Fatalf("read from jump stream: %v", err)
	}
	_ = ch.Close()
	if string(got) != payload {
		t.Fatalf("jump echo = %q, want %q", got, payload)
	}

	// 6. Unauthorized P-384 caller is denied on both `info` and `direct-tcpip`.
	cUnk := dialSSH(t, addr, unknownSigner)
	if _, _, code := runSSH(t, cUnk, "info"); code == 0 {
		t.Fatal("unknown P-384 key unexpectedly succeeded on info")
	}
	if conn, err := cUnk.Dial("tcp", "workstation-a.tunn:22"); err == nil {
		_ = conn.Close()
		t.Fatal("unknown P-384 key unexpectedly opened direct-tcpip stream")
	}

	// 7. Revoking dev2 blocks subsequent direct-tcpip dials.
	mustRunSSH(t, cOwner, "device revoke p384-desk")
	if conn, err := cDev2.Dial("tcp", "workstation-a.tunn:22"); err == nil {
		_ = conn.Close()
		t.Fatal("revoked P-384 device unexpectedly opened direct-tcpip stream")
	}
}

// TestECDSAP384ExposeAuth verifies end-to-end `expose@tunn.sh` reverse
// forwarding and public HTTP delivery when authenticated with an
// ecdsa-sha2-nistp384 device key, and verifies unknown P-384 keys are denied.
func TestECDSAP384ExposeAuth(t *testing.T) {
	t.Parallel()
	s, sshAddr, webAddr := startExposeE2EServer(t, Config{
		exposeGraceWindow: 20 * time.Millisecond,
	})

	devSigner, devKey := mintECDSAP384Signer(t)
	unknownSigner, _ := mintECDSAP384Signer(t)
	room := mustCreateRoom(t, s, devKey)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello-p384-expose:" + r.URL.Path))
	})
	_, _ = openExposeTunnel(t, sshAddr, devSigner, "p384app:80", "", handler)

	label := mustExposeLabel(t, s, room.ID, "p384app")
	waitForRouteActive(t, s, label)
	mustExposeGet(t, webAddr, label+"."+testExposeDomain, "/check", http.StatusOK, "hello-p384-expose:/check")

	// Unknown P-384 key must be rejected by expose@.
	cUnk := dialSSHAs(t, sshAddr, "expose", unknownSigner)
	if ln, err := cUnk.Listen("tcp", "p384denied:80"); err == nil {
		_ = ln.Close()
		t.Fatal("unknown P-384 key unexpectedly allowed expose tcpip-forward")
	}
	if _, stderr, code := runSSH(t, cUnk, ""); code == 0 || !strings.Contains(stderr, "permission denied") {
		t.Fatalf("unknown P-384 expose session = (%d, %q), want permission denied", code, stderr)
	}
}

// TestKeylessBootstrapExplicitlyUsesEd25519 verifies that keyless bootstrap
// scripts continue to explicitly pass `-t ed25519` to `ssh-keygen` so OpenSSH
// 10.7's default switch to P-384 does not alter keyless onboarding.
func TestKeylessBootstrapExplicitlyUsesEd25519(t *testing.T) {
	t.Parallel()
	pub := ParsePublic("tunn.sh")

	shScript := keylessBootstrapScript(pub, "connect")
	if !strings.Contains(shScript, "ssh-keygen -q -t ed25519") {
		t.Fatalf("POSIX keyless bootstrap script missing explicit `-t ed25519`:\n%s", shScript)
	}

	ps1Script := keylessBootstrapScriptPS1(pub, "connect --ps1")
	if !strings.Contains(ps1Script, "-q -t ed25519") {
		t.Fatalf("PowerShell keyless bootstrap script missing explicit `-t ed25519`:\n%s", ps1Script)
	}
}
