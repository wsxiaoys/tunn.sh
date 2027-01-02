package node

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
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

func testP256Pair(t *testing.T) (*ecdh.PrivateKey, ssh.Signer, string, string) {
	t.Helper()
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecdhPriv, err := ecPriv.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(ecPriv)
	if err != nil {
		t.Fatal(err)
	}
	fp := ssh.FingerprintSHA256(signer.PublicKey())
	authLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	return ecdhPriv, signer, fp, authLine
}

func TestSetKeysCollectsMixedEd25519AndP256Recipients(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	edPub, _, edFP, edLine := testEd25519Pair(t)
	p256Priv, _, p256FP, p256Line := testP256Pair(t)

	// P-384 and RSA keys should remain SSH-authorized but be skipped for E2EE DEK wraps.
	p384Priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384Pub, err := ssh.NewPublicKey(&p384Priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	p384FP := ssh.FingerprintSHA256(p384Pub)
	p384Line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(p384Pub)))

	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaPub, err := ssh.NewPublicKey(&rsaPriv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	rsaFP := ssh.FingerprintSHA256(rsaPub)
	rsaLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(rsaPub)))

	srv := newInnerServer(hostPriv, "")
	hub := NewUplinkHub()
	srv.uplink = hub

	srv.setKeys([]string{edLine, p256Line, p384Line, rsaLine, "not-a-valid-key"})

	hub.mu.Lock()
	recips := hub.recipients
	hub.mu.Unlock()

	if len(recips) != 2 {
		t.Fatalf("len(recipients) = %d, want 2 (ed25519 + p256): %+v", len(recips), recips)
	}
	if gotEd, ok := recips[edFP]; !ok || !bytes.Equal(gotEd.Ed25519, edPub) || gotEd.P256 != nil {
		t.Fatalf("ed25519 recipient mismatch: ok=%v got=%+v", ok, gotEd)
	}
	if gotP256, ok := recips[p256FP]; !ok || gotP256.P256 == nil || !bytes.Equal(gotP256.P256.Bytes(), p256Priv.PublicKey().Bytes()) || len(gotP256.Ed25519) != 0 {
		t.Fatalf("p256 recipient mismatch: ok=%v got=%+v", ok, gotP256)
	}
	if _, ok := recips[p384FP]; ok {
		t.Fatal("P-384 key unexpectedly added to E2EE recipients")
	}
	if _, ok := recips[rsaFP]; ok {
		t.Fatal("RSA key unexpectedly added to E2EE recipients")
	}
}

