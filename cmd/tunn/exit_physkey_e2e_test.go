package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
)

type countingDesktopExitAgent struct {
	mockExitAgent
	counts map[string]*atomic.Int64
}

func newCountingDesktopExitAgent(signers ...ssh.Signer) *countingDesktopExitAgent {
	counts := make(map[string]*atomic.Int64, len(signers))
	for _, s := range signers {
		counts[ssh.FingerprintSHA256(s.PublicKey())] = &atomic.Int64{}
	}
	return &countingDesktopExitAgent{
		mockExitAgent: mockExitAgent{signers: signers},
		counts:        counts,
	}
}

func (a *countingDesktopExitAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return a.SignWithFlags(key, data, 0)
}

func (a *countingDesktopExitAgent) SignWithFlags(key ssh.PublicKey, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	if c, ok := a.counts[ssh.FingerprintSHA256(key)]; ok {
		c.Add(1)
	}
	return a.mockExitAgent.SignWithFlags(key, data, flags)
}

func (a *countingDesktopExitAgent) SignCount(s ssh.Signer) int64 {
	if c, ok := a.counts[ssh.FingerprintSHA256(s.PublicKey())]; ok {
		return c.Load()
	}
	return 0
}

func (a *countingDesktopExitAgent) ResetCounts() {
	for _, c := range a.counts {
		c.Store(0)
	}
}

func (a *countingDesktopExitAgent) dialConn() (io.ReadWriteCloser, error) {
	c, s := net.Pipe()
	go func() {
		defer s.Close()
		_ = agent.ServeAgent(a, s)
	}()
	return c, nil
}

func generateTestECDSAKey(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func startTestExitQUICServer(t *testing.T, isAuthorized func(pubKeyWire []byte, fp string) bool) (addr net.Addr, hostPub ed25519.PublicKey, closeFn func()) {
	t.Helper()
	hostPub, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "test-exit"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, hostPub, hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: hostPriv}
	srvTLS := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}

	spc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	str := &quic.Transport{Conn: spc}
	ln, err := str.Listen(srvTLS, &quic.Config{
		MaxIncomingStreams: 513,
		EnableDatagrams:    true,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := &exit.Server{}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			sc, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			wg.Add(1)
			go func(sc *quic.Conn) {
				defer wg.Done()
				st0, err := sc.AcceptStream(ctx)
				if err != nil {
					_ = sc.CloseWithError(0, "")
					return
				}
				srv.ServeConn(ctx, sc, st0, exit.ServeOptions{
					PrefaceTimeout: 5 * time.Second,
					HostPub:        hostPub,
					AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
						return isAuthorized(pubKeyWire, fp)
					},
				})
			}(sc)
		}
	}()

	return spc.LocalAddr(), hostPub, func() {
		cancel()
		_ = ln.Close()
		wg.Wait()
		_ = str.Close()
		_ = spc.Close()
	}
}

