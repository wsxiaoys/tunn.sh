package exit

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
)

type countingExitSigner struct {
	inner ssh.Signer
	count atomic.Int64
}

func wrapCountingSigner(s ssh.Signer) *countingExitSigner {
	return &countingExitSigner{inner: s}
}

func (c *countingExitSigner) PublicKey() ssh.PublicKey { return c.inner.PublicKey() }

func (c *countingExitSigner) Sign(r io.Reader, data []byte) (*ssh.Signature, error) {
	c.count.Add(1)
	return c.inner.Sign(r, data)
}

func (c *countingExitSigner) SignCount() int64 { return c.count.Load() }

func newTestECDSAExitSigner(t *testing.T) ssh.Signer {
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

func newTestECDSAP384ExitSigner(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.PublicKey().Type(); got != ssh.KeyAlgoECDSA384 {
		t.Fatalf("signer key type = %q, want %q", got, ssh.KeyAlgoECDSA384)
	}
	return s
}

type syntheticExitSKSigner struct {
	pub     ssh.PublicKey
	edPriv  ed25519.PrivateKey
	ecPriv  *ecdsa.PrivateKey
	app     string
	flags   byte
	counter uint32
}

func newSyntheticExitSKEd25519(t *testing.T, flags byte, counter uint32) *syntheticExitSKSigner {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const app = "ssh:"
	wire := ssh.Marshal(struct {
		Name        string
		KeyBytes    []byte
		Application string
	}{
		Name:        ssh.KeyAlgoSKED25519,
		KeyBytes:    []byte(pub),
		Application: app,
	})
	sshPub, err := ssh.ParsePublicKey(wire)
	if err != nil {
		t.Fatalf("ParsePublicKey(sk-ed25519): %v", err)
	}
	return &syntheticExitSKSigner{
		pub:     sshPub,
		edPriv:  priv,
		app:     app,
		flags:   flags,
		counter: counter,
	}
}

func newSyntheticExitSKECDSA(t *testing.T, flags byte, counter uint32) *syntheticExitSKSigner {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const app = "ssh:"
	wire := ssh.Marshal(struct {
		Name        string
		ID          string
		Key         []byte
		Application string
	}{
		Name:        ssh.KeyAlgoSKECDSA256,
		ID:          "nistp256",
		Key:         elliptic.Marshal(elliptic.P256(), priv.PublicKey.X, priv.PublicKey.Y),
		Application: app,
	})
	sshPub, err := ssh.ParsePublicKey(wire)
	if err != nil {
		t.Fatalf("ParsePublicKey(sk-ecdsa): %v", err)
	}
	return &syntheticExitSKSigner{
		pub:     sshPub,
		ecPriv:  priv,
		app:     app,
		flags:   flags,
		counter: counter,
	}
}

func (s *syntheticExitSKSigner) PublicKey() ssh.PublicKey { return s.pub }

func (s *syntheticExitSKSigner) Sign(r io.Reader, data []byte) (*ssh.Signature, error) {
	appDigest := sha256.Sum256([]byte(s.app))
	dataDigest := sha256.Sum256(data)
	original := ssh.Marshal(struct {
		AppDigest  []byte `ssh:"rest"`
		Flags      byte
		Counter    uint32
		DataDigest []byte `ssh:"rest"`
	}{
		AppDigest:  appDigest[:],
		Flags:      s.flags,
		Counter:    s.counter,
		DataDigest: dataDigest[:],
	})
	rest := ssh.Marshal(struct {
		Flags   byte
		Counter uint32
	}{
		Flags:   s.flags,
		Counter: s.counter,
	})
	if s.edPriv != nil {
		return &ssh.Signature{
			Format: ssh.KeyAlgoSKED25519,
			Blob:   ed25519.Sign(s.edPriv, original),
			Rest:   rest,
		}, nil
	}
	digest := sha256.Sum256(original)
	rv, sv, err := ecdsa.Sign(r, s.ecPriv, digest[:])
	if err != nil {
		return nil, err
	}
	return &ssh.Signature{
		Format: ssh.KeyAlgoSKECDSA256,
		Blob: ssh.Marshal(struct {
			R, S *big.Int
		}{R: rv, S: sv}),
		Rest: rest,
	}, nil
}

func TestStream0HardwareKeyTypesAndSKFlags(t *testing.T) {
	t.Parallel()

	ecSigner := newTestECDSAExitSigner(t)
	ecP384Signer := newTestECDSAP384ExitSigner(t)
	skEdUP := newSyntheticExitSKEd25519(t, 0x01, 10)
	skEdNoUP := *skEdUP
	skEdNoUP.flags = 0x00
	skECUP := newSyntheticExitSKECDSA(t, 0x01, 20)
	skECNoUP := *skECUP
	skECNoUP.flags = 0x00

	cases := []struct {
		name   string
		signer ssh.Signer
		wantOK bool
	}{
		{"ecdsa-sha2-nistp256", ecSigner, true},
		{"ecdsa-sha2-nistp384", ecP384Signer, true},
		{"sk-ssh-ed25519_flags_0x01", skEdUP, true},
		{"sk-ssh-ed25519_flags_0x00_rejected", &skEdNoUP, false},
		{"sk-ecdsa-sha2-nistp256_flags_0x01", skECUP, true},
		{"sk-ecdsa-sha2-nistp256_flags_0x00_rejected", &skECNoUP, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wantWire := tc.signer.PublicKey().Marshal()
			wantFP := ssh.FingerprintSHA256(tc.signer.PublicKey())
			cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
				return ServeOptions{
					PrefaceTimeout: 5 * time.Second,
					AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
						return bytes.Equal(pubKeyWire, wantWire) && fp == wantFP
					},
				}
			})
			defer cleanup()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			sess, err := DialSession(ctx, cc, hostPub, staticSigners(tc.signer))
			if tc.wantOK {
				if err != nil {
					t.Fatalf("DialSession(%s): %v", tc.name, err)
				}
				defer sess.Close()
				if got := sess.AuthFingerprint(); got != wantFP {
					t.Fatalf("AuthFingerprint = %q, want %q", got, wantFP)
				}
			} else {
				if !errors.Is(err, ErrAuth) {
					t.Fatalf("DialSession(%s) = %v, want ErrAuth", tc.name, err)
				}
			}
		})
	}
}

