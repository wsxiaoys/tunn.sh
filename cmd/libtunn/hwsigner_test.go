package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/cryptobyte"
	"golang.org/x/crypto/cryptobyte/asn1"
	"golang.org/x/crypto/ssh"
	wgtun "golang.zx2c4.com/wireguard/tun"

	"tunn.sh/cmd/libtunn/internal/tunsession"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/x/link/dial"
)

type testHWKey struct {
	keyID   string
	priv    *ecdsa.PrivateKey
	pub     ssh.PublicKey
	pubLine string
	spec    string
}

func newTestHWKey(t *testing.T, keyID string) testHWKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	pub, err := ssh.NewPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	specBytes, err := json.Marshal(hardwareKeySpec{
		KeyID:            keyID,
		PublicKeyOpenSSH: pubLine,
	})
	if err != nil {
		t.Fatalf("marshal hardwareKeySpec: %v", err)
	}
	return testHWKey{
		keyID:   keyID,
		priv:    priv,
		pub:     pub,
		pubLine: pubLine,
		spec:    string(specBytes),
	}
}

func registerMockHWSigner(t *testing.T, keys map[string]*ecdsa.PrivateKey, calls *atomic.Int64) {
	t.Helper()
	setHardwareSignerCallback(func(keyID string, payload []byte) ([]byte, error) {
		if calls != nil {
			calls.Add(1)
		}
		priv, ok := keys[keyID]
		if !ok {
			return nil, fmt.Errorf("unknown hardware key %q", keyID)
		}
		digest := sha256.Sum256(payload)
		return ecdsa.SignASN1(rand.Reader, priv, digest[:])
	})
	t.Cleanup(func() { setHardwareSignerCallback(nil) })
}

func TestHardwareKeySpecParsing(t *testing.T) {
	t.Cleanup(func() { setHardwareSignerCallback(nil) })

	hw := newTestHWKey(t, "se.tunn.device.1")
	parsed, err := parseHardwareKeySpec("  " + hw.spec + "\n")
	if err != nil {
		t.Fatalf("parseHardwareKeySpec(valid): %v", err)
	}
	if parsed.keyID != hw.keyID {
		t.Fatalf("keyID = %q, want %q", parsed.keyID, hw.keyID)
	}
	if parsed.fp != ssh.FingerprintSHA256(hw.pub) {
		t.Fatalf("fp = %q, want %q", parsed.fp, ssh.FingerprintSHA256(hw.pub))
	}
	if len(parsed.ecdhPub.Bytes()) != proto.P256UncompressedPubSize {
		t.Fatalf("ecdhPub len = %d, want %d", len(parsed.ecdhPub.Bytes()), proto.P256UncompressedPubSize)
	}

	// Valid pubkey with comment is accepted.
	specWithComment := fmt.Sprintf(`{"hw_key_id":"%s","hw_public_key_openssh":"%s iphone@tunn"}`, hw.keyID, hw.pubLine)
	if _, err := parseHardwareKeySpec(specWithComment); err != nil {
		t.Fatalf("parseHardwareKeySpec(with comment): %v", err)
	}

	// Build rejected non-P-256 public keys.
	_, edPub, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edSSHPub, err := ssh.NewPublicKey(edPub.Public())
	if err != nil {
		t.Fatal(err)
	}
	edLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(edSSHPub)))

	p384Priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384SSHPub, err := ssh.NewPublicKey(&p384Priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	p384Line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(p384SSHPub)))

	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaSSHPub, err := ssh.NewPublicKey(&rsaPriv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	rsaLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(rsaSSHPub)))

	badSpecs := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"not_json", "not a json object"},
		{"malformed_json", `{"hw_key_id":"k1"`},
		{"trailing_json", hw.spec + ` {"extra":1}`},
		{"unknown_field", fmt.Sprintf(`{"hw_key_id":"k1","hw_public_key_openssh":%q,"extra":true}`, hw.pubLine)},
		{"empty_key_id", fmt.Sprintf(`{"hw_key_id":"","hw_public_key_openssh":%q}`, hw.pubLine)},
		{"whitespace_key_id", fmt.Sprintf(`{"hw_key_id":"   ","hw_public_key_openssh":%q}`, hw.pubLine)},
		{"nul_in_key_id", fmt.Sprintf(`{"hw_key_id":"k1\u0000tail","hw_public_key_openssh":%q}`, hw.pubLine)},
		{"empty_pub", `{"hw_key_id":"k1","hw_public_key_openssh":""}`},
		{"malformed_pub", `{"hw_key_id":"k1","hw_public_key_openssh":"ecdsa-sha2-nistp256 !!!"}`},
		{"pub_with_options", fmt.Sprintf(`{"hw_key_id":"k1","hw_public_key_openssh":"command=\"/bin/sh\" %s"}`, hw.pubLine)},
		{"multi_line_pub", fmt.Sprintf(`{"hw_key_id":"k1","hw_public_key_openssh":"%s\n%s"}`, hw.pubLine, hw.pubLine)},
		{"ed25519_rejected", fmt.Sprintf(`{"hw_key_id":"k1","hw_public_key_openssh":%q}`, edLine)},
		{"p384_rejected", fmt.Sprintf(`{"hw_key_id":"k1","hw_public_key_openssh":%q}`, p384Line)},
		{"rsa_rejected", fmt.Sprintf(`{"hw_key_id":"k1","hw_public_key_openssh":%q}`, rsaLine)},
	}
	for _, tc := range badSpecs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseHardwareKeySpec(tc.raw); err == nil {
				t.Fatalf("parseHardwareKeySpec(%s) succeeded, want error", tc.name)
			}
			if isHardwareKeySpec(tc.raw) {
				if _, err := parseSigner(tc.raw); err == nil {
					t.Fatalf("parseSigner(%s) succeeded, want error", tc.name)
				}
			}
		})
	}

	// Software PEM keys (both Ed25519 and P-256) keep working even with no hardware callback registered.
	setHardwareSignerCallback(nil)
	pemEd, _ := testKeyPEM(t)
	if signer, err := parseSigner(pemEd); err != nil || signer.PublicKey().Type() != ssh.KeyAlgoED25519 {
		t.Fatalf("parseSigner(ed25519 PEM) = (%v, %v), want ssh-ed25519", signer, err)
	}
	p256Block, err := ssh.MarshalPrivateKey(hw.priv, "")
	if err != nil {
		t.Fatal(err)
	}
	pemP256 := string(pem.EncodeToMemory(p256Block))
	if signer, err := parseSigner(pemP256); err != nil || signer.PublicKey().Type() != ssh.KeyAlgoECDSA256 {
		t.Fatalf("parseSigner(p256 PEM) = (%v, %v), want ecdsa-sha2-nistp256", signer, err)
	}
}