func TestMixedRoomAlertAndAgentsSealOpenAndTamper(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, hostKeyLine := testEd25519Pair(t)
	edPub, edPriv, edFP, _ := testEd25519Pair(t)
	p256Priv, _, p256FP, _ := testP256Pair(t)
	wrongP256Priv, _, _, _ := testP256Pair(t)
	p384Priv, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	const (
		roomID   = "hazy-gecko-59"
		nodeName = "workstation-a"
	)

	recipients := map[string]proto.RecipientKey{
		edFP:              proto.Ed25519Recipient(edPub),
		p256FP:            proto.P256Recipient(p256Priv.PublicKey()),
		"SHA256:bad-p384": proto.P256Recipient(p384Priv.PublicKey()), // non-P256 skipped
	}

	agent := proto.Agent{
		Tab:            "pane-1",
		Title:          "fix bug",
		App:            "claude",
		Workspace:      "ws-1",
		WorkspaceLabel: "api",
		State:          "blocked",
		Kind:           "permission",
		Msg:            "Allow push?",
		Since:          "2026-12-04T12:00:00Z",
	}

	// 1. AlertEnvelope sealed for mixed room.
	alertPlain, _ := json.Marshal(proto.AlertPayload{V: proto.AlertPayloadVersion, Agent: agent, Snippet: "❯ 1. Yes\n2. No"})
	alertID := proto.AlertID(roomID, nodeName, agent.Tab, agent.State, agent.Since)
	env, err := sealOpaquePushEnvelope(alertID, alertPlain, hostPriv, roomID, recipients, rand.Reader)
	if err != nil || env == nil {
		t.Fatalf("sealOpaquePushEnvelope = (%+v, %v)", env, err)
	}
	if len(env.Keys) != 2 {
		t.Fatalf("len(env.Keys) = %d, want 2", len(env.Keys))
	}
	// Verify wire lengths: Ed25519 = 92 bytes, P-256 = 125 bytes (prefix 0x04).
	edWrap, err := base64.StdEncoding.DecodeString(env.Keys[edFP])
	if err != nil || len(edWrap) != proto.X25519PushWrappedDEKSize {
		t.Fatalf("ed25519 alert wrap len=%d err=%v, want %d", len(edWrap), err, proto.X25519PushWrappedDEKSize)
	}
	p256Wrap, err := base64.StdEncoding.DecodeString(env.Keys[p256FP])
	if err != nil || len(p256Wrap) != proto.P256WrappedDEKSize || p256Wrap[0] != 0x04 {
		t.Fatalf("p256 alert wrap len=%d prefix=%#x err=%v", len(p256Wrap), p256Wrap[0], err)
	}

	// Both devices open the alert.
	gotEdAlert := openTestAlert(t, *env, roomID, hostKeyLine, edPriv.Seed(), edFP)
	p256Dec := proto.NewSoftwareP256Decryptor(p256Priv, p256FP)
	gotP256Alert, ok := openTestPushAlertP256(*env, roomID, hostKeyLine, p256Dec)
	if !ok {
		t.Fatal("OpenAlertWithP256 failed on mixed-room alert")
	}
	if gotP256Alert.Agent.Tab != gotEdAlert.Agent.Tab || gotP256Alert.Snippet != gotEdAlert.Snippet {
		t.Fatalf("alert mismatch between Ed25519 and P-256:\ned:   %+v\np256: %+v", gotEdAlert, gotP256Alert)
	}

	// Tampered CT and wrong P-256 key fail closed.
	wrongP256Dec := proto.NewSoftwareP256Decryptor(wrongP256Priv, p256FP)
	if _, ok := openTestPushAlertP256(*env, roomID, hostKeyLine, wrongP256Dec); ok {
		t.Fatal("OpenAlertWithP256 succeeded with wrong key")
	}
	tamperedEnv := *env
	rawCT, _ := base64.StdEncoding.DecodeString(env.CT)
	rawCT[len(rawCT)-1] ^= 0x01
	tamperedEnv.CT = base64.StdEncoding.EncodeToString(rawCT)
	if _, ok := openTestPushAlertP256(tamperedEnv, roomID, hostKeyLine, p256Dec); ok {
		t.Fatal("OpenAlertWithP256 succeeded on tampered CT")
	}
	// Cross-format check: Ed25519 wrapped DEK passed to P-256 decryptor fails closed.
	swappedAlert := *env
	swappedAlert.Keys = map[string]string{p256FP: env.Keys[edFP]}
	if _, ok := openTestPushAlertP256(swappedAlert, roomID, hostKeyLine, p256Dec); ok {
		t.Fatal("OpenAlertWithP256 accepted Ed25519 wrapped DEK")
	}

	// 2. AgentsBlob sealed for mixed room.
	agentsPlain, _ := json.Marshal(struct {
		Agents []proto.Agent `json:"agents"`
	}{Agents: []proto.Agent{agent}})
	blob, _, err := sealOpaquePresenceBlob(agentsPlain, hostPriv, roomID, recipients, rand.Reader)
	if err != nil || blob == nil {
		t.Fatalf("sealOpaquePresenceBlob = (%+v, %v)", blob, err)
	}
	if len(blob.Keys) != 2 {
		t.Fatalf("len(blob.Keys) = %d, want 2", len(blob.Keys))
	}
	edAgentsWrap, err := base64.StdEncoding.DecodeString(blob.Keys[edFP])
	if err != nil || len(edAgentsWrap) != 80 {
		t.Fatalf("ed25519 agents wrap len=%d err=%v, want 80", len(edAgentsWrap), err)
	}
	p256AgentsWrap, err := base64.StdEncoding.DecodeString(blob.Keys[p256FP])
	if err != nil || len(p256AgentsWrap) != proto.P256WrappedDEKSize || p256AgentsWrap[0] != 0x04 {
		t.Fatalf("p256 agents wrap len=%d err=%v, want %d", len(p256AgentsWrap), err, proto.P256WrappedDEKSize)
	}

	// Both devices decrypt their own wrapped DEK.
	gotEdAgents, ok := openTestPresenceAgentsEd(proto.PresenceBlob{
		CT:   blob.CT,
		Sig:  blob.Sig,
		Keys: map[string]string{edFP: blob.Keys[edFP]},
	}, roomID, hostKeyLine, edPriv.Seed())
	if !ok || len(gotEdAgents) != 1 || gotEdAgents[0].Tab != "pane-1" {
		t.Fatalf("OpenAgentsBlob(ed25519) = (%+v, %v)", gotEdAgents, ok)
	}
	gotP256Agents, ok := openTestPresenceAgentsP256(*blob, roomID, hostKeyLine, p256Dec)
	if !ok || !proto.AgentsEqual(gotP256Agents, gotEdAgents) {
		t.Fatalf("OpenAgentsWithP256 = (%+v, %v), want %+v", gotP256Agents, ok, gotEdAgents)
	}

	// Wrong key and tampered CT fail closed on AgentsBlob.
	if _, ok := openTestPresenceAgentsP256(*blob, roomID, hostKeyLine, wrongP256Dec); ok {
		t.Fatal("OpenAgentsWithP256 succeeded with wrong key")
	}
	tamperedBlob := *blob
	rawBlobCT, _ := base64.StdEncoding.DecodeString(blob.CT)
	rawBlobCT[len(rawBlobCT)-1] ^= 0x01
	tamperedBlob.CT = base64.StdEncoding.EncodeToString(rawBlobCT)
	if _, ok := openTestPresenceAgentsP256(tamperedBlob, roomID, hostKeyLine, p256Dec); ok {
		t.Fatal("OpenAgentsWithP256 succeeded on tampered CT")
	}
}