func TestDialSessionSingleKeyFastPathZeroDecoySigns(t *testing.T) {
	t.Parallel()

	goodKey := wrapCountingSigner(newTestECDSAExitSigner(t))
	decoyEC := wrapCountingSigner(newTestECDSAExitSigner(t))
	decoySK := wrapCountingSigner(newSyntheticExitSKEd25519(t, 0x01, 1))
	goodWire := goodKey.PublicKey().Marshal()
	goodFP := ssh.FingerprintSHA256(goodKey.PublicKey())

	cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
				return bytes.Equal(pubKeyWire, goodWire) && fp == goodFP
			},
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := DialSession(ctx, cc, hostPub, staticSigners(goodKey, decoyEC, decoySK))
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()

	if got := sess.AuthFingerprint(); got != goodFP {
		t.Fatalf("AuthFingerprint = %q, want %q", got, goodFP)
	}
	if got := goodKey.SignCount(); got != 1 {
		t.Fatalf("goodKey SignCount = %d, want 1", got)
	}
	if got := decoyEC.SignCount(); got != 0 {
		t.Fatalf("decoyEC SignCount = %d, want 0", got)
	}
	if got := decoySK.SignCount(); got != 0 {
		t.Fatalf("decoySK SignCount = %d, want 0", got)
	}
}

func TestDialSessionFallbackOrdersNonSKBeforeSKAndStopsEarly(t *testing.T) {
	t.Parallel()

	staleKey := wrapCountingSigner(newTestSigner(t))
	decoySK := wrapCountingSigner(newSyntheticExitSKEd25519(t, 0x01, 1))
	goodEC := wrapCountingSigner(newTestECDSAExitSigner(t))
	trailingDecoy := wrapCountingSigner(newTestECDSAExitSigner(t))

	goodWire := goodEC.PublicKey().Marshal()
	goodFP := ssh.FingerprintSHA256(goodEC.PublicKey())

	cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
				return bytes.Equal(pubKeyWire, goodWire) && fp == goodFP
			},
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// decoySK appears BEFORE goodEC in the raw list; fallback must try non-sk-*
	// goodEC before decoySK and stop immediately upon match.
	sess, err := DialSession(ctx, cc, hostPub, staticSigners(staleKey, decoySK, goodEC, trailingDecoy))
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()

	if got := sess.AuthFingerprint(); got != goodFP {
		t.Fatalf("AuthFingerprint = %q, want %q", got, goodFP)
	}
	if got := staleKey.SignCount(); got != 1 {
		t.Fatalf("staleKey SignCount = %d, want 1", got)
	}
	if got := goodEC.SignCount(); got != 1 {
		t.Fatalf("goodEC SignCount = %d, want 1", got)
	}
	if got := decoySK.SignCount(); got != 0 {
		t.Fatalf("decoySK SignCount = %d, want 0 (non-sk fallback must run before sk-*)", got)
	}
	if got := trailingDecoy.SignCount(); got != 0 {
		t.Fatalf("trailingDecoy SignCount = %d, want 0 (must stop immediately on match)", got)
	}
}