func TestHardwareSignerVerifyAndDEREdgeCases(t *testing.T) {
	hw := newTestHWKey(t, "se-edge-key")

	// Unset callback fails closed at parseSigner time.
	setHardwareSignerCallback(nil)
	if _, err := parseSigner(hw.spec); !errors.Is(err, errNoHardwareSignerCallback) {
		t.Fatalf("parseSigner with unset callback = %v, want %v", err, errNoHardwareSignerCallback)
	}

	var calls atomic.Int64
	var gotKeyID string
	var gotPayload []byte
	setHardwareSignerCallback(func(keyID string, payload []byte) ([]byte, error) {
		calls.Add(1)
		gotKeyID = keyID
		gotPayload = append([]byte(nil), payload...)
		digest := sha256.Sum256(payload)
		return ecdsa.SignASN1(rand.Reader, hw.priv, digest[:])
	})
	t.Cleanup(func() { setHardwareSignerCallback(nil) })

	signer, err := parseSigner(hw.spec)
	if err != nil {
		t.Fatalf("parseSigner(valid): %v", err)
	}

	// Sign normal and empty payloads; verify with pub.Verify().
	for _, msg := range [][]byte{[]byte("ssh-userauth-payload"), {}, bytes.Repeat([]byte("A"), 4096)} {
		sig, err := signer.Sign(rand.Reader, msg)
		if err != nil {
			t.Fatalf("Sign(len=%d): %v", len(msg), err)
		}
		if sig.Format != ssh.KeyAlgoECDSA256 {
			t.Fatalf("sig.Format = %q, want %q", sig.Format, ssh.KeyAlgoECDSA256)
		}
		if gotKeyID != hw.keyID {
			t.Fatalf("callback keyID = %q, want %q", gotKeyID, hw.keyID)
		}
		if !bytes.Equal(gotPayload, msg) {
			t.Fatalf("callback payload mismatch (got %d bytes, want %d bytes)", len(gotPayload), len(msg))
		}
		if err := hw.pub.Verify(msg, sig); err != nil {
			t.Fatalf("pub.Verify(len=%d): %v", len(msg), err)
		}
	}

	// AlgorithmSigner contract.
	algSigner := signer.(ssh.AlgorithmSigner)
	if sig, err := algSigner.SignWithAlgorithm(rand.Reader, []byte("alg-ok"), ssh.KeyAlgoECDSA256); err != nil {
		t.Fatalf("SignWithAlgorithm(ecdsa-sha2-nistp256): %v", err)
	} else if err := hw.pub.Verify([]byte("alg-ok"), sig); err != nil {
		t.Fatalf("Verify(alg-ok): %v", err)
	}
	if _, err := algSigner.SignWithAlgorithm(rand.Reader, []byte("alg-bad"), ssh.KeyAlgoED25519); err == nil {
		t.Fatal("SignWithAlgorithm(ssh-ed25519) succeeded, want error")
	}

	// Exercise real cryptographically valid signatures exhibiting both high-bit
	// (33-byte DER INTEGER with 0x00 sign prefix) and leading-zero (<=31-byte
	// DER INTEGER) r and s components, verifying every one with pub.Verify().
	var seenHighR, seenHighS, seenLeadZeroR, seenLeadZeroS bool
	for i := 0; i < 4096 && !(seenHighR && seenHighS && seenLeadZeroR && seenLeadZeroS); i++ {
		msg := []byte(fmt.Sprintf("edge-vector-%d", i))
		sig, err := signer.Sign(rand.Reader, msg)
		if err != nil {
			t.Fatalf("Sign(iter=%d): %v", i, err)
		}
		if err := hw.pub.Verify(msg, sig); err != nil {
			t.Fatalf("pub.Verify(iter=%d): %v", i, err)
		}
		var parsedSig struct {
			R *big.Int
			S *big.Int
		}
		if err := ssh.Unmarshal(sig.Blob, &parsedSig); err != nil {
			t.Fatalf("ssh.Unmarshal(iter=%d): %v", i, err)
		}
		rb := parsedSig.R.Bytes()
		sb := parsedSig.S.Bytes()
		if len(rb) == 32 && rb[0]&0x80 != 0 {
			seenHighR = true
		}
		if len(sb) == 32 && sb[0]&0x80 != 0 {
			seenHighS = true
		}
		if len(rb) <= 31 {
			seenLeadZeroR = true
		}
		if len(sb) <= 31 {
			seenLeadZeroS = true
		}
	}
	if !seenHighR || !seenHighS || !seenLeadZeroR || !seenLeadZeroS {
		t.Fatalf("did not observe all r/s edge cases: highR=%v highS=%v leadZeroR=%v leadZeroS=%v",
			seenHighR, seenHighS, seenLeadZeroR, seenLeadZeroS)
	}

	// Unregistering callback after signer construction fails closed on Sign.
	setHardwareSignerCallback(nil)
	if _, err := signer.Sign(rand.Reader, []byte("after-clear")); !errors.Is(err, errNoHardwareSignerCallback) {
		t.Fatalf("Sign after clearing callback = %v, want %v", err, errNoHardwareSignerCallback)
	}

	// Callback returning error propagates cleanly.
	boom := errors.New("secure enclave locked")
	setHardwareSignerCallback(func(string, []byte) ([]byte, error) { return nil, boom })
	if _, err := signer.Sign(rand.Reader, []byte("locked")); !errors.Is(err, boom) {
		t.Fatalf("Sign on callback error = %v, want %v", err, boom)
	}

	// Malformed / non-canonical DER signatures must be rejected.
	makeDER := func(rBytes, sBytes []byte) []byte {
		var b cryptobyte.Builder
		b.AddASN1(asn1.SEQUENCE, func(b *cryptobyte.Builder) {
			b.AddASN1(asn1.INTEGER, func(b *cryptobyte.Builder) { b.AddBytes(rBytes) })
			b.AddASN1(asn1.INTEGER, func(b *cryptobyte.Builder) { b.AddBytes(sBytes) })
		})
		out, err := b.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	order := elliptic.P256().Params().N
	orderBytes := append([]byte{0x00}, order.Bytes()...)
	orderPlusOneBytes := append([]byte{0x00}, new(big.Int).Add(order, big.NewInt(1)).Bytes()...)
	validDER := makeDER([]byte{0x01}, []byte{0x02})

	badDERs := []struct {
		name string
		raw  []byte
	}{
		{"empty", nil},
		{"raw_64_r_s_not_der", bytes.Repeat([]byte{0x11}, 64)},
		{"wrong_sequence_tag", []byte{0x31, 0x06, 0x02, 0x01, 0x01, 0x02, 0x01, 0x02}},
		{"long_form_length", []byte{0x30, 0x81, 0x06, 0x02, 0x01, 0x01, 0x02, 0x01, 0x02}},
		{"truncated", validDER[:len(validDER)-1]},
		{"trailing_byte", append(append([]byte(nil), validDER...), 0x00)},
		{"extra_integer", func() []byte {
			var b cryptobyte.Builder
			b.AddASN1(asn1.SEQUENCE, func(b *cryptobyte.Builder) {
				b.AddASN1Int64(1)
				b.AddASN1Int64(2)
				b.AddASN1Int64(3)
			})
			out, _ := b.Bytes()
			return out
		}()},
		{"non_minimal_leading_zero", makeDER([]byte{0x00, 0x01}, []byte{0x02})},
		{"negative_r", makeDER([]byte{0x80, 0x01}, []byte{0x02})},
		{"negative_s", makeDER([]byte{0x01}, []byte{0xff})},
		{"zero_r", makeDER([]byte{0x00}, []byte{0x02})},
		{"zero_s", makeDER([]byte{0x01}, []byte{0x00})},
		{"r_equals_n", makeDER(orderBytes, []byte{0x02})},
		{"s_equals_n", makeDER([]byte{0x01}, orderBytes)},
		{"r_gt_n", makeDER(orderPlusOneBytes, []byte{0x02})},
		{"s_gt_n", makeDER([]byte{0x01}, orderPlusOneBytes)},
		{"oversized", bytes.Repeat([]byte{0x30}, hwMaxSignatureDERBytes+1)},
	}
	for _, tc := range badDERs {
		t.Run("bad_der/"+tc.name, func(t *testing.T) {
			setHardwareSignerCallback(func(string, []byte) ([]byte, error) { return tc.raw, nil })
			if _, err := signer.Sign(rand.Reader, []byte("msg")); err == nil {
				t.Fatalf("Sign with bad DER (%s) succeeded, want error", tc.name)
			}
		})
	}
}

func startTestSSHAuthExecServer(
	t *testing.T,
	hostSigner ssh.Signer,
	wantClientPub ssh.PublicKey,
	onExec func(cmd string, ch ssh.Channel, req *ssh.Request) bool,
) string {
	t.Helper()
	wantWire := wantClientPub.Marshal()
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() != "tunn" {
				return nil, fmt.Errorf("unexpected user %q", conn.User())
			}
			if key.Type() != wantClientPub.Type() || !bytes.Equal(key.Marshal(), wantWire) {
				return nil, fmt.Errorf("unexpected client key %s", ssh.FingerprintSHA256(key))
			}
			return &ssh.Permissions{}, nil
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			rawConn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				sconn, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer func() { _ = sconn.Close() }()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func(ch ssh.Channel, chReqs <-chan *ssh.Request) {
						defer func() { _ = ch.Close() }()
						for r := range chReqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							var payload struct{ Cmd string }
							if err := ssh.Unmarshal(r.Payload, &payload); err != nil {
								_ = r.Reply(false, nil)
								return
							}
							if !onExec(payload.Cmd, ch, r) {
								return
							}
						}
					}(ch, chReqs)
				}
			}(rawConn)
		}
	}()
	return ln.Addr().String()
}