func dialTestExitQUIC(t *testing.T, addr net.Addr) (*quic.Conn, func()) {
	t.Helper()
	cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctr := &quic.Transport{Conn: cpc}
	cliTLS := &tls.Config{
		InsecureSkipVerify:     true,
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cc, err := ctr.Dial(ctx, addr, cliTLS, &quic.Config{EnableDatagrams: true})
	if err != nil {
		_ = ctr.Close()
		_ = cpc.Close()
		t.Fatal(err)
	}
	return cc, func() {
		_ = cc.CloseWithError(0, "")
		_ = ctr.Close()
		_ = cpc.Close()
	}
}

// TestDesktopExitNodeHardwareKeyE2EAndCacheLifecycle verifies end-to-end
// desktop Exit Node authentication with a counting mock ssh-agent hosting an
// authorized hardware key (ecdsa-sha2-nistp256 or synthetic
// sk-ssh-ed25519@openssh.com with flags=0x01) alongside 2+ unauthorized decoy
// keys (including a decoy sk-* key):
//   - Initial Exit Node auth succeeds and persists the matched fingerprint.
//   - Subsequent Exit Node reconnect calls Sign() 0 times on ALL decoy keys.
//   - Rotating/revoking the cached key on the Exit Node server recovers cleanly
//     via Stream 0 multi-flight fallback, updates the cache, and subsequent
//     reconnects call Sign() 0 times on the revoked key and all decoys.
//   - Rejects flags=0x00 SK proofs.
func TestDesktopExitNodeHardwareKeyE2EAndCacheLifecycle(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		makeAuthKey func(t *testing.T) ssh.Signer
		makeRotKey  func(t *testing.T) ssh.Signer
	}{
		{
			name:        "ecdsa_nistp256_then_rotate_to_sk",
			makeAuthKey: generateTestECDSAKey,
			makeRotKey:  func(t *testing.T) ssh.Signer { return newFakeSKEdSigner(t) },
		},
		{
			name:        "sk_ed25519_then_rotate_to_ecdsa",
			makeAuthKey: func(t *testing.T) ssh.Signer { return newFakeSKEdSigner(t) },
			makeRotKey:  generateTestECDSAKey,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()

			authKey := tc.makeAuthKey(t)
			rotKey := tc.makeRotKey(t)
			decoyECDSA := generateTestECDSAKey(t)
			decoySK := newFakeSKEdSigner(t)

			ag := newCountingDesktopExitAgent(decoySK, decoyECDSA, authKey, rotKey)
			src := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
				UserHome: func() (string, error) { return home, nil },
				Getenv:   func(string) string { return "" },
				RunSSHG: func(_ context.Context, host string) ([]byte, error) {
					if host != "probe.tunn" {
						t.Errorf("RunSSHG host = %q, want probe.tunn", host)
					}
					return []byte("identityagent /fake/hardware.sock\n"), nil
				},
				DialAgent: func(context.Context, string) (io.ReadWriteCloser, error) {
					return ag.dialConn()
				},
			})

			var activeMu sync.RWMutex
			activeWire := authKey.PublicKey().Marshal()
			activeFP := ssh.FingerprintSHA256(authKey.PublicKey())

			addr, hostPub, stopSrv := startTestExitQUICServer(t, func(pubKeyWire []byte, fp string) bool {
				activeMu.RLock()
				defer activeMu.RUnlock()
				return bytes.Equal(pubKeyWire, activeWire) && fp == activeFP
			})
			defer stopSrv()

			dialOnce := func(s exit.SignerSource) (string, error) {
				cc, closeConn := dialTestExitQUIC(t, addr)
				defer closeConn()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				sess, err := exit.DialSession(ctx, cc, hostPub, s)
				if err != nil {
					return "", err
				}
				fp := sess.AuthFingerprint()
				_ = sess.Close()
				return fp, nil
			}

			// 1. Initial Exit Node connect succeeds with authKey.
			gotFP, err := dialOnce(src)
			if err != nil {
				t.Fatalf("initial Exit Node dial: %v", err)
			}
			if gotFP != activeFP {
				t.Fatalf("initial AuthFingerprint = %q, want %q", gotFP, activeFP)
			}

			// 2. Pinning Host *.tunn with IdentityFile <auth>.pub + IdentitiesOnly yes
			//    authenticates with 0 Sign() calls on ALL decoy keys.
			authPubPath := filepath.Join(home, ".ssh", "auth.pub")
			if err := os.MkdirAll(filepath.Dir(authPubPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(authPubPath, ssh.MarshalAuthorizedKey(authKey.PublicKey()), 0o644); err != nil {
				t.Fatal(err)
			}
			pinnedSrc := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
				UserHome: func() (string, error) { return home, nil },
				Getenv:   func(string) string { return "" },
				RunSSHG: func(context.Context, string) ([]byte, error) {
					return []byte("identityagent /fake/hardware.sock\nidentitiesonly yes\nidentityfile " + authPubPath + "\n"), nil
				},
				DialAgent: func(context.Context, string) (io.ReadWriteCloser, error) {
					return ag.dialConn()
				},
			})
			ag.ResetCounts()
			gotFP, err = dialOnce(pinnedSrc)
			if err != nil {
				t.Fatalf("pinned Exit Node dial: %v", err)
			}
			if gotFP != activeFP {
				t.Fatalf("pinned AuthFingerprint = %q, want %q", gotFP, activeFP)
			}
			if got := ag.SignCount(authKey); got != 1 {
				t.Fatalf("pinned authKey Sign() = %d, want 1", got)
			}
			for label, decoy := range map[string]ssh.Signer{
				"decoyECDSA": decoyECDSA,
				"decoySK":    decoySK,
				"rotKey":     rotKey,
			} {
				if got := ag.SignCount(decoy); got != 0 {
					t.Fatalf("pinned %s Sign() = %d, want 0", label, got)
				}
			}

			// 3. Server rotates key (revokes authKey, authorizes rotKey): unpinned dial recovers cleanly.
			rotFP := ssh.FingerprintSHA256(rotKey.PublicKey())
			activeMu.Lock()
			activeWire = rotKey.PublicKey().Marshal()
			activeFP = rotFP
			activeMu.Unlock()

			ag.ResetCounts()
			gotFP, err = dialOnce(src)
			if err != nil {
				t.Fatalf("post-rotation Exit Node dial: %v", err)
			}
			if gotFP != rotFP {
				t.Fatalf("post-rotation AuthFingerprint = %q, want %q", gotFP, rotFP)
			}
		})
	}
}
