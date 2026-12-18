package listener

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
)

func hostKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func echoStream(_ context.Context, c net.Conn) {
	defer c.Close()
	_, _ = io.Copy(c, c)
}

func startListener(t *testing.T, key ed25519.PrivateKey, sc StunConfig) *Listener {
	t.Helper()
	return startListenerCfg(t, Config{
		HostKey:      key,
		Stun:         sc,
		DisableMDNS:  true,
		OnStream:     echoStream,
		OnDiagStream: echoStream,
	})
}

func startListenerCfg(t *testing.T, cfg Config) *Listener {
	t.Helper()
	if cfg.HostKey == nil {
		cfg.HostKey = hostKey(t)
	}
	if cfg.OnStream == nil {
		cfg.OnStream = echoStream
	}
	if cfg.OnDiagStream == nil {
		cfg.OnDiagStream = echoStream
	}
	l, err := New(cfg)
	if err != nil {
		t.Fatalf("listener.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go l.Start(ctx)
	t.Cleanup(func() {
		cancel()
		_ = l.Close()
	})
	return l
}

// startListenerOn builds a Listener directly on a caller-supplied PacketConn
// (e.g. a delayConn or natlab.Endpoint) and starts its loops.
func startListenerOn(t *testing.T, key ed25519.PrivateKey, pc net.PacketConn) *Listener {
	t.Helper()
	l := &Listener{
		hostPriv:       key,
		hostKeyLine:    formatSSHAuthorizedEd25519(key),
		log:            io.Discard,
		pc:             pc,
		port:           pc.LocalAddr().(*net.UDPAddr).Port,
		tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
		relays:         newRelayTable(relayBindLifetime, relaySteadyStateLifetime, relayMaxPairs),
		prefaceTimeout: directPrefaceTimeout,
		exitEnabled:    true,
		onStream:       echoStream,
		onDiagStream:   echoStream,
		closed:         make(chan struct{}),
	}
	l.stun.init(StunConfig{Primary: "off"})
	if err := l.startQUIC(pc); err != nil {
		t.Fatalf("startQUIC: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go l.Start(ctx)
	t.Cleanup(func() {
		cancel()
		_ = l.Close()
	})
	return l
}

func directClientTLS3(hostPub ed25519.PublicKey, token string, flags byte, cache tls.ClientSessionCache) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{link.DirectALPN3},
		ServerName:         link.EncodeDirectSNI(token, flags),
		MinVersion:         tls.VersionTLS13,
		ClientSessionCache: cache,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPub) {
				return errors.New("cert mismatch")
			}
			return nil
		},
	}
}

func relayTarget(dlB, dlR *Listener, vni uint32, tokB, punchTok string) {
	dlB.tokens.add(punchTok)
	go dlB.bindRelay(link.RelayControl{
		Role:       "target",
		VNI:        vni,
		RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.port}},
		Token:      tokB,
		PunchToken: punchTok,
	})
}

type chanNetMonitor struct {
	ch <-chan link.NetChange
}

func (m chanNetMonitor) Subscribe(context.Context) (<-chan link.NetChange, func()) {
	return m.ch, func() {}
}

func (m chanNetMonitor) Fingerprint() string { return "" }

var _ = geneve.UDPAddrPort