func TestHardwareSignerAllLibtunnSurfaces(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	hw1 := newTestHWKey(t, "se-primary")
	hw2 := newTestHWKey(t, "se-secondary")
	var signCalls atomic.Int64
	registerMockHWSigner(t, map[string]*ecdsa.PrivateKey{
		hw1.keyID: hw1.priv,
		hw2.keyID: hw2.priv,
	}, &signCalls)

	hostKeyPEM, hostKeyLine := testKeyPEM(t)
	hostSigner, err := ssh.ParsePrivateKey([]byte(hostKeyPEM))
	if err != nil {
		t.Fatal(err)
	}

	// 1. tnet (libtunnClient) memoization & key isolation.
	t.Run("tnet_memoization", func(t *testing.T) {
		resetLibtunnClient()
		c1, err := libtunnClient("tunn.sh:22", hw1.spec, hostKeyLine)
		if err != nil {
			t.Fatalf("libtunnClient(hw1): %v", err)
		}
		// Equivalent JSON formatting + comment on pubkey reuses the exact client.
		altJSON := fmt.Sprintf("  {\n  \"hw_key_id\": %q,\n  \"hw_public_key_openssh\": \"%s my-phone\"\n}\n", hw1.keyID, hw1.pubLine)
		c1Again, err := libtunnClient("TUNN.SH", altJSON, hostKeyLine)
		if err != nil {
			t.Fatalf("libtunnClient(hw1 alt): %v", err)
		}
		if c1Again != c1 {
			t.Fatalf("equivalent hw spec created new client %p, want %p", c1Again, c1)
		}
		// Different hardware key creates a distinct client.
		c2, err := libtunnClient("tunn.sh:22", hw2.spec, hostKeyLine)
		if err != nil {
			t.Fatalf("libtunnClient(hw2): %v", err)
		}
		if c2 == c1 {
			t.Fatal("distinct hardware key reused previous client")
		}
		// Same pubkey with different hw_key_id creates a distinct client.
		aliased := fmt.Sprintf(`{"hw_key_id":"se-alias","hw_public_key_openssh":%q}`, hw2.pubLine)
		cAlias, err := libtunnClient("tunn.sh:22", aliased, hostKeyLine)
		if err != nil {
			t.Fatalf("libtunnClient(alias): %v", err)
		}
		if cAlias == c2 {
			t.Fatal("different hw_key_id reused previous client")
		}
	})

	// 2. room (roomInfo, relayExec, roomWatchStart) over a real SSH handshake
	// verifying P-256 hardware key authentication!
	t.Run("room_ssh_auth", func(t *testing.T) {
		resetLibtunnClient()
		signCalls.Store(0)

		const wantRoomJSON = `{"room":"calm-otter-42","self":"iphone","nodes":[]}`
		addr := startTestSSHAuthExecServer(t, hostSigner, hw1.pub, func(cmd string, ch ssh.Channel, r *ssh.Request) bool {
			_ = r.Reply(true, nil)
			switch cmd {
			case "info --json":
				_, _ = ch.Write([]byte(wantRoomJSON + "\n"))
			case "push register test-token":
				_, _ = ch.Write([]byte("registered\n"))
			default:
				_, _ = ch.Write([]byte("unexpected cmd: " + cmd))
			}
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			return false
		})

		infoReply := decodeReply(t, roomInfo(addr, hw1.spec, hostKeyLine))
		if infoReply["error"] != nil {
			t.Fatalf("roomInfo(hw1) error: %v", infoReply)
		}
		if got, _ := infoReply["output"].(string); strings.TrimSpace(got) != wantRoomJSON {
			t.Fatalf("roomInfo output = %q, want %q", got, wantRoomJSON)
		}
		if signCalls.Load() == 0 {
			t.Fatal("expected hardware signer callback to be invoked during SSH auth")
		}

		execReply := decodeReply(t, relayExec(addr, hw1.spec, hostKeyLine, "push register test-token"))
		if execReply["ok"] != true || strings.TrimSpace(fmt.Sprint(execReply["stdout"])) != "registered" {
			t.Fatalf("relayExec(hw1) = %v, want ok with stdout=registered", execReply)
		}

		origWatch := roomWatchRunner
		t.Cleanup(func() { roomWatchRunner = origWatch })
		gotLineCh := make(chan string, 1)
		roomWatchRunner = func(ctx context.Context, _ *tnet.Client, onLine func([]byte)) error {
			onLine([]byte(wantRoomJSON))
			<-ctx.Done()
			return ctx.Err()
		}
		wReply := decodeReply(t, roomWatchStart(addr, hw1.spec, hostKeyLine, func(line string) bool {
			gotLineCh <- line
			return true
		}))
		wid, _ := wReply["id"].(string)
		if wid == "" {
			t.Fatalf("roomWatchStart(hw1) = %v, want id", wReply)
		}
		select {
		case got := <-gotLineCh:
			if got != wantRoomJSON {
				t.Fatalf("watch line = %q, want %q", got, wantRoomJSON)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for watch line")
		}
		roomWatchStop(wid)
	})

	// 3. ssh (sshConnect probe mode) initializes hardware signer and dials via dial.Config.
	t.Run("ssh_connect", func(t *testing.T) {
		resetLibtunnClient()
		origDial := sshDialTransport
		t.Cleanup(func() { sshDialTransport = origDial })

		dialCalled := make(chan dial.Config, 1)
		sshDialTransport = func(ctx context.Context, cfg dial.Config) (net.Conn, error) {
			select {
			case dialCalled <- cfg:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		reqJSON := jsonString(sshConnectRequest{
			Mode:         sshModeProbe,
			Relay:        "tunn.sh:22",
			Target:       "gpu.tunn",
			Port:         "22",
			KeySpec:      hw1.spec,
			RelayHostKey: hostKeyLine,
			Room:         "calm-otter-42",
		})
		reply := decodeReply(t, sshConnect(reqJSON, nil, nil))
		idFloat, _ := reply["id"].(float64)
		if idFloat == 0 {
			t.Fatalf("sshConnect(hw1) = %v, want non-zero id", reply)
		}
		t.Cleanup(func() { sshClose(uint64(idFloat)) })
		select {
		case cfg := <-dialCalled:
			if cfg.Room != "calm-otter-42" || cfg.Target != "gpu.tunn" {
				t.Fatalf("sshConnect dial.Config = %+v", cfg)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("sshConnect did not invoke sshDialTransport")
		}
	})

	// 4. socks (socksStart) starts proxy under hardware-key tnet.Client.
	t.Run("socks", func(t *testing.T) {
		resetLibtunnClient()
		nodes := `[{"name":"laptop","host_key":"` + hostKeyLine + `"}]`
		reply := decodeReply(t, socksStart("tunn.sh:22", hw1.spec, hostKeyLine, nodes))
		addr, _ := reply["addr"].(string)
		if addr == "" {
			t.Fatalf("socksStart(hw1) = %v, want addr", reply)
		}
		t.Cleanup(func() { socksStop(addr) })
		if up := decodeReply(t, socksUpdateNodes(addr, nodes)); up["ok"] != true {
			t.Fatalf("socksUpdateNodes = %v, want ok", up)
		}
	})

	// 5. ping (pingNode) succeeds with hardware-key tnet.Client.
	t.Run("ping", func(t *testing.T) {
		resetLibtunnClient()
		origPing := pingRunner
		t.Cleanup(func() { pingRunner = origPing })

		var captured ping.PingConfig
		pingRunner = func(_ context.Context, cfg ping.PingConfig) (ping.PingResult, error) {
			captured = cfg
			return ping.PingResult{Target: cfg.Target, Verdict: "direct"}, nil
		}
		reply := decodeReply(t, pingNode("tunn.sh:22", "gpu", hw1.spec, hostKeyLine))
		if reply["error"] != nil || reply["target"] != "gpu" {
			t.Fatalf("pingNode(hw1) = %v, want target=gpu", reply)
		}
		if captured.Transport == nil {
			t.Fatal("pingNode did not pass RelayTransport")
		}
	})

	// 6. pair (pairStart) end-to-end `/v1/pair` WebSocket pairing with P-256 hardware signer!
	t.Run("pair_e2e", func(t *testing.T) {
		signCalls.Store(0)
		st, err := store.Open("")
		if err != nil {
			t.Fatal(err)
		}
		m := mesh.New(st)
		_, adminPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		adminSigner, err := ssh.NewSignerFromKey(adminPriv)
		if err != nil {
			t.Fatal(err)
		}
		room, err := st.CreateRoom(store.KeyString(adminSigner.PublicKey()))
		if err != nil {
			t.Fatal(err)
		}
		reg := pair.New()
		srv := httptest.NewServer(edgehttp.New(edgehttp.Config{
			Mesh:    m,
			Pair:    reg,
			Origins: []string{"https://app.tunn.sh"},
			Jump:    "jump.example:2222",
		}).Handler())
		t.Cleanup(srv.Close)

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		link := reg.Create(room.ID, pair.KindDevice)
		rawLink := "https://app.tunn.sh/#t=" + url.QueryEscape(link.Secret) + "&relay=" + url.QueryEscape(wsURL)

		pendingCh := make(chan string, 1)
		welcomeCh := make(chan map[string]any, 1)
		reply := decodeReply(t, pairStart(rawLink, hw1.spec, "Hardware iPhone", func(msg string) bool {
			ev := decodeReply(t, msg)
			switch ev["type"] {
			case "pending":
				fp, _ := ev["fingerprint"].(string)
				pendingCh <- fp
			case "welcome":
				welcomeCh <- ev
			case "error":
				t.Errorf("unexpected pair error event: %v", ev)
			}
			return true
		}))
		id, _ := reply["id"].(string)
		if id == "" {
			t.Fatalf("pairStart(hw1) = %v, want id", reply)
		}
		t.Cleanup(func() { pairStop(id) })

		wantFP := ssh.FingerprintSHA256(hw1.pub)
		select {
		case fp := <-pendingCh:
			if fp != wantFP {
				t.Fatalf("pending fingerprint = %q, want %q", fp, wantFP)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for pending event")
		}
		if signCalls.Load() == 0 {
			t.Fatal("expected hardware signer callback to be invoked for pairing challenge")
		}

		if err := link.Approve(func(cl pair.Claim) (string, error) {
			dev, err := m.EnrollDevice(room.ID, cl.Key, cl.Label)
			return dev.Name, err
		}); err != nil {
			t.Fatalf("Approve: %v", err)
		}

		select {
		case welcome := <-welcomeCh:
			want := map[string]any{
				"type": "welcome",
				"room": room.ID,
				"name": "hardware-iphone",
				"jump": "jump.example:2222",
			}
			if !sameReply(welcome, want) {
				t.Fatalf("welcome = %v, want %v", welcome, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for welcome event")
		}
	})

	// 7. tun (tunStartJSON) passes P-256 hardware signer into tunsession / tnet.Config.
	t.Run("tun", func(t *testing.T) {
		origOpenTUN := openTUNFromFD
		origCloseFD := closeOwnedTUNFD
		origOpenClient := tunOpenClient
		t.Cleanup(func() {
			openTUNFromFD = origOpenTUN
			closeOwnedTUNFD = origCloseFD
			tunOpenClient = origOpenClient
		})

		openTUNFromFD = func(fd, mtu int) (wgtun.Device, error) {
			return newMockTUNDevice(mtu), nil
		}
		var closedFDs []int
		closeOwnedTUNFD = func(fd int) { closedFDs = append(closedFDs, fd) }
		var capturedCfg tnet.Config
		tunOpenClient = func(cfg tnet.Config) (tunsession.Client, error) {
			capturedCfg = cfg
			return &fakeTunClient{}, nil
		}

		cfgJSON := `{"mtu":1360,"relay":"tunn.sh:22","host_key":"` + hostKeyLine + `","nodes":[{"name":"tokyo","host_key":"` + hostKeyLine + `"}]}`
		reply := decodeReply(t, tunStartJSON(42, hw1.spec, cfgJSON))
		id, _ := reply["id"].(string)
		if id == "" {
			t.Fatalf("tunStartJSON(hw1) = %v, want id", reply)
		}
		t.Cleanup(func() { _ = tunStop(id) })
		if capturedCfg.Signer == nil || ssh.FingerprintSHA256(capturedCfg.Signer.PublicKey()) != ssh.FingerprintSHA256(hw1.pub) {
			t.Fatalf("tunStartJSON tnet.Config.Signer mismatch: %v", capturedCfg.Signer)
		}
		sig, err := capturedCfg.Signer.Sign(rand.Reader, []byte("tun-auth"))
		if err != nil || hw1.pub.Verify([]byte("tun-auth"), sig) != nil {
			t.Fatalf("tunStartJSON signer Sign/Verify failed: %v", err)
		}

		// Fail-closed when hardware callback is unset, and owned fd MUST be closed!
		setHardwareSignerCallback(nil)
		closedFDs = nil
		errReply := decodeReply(t, tunStartJSON(99, hw1.spec, cfgJSON))
		if errReply["error"] == nil {
			t.Fatalf("tunStartJSON without callback = %v, want error", errReply)
		}
		if len(closedFDs) != 1 || closedFDs[0] != 99 {
			t.Fatalf("closedFDs = %v, want [99] (owned fd must be closed on error)", closedFDs)
		}
	})

	// 8. All surfaces fail closed when callback is unset.
	t.Run("fail_closed_without_callback", func(t *testing.T) {
		resetLibtunnClient()
		setHardwareSignerCallback(nil)

		for name, raw := range map[string]string{
			"roomInfo":       roomInfo("tunn.sh:22", hw1.spec, hostKeyLine),
			"roomWatchStart": roomWatchStart("tunn.sh:22", hw1.spec, hostKeyLine, nil),
			"sshConnect":     sshConnect(jsonString(sshConnectRequest{Mode: sshModeProbe, Relay: "tunn.sh:22", Target: "gpu.tunn", Port: "22", KeySpec: hw1.spec, RelayHostKey: hostKeyLine}), nil, nil),
			"socksStart":     socksStart("tunn.sh:22", hw1.spec, hostKeyLine, "[]"),
			"pingNode":       pingNode("tunn.sh:22", "gpu", hw1.spec, hostKeyLine),
			"pairStart":      pairStart("https://app.tunn.sh/#t=secret", hw1.spec, "Phone", nil),
		} {
			reply := decodeReply(t, raw)
			if errStr, _ := reply["error"].(string); !strings.Contains(errStr, "no hardware signer callback registered") {
				t.Errorf("%s without callback = %v, want no hardware signer callback error", name, reply)
			}
		}
		execReply := decodeReply(t, relayExec("tunn.sh:22", hw1.spec, hostKeyLine, "info --json"))
		if execReply["ok"] != false || !strings.Contains(fmt.Sprint(execReply["error"]), "no hardware signer callback registered") {
			t.Errorf("relayExec without callback = %v, want ok:false with callback error", execReply)
		}
	})
}

func TestOpenRoomAgentsBlobHardwareP256GoldenVectors(t *testing.T) {
	t.Cleanup(func() { setHardwareECDHCallback(nil) })

	raw, err := os.ReadFile("../../testdata/envelopes/p256_vectors.json")
	if err != nil {
		t.Fatalf("read p256_vectors.json: %v", err)
	}
	var fixture struct {
		Identities struct {
			Host struct {
				SSHPub string `json:"ssh_pub"`
			} `json:"host"`
			RecipientP256 struct {
				PrivScalar  string `json:"priv_scalar"`
				SSHPub      string `json:"ssh_pub"`
				Fingerprint string `json:"fingerprint"`
			} `json:"recipient_p256"`
		} `json:"identities"`
		AgentsEnvelope struct {
			Valid []struct {
				Name           string            `json:"name"`
				RoomID         string            `json:"room_id"`
				CT             string            `json:"ct"`
				Sig            string            `json:"sig"`
				Keys           map[string]string `json:"keys"`
				ExpectedAgents []proto.Agent     `json:"expected_agents"`
			} `json:"valid"`
			Invalid []struct {
				Name   string            `json:"name"`
				Reason string            `json:"reason"`
				RoomID string            `json:"room_id"`
				CT     string            `json:"ct"`
				Sig    string            `json:"sig"`
				Keys   map[string]string `json:"keys"`
			} `json:"invalid"`
		} `json:"agents_envelope"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("unmarshal p256_vectors.json: %v", err)
	}

	privBytes, err := hex.DecodeString(fixture.Identities.RecipientP256.PrivScalar)
	if err != nil {
		t.Fatalf("decode priv_scalar: %v", err)
	}
	recipPriv, err := ecdh.P256().NewPrivateKey(privBytes)
	if err != nil {
		t.Fatalf("NewPrivateKey: %v", err)
	}

	const wantKeyID = "se-agents-p256"
	hwSpecBytes, err := json.Marshal(hardwareKeySpec{
		KeyID:            wantKeyID,
		PublicKeyOpenSSH: fixture.Identities.RecipientP256.SSHPub,
	})
	if err != nil {
		t.Fatal(err)
	}
	hwSpec := string(hwSpecBytes)
	hostKey := fixture.Identities.Host.SSHPub
	p256FP := fixture.Identities.RecipientP256.Fingerprint

	var ecdhCalls atomic.Int64
	var lastKeyID string
	registerECDH := func() {
		setHardwareECDHCallback(func(keyID string, peerPubUncompressed []byte) ([]byte, error) {
			ecdhCalls.Add(1)
			lastKeyID = keyID
			if keyID != wantKeyID {
				return nil, fmt.Errorf("unexpected keyID %q", keyID)
			}
			ephPub, err := ecdh.P256().NewPublicKey(peerPubUncompressed)
			if err != nil {
				return nil, err
			}
			return recipPriv.ECDH(ephPub)
		})
	}
	registerECDH()

	// Valid vectors: both full multi-recipient Keys and relay-trimmed single-recipient Keys.
	for _, v := range fixture.AgentsEnvelope.Valid {
		t.Run("valid/"+v.Name, func(t *testing.T) {
			ecdhCalls.Store(0)
			blobBytes, err := json.Marshal(proto.AgentsBlob{CT: v.CT, Sig: v.Sig, Keys: v.Keys})
			if err != nil {
				t.Fatal(err)
			}
			replyStr := openRoomAgentsBlob(string(blobBytes), v.RoomID, hostKey, hwSpec)
			var reply struct {
				OK     bool          `json:"ok"`
				Agents []proto.Agent `json:"agents"`
			}
			if err := json.Unmarshal([]byte(replyStr), &reply); err != nil {
				t.Fatalf("unmarshal reply %q: %v", replyStr, err)
			}
			if !reply.OK {
				t.Fatalf("openRoomAgentsBlob(%s) ok=false, reply=%s", v.Name, replyStr)
			}
			if !proto.AgentsEqual(reply.Agents, v.ExpectedAgents) {
				t.Fatalf("openRoomAgentsBlob(%s) mismatch:\ngot:  %+v\nwant: %+v", v.Name, reply.Agents, v.ExpectedAgents)
			}
			if ecdhCalls.Load() != 1 || lastKeyID != wantKeyID {
				t.Fatalf("ecdhCalls=%d lastKeyID=%q, want 1 and %q", ecdhCalls.Load(), lastKeyID, wantKeyID)
			}

			// Relay-trimmed single-recipient form must also open identically.
			trimmedBytes, err := json.Marshal(proto.AgentsBlob{
				CT:   v.CT,
				Sig:  v.Sig,
				Keys: map[string]string{p256FP: v.Keys[p256FP]},
			})
			if err != nil {
				t.Fatal(err)
			}
			trimmedReplyStr := openRoomAgentsBlob(string(trimmedBytes), v.RoomID, hostKey, hwSpec)
			var trimmedReply struct {
				OK     bool          `json:"ok"`
				Agents []proto.Agent `json:"agents"`
			}
			if err := json.Unmarshal([]byte(trimmedReplyStr), &trimmedReply); err != nil {
				t.Fatalf("unmarshal trimmed reply %q: %v", trimmedReplyStr, err)
			}
			if !trimmedReply.OK || !proto.AgentsEqual(trimmedReply.Agents, v.ExpectedAgents) {
				t.Fatalf("trimmed openRoomAgentsBlob(%s) = (%v, %+v), want ok and %+v", v.Name, trimmedReply.OK, trimmedReply.Agents, v.ExpectedAgents)
			}
		})
	}

	// Invalid vectors must fail closed; forged/invalid-point blobs must NEVER invoke hardware ECDH.
	noECDHBeforeVerify := map[string]bool{
		"tampered_sig":              true,
		"wrong_room":                true,
		"off_curve_ephemeral_point": true,
		"wrong_recipient":           true,
		"empty_keys":                true,
	}
	for _, v := range fixture.AgentsEnvelope.Invalid {
		t.Run("invalid/"+v.Name, func(t *testing.T) {
			ecdhCalls.Store(0)
			blobBytes, err := json.Marshal(proto.AgentsBlob{CT: v.CT, Sig: v.Sig, Keys: v.Keys})
			if err != nil {
				t.Fatal(err)
			}
			replyStr := openRoomAgentsBlob(string(blobBytes), v.RoomID, hostKey, hwSpec)
			var reply struct {
				OK bool `json:"ok"`
			}
			if err := json.Unmarshal([]byte(replyStr), &reply); err != nil {
				t.Fatalf("unmarshal reply %q: %v", replyStr, err)
			}
			if reply.OK {
				t.Fatalf("openRoomAgentsBlob(%s) (%s) returned ok=true: %s", v.Name, v.Reason, replyStr)
			}
			if noECDHBeforeVerify[v.Name] && ecdhCalls.Load() != 0 {
				t.Fatalf("openRoomAgentsBlob(%s) invoked hardware ECDH %d times on unverified/invalid blob, want 0", v.Name, ecdhCalls.Load())
			}
		})
	}

	// Callback failure modes (unset, error, wrong secret length, malformed hw spec).
	validVec := fixture.AgentsEnvelope.Valid[0]
	validBlobBytes, err := json.Marshal(proto.AgentsBlob{CT: validVec.CT, Sig: validVec.Sig, Keys: validVec.Keys})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("unset_ecdh_callback", func(t *testing.T) {
		setHardwareECDHCallback(nil)
		reply := decodeReply(t, openRoomAgentsBlob(string(validBlobBytes), validVec.RoomID, hostKey, hwSpec))
		if reply["ok"] != false {
			t.Fatalf("expected ok=false with unset ECDH callback, got %v", reply)
		}
	})

	t.Run("ecdh_callback_error", func(t *testing.T) {
		setHardwareECDHCallback(func(string, []byte) ([]byte, error) {
			return nil, errors.New("hardware unavailable")
		})
		reply := decodeReply(t, openRoomAgentsBlob(string(validBlobBytes), validVec.RoomID, hostKey, hwSpec))
		if reply["ok"] != false {
			t.Fatalf("expected ok=false on ECDH error, got %v", reply)
		}
	})

	t.Run("ecdh_wrong_secret_length", func(t *testing.T) {
		setHardwareECDHCallback(func(string, []byte) ([]byte, error) {
			return make([]byte, 16), nil
		})
		reply := decodeReply(t, openRoomAgentsBlob(string(validBlobBytes), validVec.RoomID, hostKey, hwSpec))
		if reply["ok"] != false {
			t.Fatalf("expected ok=false on short ECDH secret, got %v", reply)
		}
	})

	t.Run("malformed_hw_spec", func(t *testing.T) {
		registerECDH()
		reply := decodeReply(t, openRoomAgentsBlob(string(validBlobBytes), validVec.RoomID, hostKey, `{"hw_key_id":"k1"}`))
		if reply["ok"] != false {
			t.Fatalf("expected ok=false on malformed hw spec, got %v", reply)
		}
	})
}