func TestInnerSSHAndExitAuthWithECDSAP256Signer(t *testing.T) {
	t.Parallel()
	_, p256Signer, _, p256AuthLine := testP256Pair(t)

	// 1. Inner SSH server accepts ecdsa-sha2-nistp256 authorized caller key.
	t.Run("inner_ssh", func(t *testing.T) {
		_, hostPriv, _, _ := testEd25519Pair(t)
		srv := newInnerServer(hostPriv, "")
		srv.setKeys([]string{p256AuthLine})

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		done := make(chan struct{})
		go func() {
			defer close(done)
			c, err := ln.Accept()
			if err != nil {
				return
			}
			srv.serveConn(c)
		}()

		c1, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c1.Close()

		clientConn, chans, reqs, err := ssh.NewClientConn(c1, ln.Addr().String(), &ssh.ClientConfig{
			User:            "tunn",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(p256Signer)},
			HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("ssh.NewClientConn with P-256 signer failed: %v", err)
		}
		client := ssh.NewClient(clientConn, chans, reqs)
		_ = client.Close()
		<-done
	})

	// 2. Direct QUIC Exit Node auth accepts ecdsa-sha2-nistp256 signer and revokes cleanly.
	t.Run("exit_node_quic", func(t *testing.T) {
		echoAddr, stopEcho := startLocalTCPEcho(t)
		defer stopEcho()

		srv, dl, hostKeyLine, cleanup := newTestDirectNode(t, echoAddr, []string{p256AuthLine})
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
			return []ssh.Signer{p256Signer}, func() {}, nil
		})
		if err != nil {
			t.Fatalf("exit.DialSession with P-256 signer failed: %v", err)
		}
		defer sess.Close()

		stream, err := sess.DialTCP(ctx, "93.184.216.34", 80)
		if err != nil {
			t.Fatalf("DialTCP: %v", err)
		}
		const msg = "hello-p256-exit"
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

		// Revoking the P-256 key closes the live exit session.
		srv.setKeys(nil)
		select {
		case code := <-sess.Notices():
			if code != exit.NoticeRevoked {
				t.Fatalf("notice = %d, want NoticeRevoked", code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for NoticeRevoked after revoking P-256 key")
		}
	})
}

func openTestPushAlertP256(env proto.PushEnvelope, roomID, hostKey string, dec *proto.P256Decryptor) (proto.AlertPayload, bool) {
	plain, ok := proto.OpenPushWithP256(env, roomID, hostKey, dec)
	if !ok {
		return proto.AlertPayload{}, false
	}
	return proto.ParseAlertPayload(plain)
}

func openTestPresenceAgentsEd(blob proto.PresenceBlob, roomID, hostKey string, seed []byte) ([]proto.Agent, bool) {
	plain, ok := proto.OpenPresenceBlob(blob, roomID, hostKey, seed)
	if !ok {
		return nil, false
	}
	return proto.ParseAgentsPayload(plain)
}

func openTestPresenceAgentsP256(blob proto.PresenceBlob, roomID, hostKey string, dec *proto.P256Decryptor) ([]proto.Agent, bool) {
	plain, ok := proto.OpenPresenceWithP256(blob, roomID, hostKey, dec)
	if !ok {
		return nil, false
	}
	return proto.ParseAgentsPayload(plain)
}

func testEd25519Pair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	fp := ssh.FingerprintSHA256(sshPub)
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	return pub, priv, fp, line
}

func openTestAlert(t *testing.T, env proto.PushEnvelope, roomID, hostKeyLine string, edSeed []byte, edFP string) proto.AlertPayload {
	t.Helper()
	plain, ok := proto.OpenPushWithDecryptor(env, roomID, hostKeyLine, &proto.Ed25519Decryptor{FP: edFP, Seed: edSeed})
	if !ok {
		t.Fatal("OpenPushWithDecryptor failed")
	}
	got, ok := proto.ParseAlertPayload(plain)
	if !ok {
		t.Fatalf("ParseAlertPayload failed for %s", string(plain))
	}
	return got
}