func TestDialSessionMultiFlightAllRejectedAndBudgetCap(t *testing.T) {
	t.Parallel()

	t.Run("all_rejected", func(t *testing.T) {
		t.Parallel()
		s1 := wrapCountingSigner(newTestSigner(t))
		s2 := wrapCountingSigner(newTestECDSAExitSigner(t))
		cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{
				PrefaceTimeout:  5 * time.Second,
				AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool { return false },
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := DialSession(ctx, cc, hostPub, staticSigners(s1, s2)); !errors.Is(err, ErrAuth) {
			t.Fatalf("DialSession(all_rejected) = %v, want ErrAuth", err)
		}
		if s1.SignCount() != 1 || s2.SignCount() != 1 {
			t.Fatalf("sign counts = (%d, %d), want (1, 1)", s1.SignCount(), s2.SignCount())
		}
	})

	t.Run("server_caps_total_proofs_across_flights", func(t *testing.T) {
		t.Parallel()
		cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{
				PrefaceTimeout:  5 * time.Second,
				AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool { return false },
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		st0, err := cc.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		chal, err := ExportAuthChallenge(cc.ConnectionState().TLS)
		if err != nil {
			t.Fatal(err)
		}
		key := newTestSigner(t)
		sig, err := key.Sign(rand.Reader, BuildAuthPayload(hostPub, chal))
		if err != nil {
			t.Fatal(err)
		}
		proof := authProof{PubKey: key.PublicKey().Marshal(), Sig: ssh.Marshal(sig)}

		if _, err := st0.Write([]byte{ProtoVersion, HelloFlagAuthRetry}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < MaxAuthProofs; i++ {
			if err := writeAuthProofs(st0, []authProof{proof}); err != nil {
				t.Fatalf("flight %d write: %v", i, err)
			}
			var st [1]byte
			if _, err := io.ReadFull(st0, st[:]); err != nil {
				t.Fatalf("flight %d read status: %v", i, err)
			}
			if st[0] != StatusErrAuth {
				t.Fatalf("flight %d status = 0x%02x, want StatusErrAuth", i, st[0])
			}
		}
		// Server must have terminated Stream 0 auth once MaxAuthProofs was reached.
		select {
		case <-cc.Context().Done():
		case <-time.After(2 * time.Second):
			t.Fatal("server did not close connection after MaxAuthProofs multi-flight rejections")
		}
	})
}

func TestClientOnAuthSuccessCallback(t *testing.T) {
	t.Parallel()

	const wantFP = "SHA256:test-exit-matched-fp"
	var gotFP atomic.Value
	c := NewClient(ClientConfig{
		Dial: func(_ context.Context, _ ExitNode) (DialResult, error) {
			return DialResult{
				Session:  &fakeExitSession{},
				PathKind: string(StatusDirect),
				AuthFP:   wantFP,
			}, nil
		},
		OnAuthSuccess: func(fp string) {
			gotFP.Store(fp)
		},
	})
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Select(ctx, ExitNode{Name: "tokyo"}); err != nil {
		t.Fatalf("Select: %v", err)
	}
	if got, _ := gotFP.Load().(string); got != wantFP {
		t.Fatalf("OnAuthSuccess fp = %q, want %q", got, wantFP)
	}
}

func TestStream0ECDSAP384UnauthorizedRejected(t *testing.T) {
	t.Parallel()
	enrolled := newTestECDSAP384ExitSigner(t)
	unauthorized := newTestECDSAP384ExitSigner(t)
	wantWire := enrolled.PublicKey().Marshal()
	wantFP := ssh.FingerprintSHA256(enrolled.PublicKey())

	cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
				return bytes.Equal(pubKeyWire, wantWire) && fp == wantFP
			},
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := DialSession(ctx, cc, hostPub, staticSigners(unauthorized)); !errors.Is(err, ErrAuth) {
		t.Fatalf("DialSession(unauthorized P-384) = %v, want ErrAuth", err)
	}
}
