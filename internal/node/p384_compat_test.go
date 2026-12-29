package node

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	tunndial "tunn.sh/internal/x/link/dial"
)

func testP384Pair(t *testing.T) (ssh.Signer, string, string) {
	t.Helper()
	ecPriv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(ecPriv)
	if err != nil {
		t.Fatal(err)
	}
	if got := signer.PublicKey().Type(); got != ssh.KeyAlgoECDSA384 {
		t.Fatalf("signer key type = %q, want %q", got, ssh.KeyAlgoECDSA384)
	}
	fp := ssh.FingerprintSHA256(signer.PublicKey())
	authLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	return signer, fp, authLine
}

// TestInnerSSHAndExitAuthWithECDSAP384Signer verifies that an OpenSSH 10.7
// default ecdsa-sha2-nistp384 caller key authenticates cleanly against both
// the node's inner SSH server and its Direct QUIC Exit Node, revokes cleanly
// on setKeys removal, and is cleanly skipped (without error or panic) for
// tunn-alert-v1 E2EE push DEK wraps.
func TestInnerSSHAndExitAuthWithECDSAP384Signer(t *testing.T) {
	t.Parallel()
	p384Signer, p384FP, p384AuthLine := testP384Pair(t)
	unknownP384Signer, _, _ := testP384Pair(t)

	// 1. Inner SSH server accepts authorized ecdsa-sha2-nistp384 caller key,
	//    rejects unauthorized P-384 key, and terminates live sessions on revoke.
	t.Run("inner_ssh", func(t *testing.T) {
		t.Parallel()
		_, hostPriv, _, _ := testEd25519Pair(t)
		srv := newInnerServer(hostPriv, "")
		srv.setKeys([]string{p384AuthLine})

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go srv.serveConn(c)
			}
		}()

		// Unauthorized P-384 key must fail auth.
		cBad, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if ccBad, _, _, err := ssh.NewClientConn(cBad, ln.Addr().String(), &ssh.ClientConfig{
			User:            "tunn",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(unknownP384Signer)},
			HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
			Timeout:         5 * time.Second,
		}); err == nil {
			_ = ccBad.Close()
			t.Fatal("unauthorized P-384 key unexpectedly authenticated to inner SSH")
		}
		_ = cBad.Close()

		// Authorized P-384 key authenticates cleanly.
		c1, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c1.Close()

		clientConn, chans, reqs, err := ssh.NewClientConn(c1, ln.Addr().String(), &ssh.ClientConfig{
			User:            "tunn",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(p384Signer)},
			HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("ssh.NewClientConn with P-384 signer failed: %v", err)
		}
		client := ssh.NewClient(clientConn, chans, reqs)
		defer client.Close()

		// Revoking the P-384 key must tear down the live inner SSH connection.
		waitDone := make(chan error, 1)
		go func() { waitDone <- client.Wait() }()
		srv.setKeys(nil)
		select {
		case <-waitDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for revoked P-384 inner SSH session to close")
		}
	})

	// 2. Direct QUIC Exit Node auth accepts ecdsa-sha2-nistp384 signer, relays
	//    TCP traffic over Stream 1, and sends NoticeRevoked on setKeys(nil).
	t.Run("exit_node_quic", func(t *testing.T) {
		t.Parallel()
		echoAddr, stopEcho := startLocalTCPEcho(t)
		defer stopEcho()

		srv, dl, hostKeyLine, cleanup := newTestDirectNode(t, echoAddr, []string{p384AuthLine})
		defer cleanup()

		rt := newFakeExitRelayTransport(func(req link.PunchReq) (link.PunchResp, error) {
			_ = dl.HandlePunch(context.Background(), link.PunchReq{Token: req.Token})
			return link.PunchResp{
				OK:         true,
				HostKey:    hostKeyLine,
				Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.Port()}},
			}, nil
		}, nil)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		ec, err := tunndial.DialExitQUIC(ctx, tunndial.Config{
			Target:         "exit-box.tunn",
			StunPrimary:    "off",
			RelayTransport: rt,
		})
		if err != nil {
			t.Fatalf("DialExitQUIC: %v", err)
		}
		defer ec.Close()

		sess, err := exit.DialSession(ctx, ec.Conn, nil, func(context.Context) ([]ssh.Signer, func(), error) {
			return []ssh.Signer{p384Signer}, func() {}, nil
		})
		if err != nil {
			t.Fatalf("exit.DialSession with P-384 signer failed: %v", err)
		}
		defer sess.Close()
		if got := sess.AuthFingerprint(); got != p384FP {
			t.Fatalf("AuthFingerprint = %q, want %q", got, p384FP)
		}

		stream, err := sess.DialTCP(ctx, "93.184.216.34", 80)
		if err != nil {
			t.Fatalf("DialTCP: %v", err)
		}
		const msg = "hello-p384-exit"
		if _, err := stream.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(stream, buf); err != nil {
			t.Fatal(err)
		}
		if string(buf) != msg {
			t.Fatalf("echo = %q, want %q", string(buf), msg)
		}
		_ = stream.Close()

		srv.setKeys(nil)
		select {
		case code := <-sess.Notices():
			if code != exit.NoticeRevoked {
				t.Fatalf("notice = %d, want NoticeRevoked", code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for NoticeRevoked after revoking P-384 key")
		}
	})

	// 3. Intentional non-goal: parseRecipientKey and setKeys cleanly skip P-384
	//    for tunn-alert-v1 E2EE push DEK wraps without errors or panics while
	//    keeping the P-384 key authorized for SSH/Exit.
	t.Run("e2ee_recipient_cleanly_skipped", func(t *testing.T) {
		t.Parallel()
		if _, ok := parseRecipientKey(p384Signer.PublicKey()); ok {
			t.Fatal("parseRecipientKey(P-384) = ok, want false (clean skip)")
		}

		_, hostPriv, _, _ := testEd25519Pair(t)
		srv := newInnerServer(hostPriv, "")
		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		srv.agents = obs
		srv.setKeys([]string{p384AuthLine})

		srv.mu.RLock()
		authorized := srv.keys[string(p384Signer.PublicKey().Marshal())] && srv.fps[p384FP]
		srv.mu.RUnlock()
		if !authorized {
			t.Fatal("P-384 key missing from innerServer authorized key/fingerprint maps")
		}

		obs.ctrlMu.Lock()
		recips := obs.recipients
		obs.ctrlMu.Unlock()
		if len(recips) != 0 {
			t.Fatalf("len(recipients) = %d, want 0 for P-384-only room", len(recips))
		}

		env, ok, err := sealAlertEnvelope(proto.Agent{Tab: "pane-1", State: "blocked"}, "snippet", hostPriv, "amber-fox-42", "workstation-a", recips)
		if err != nil || !ok || env == nil || len(env.Keys) != 0 {
			t.Fatalf("sealAlertEnvelope(P-384-only room) = (%+v, %v, %v), want envelope with 0 wrapped keys", env, ok, err)
		}
	})
}
