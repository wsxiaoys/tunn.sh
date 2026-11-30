package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

// ── fake relay (an x/crypto/ssh server standing in for tunn.sh) ─────────────

// fakeRelay is a minimal relay: it authenticates any caller, answers a `punch
// <target>` session with one PunchResp line, and serves every direct-tcpip
// channel into direct. It records how many fallback channels it opened, so a
// test can assert the relay carried no data on a direct link.
type fakeRelay struct {
	addr    string
	pub     ssh.PublicKey
	punch   proto.PunchResp
	direct  func(net.Conn)
	opened  atomic.Int32
	session atomic.Int32
}

func startFakeRelay(t *testing.T, punch proto.PunchResp, direct func(net.Conn)) *fakeRelay {
	t.Helper()
	signer, err := ssh.NewSignerFromKey(testHostKey(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return nil, nil // accept any key: the test drives one known caller
		},
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	fr := &fakeRelay{addr: ln.Addr().String(), pub: signer.PublicKey(), punch: punch, direct: direct}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go fr.serve(c, cfg)
		}
	}()
	return fr
}

func (f *fakeRelay) serve(c net.Conn, cfg *ssh.ServerConfig) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		_ = c.Close()
		return
	}
	defer sc.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			f.session.Add(1)
			ch, sreqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go f.serveSession(ch, sreqs)
		case "direct-tcpip":
			ch, dreqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go ssh.DiscardRequests(dreqs)
			f.opened.Add(1)
			f.direct(chanConn{Channel: ch})
		default:
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
		}
	}
}

func (f *fakeRelay) serveSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		if req.WantReply {
			_ = req.Reply(true, nil)
		}
		var p struct{ Command string }
		_ = ssh.Unmarshal(req.Payload, &p)
		if strings.HasPrefix(p.Command, "punch ") {
			_ = proto.WritePunchLine(ch, f.punch)
		}
	}
}

// chanConn adapts an ssh.Channel to net.Conn for a backend (echoBackend etc.).
type chanConn struct{ ssh.Channel }

func (chanConn) LocalAddr() net.Addr              { return relayAddr{} }
func (chanConn) RemoteAddr() net.Addr             { return relayAddr{} }
func (chanConn) SetDeadline(time.Time) error      { return nil }
func (chanConn) SetReadDeadline(time.Time) error  { return nil }
func (chanConn) SetWriteDeadline(time.Time) error { return nil }

type relayAddr struct{}

func (relayAddr) Network() string { return "tcp" }
func (relayAddr) String() string  { return "relay" }

// relayBannerBackend is the node's inner sshd stand-in on the fallback stream:
// it sends a banner then echoes, so a test can see the relay path carried data.
func relayBannerBackend(c net.Conn) {
	_, _ = c.Write([]byte("SSH-2.0-fake\r\n"))
	_, _ = io.Copy(c, c)
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// testSigner is a fresh ed25519 caller key.
func testSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ── transport unit tests ────────────────────────────────────────────────────

// TestRelayClientPunch: the in-process transport opens the punch session and
// round-trips one PunchReq/PunchResp over it.
func TestRelayClientPunch(t *testing.T) {
	want := proto.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test", Candidates: []proto.Candidate{{Type: "host", Host: "10.0.0.2", Port: 22}}}
	fr := startFakeRelay(t, want, func(net.Conn) {})

	c := NewRelayClient(RelayClientConfig{Relay: fr.addr, Target: "tunn.sh+gpu", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub)})
	pch, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	defer pch.Close()
	got, err := pch.Exchange(proto.PunchReq{Token: "tok", Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: 5000}}})
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if !got.OK || got.HostKey != want.HostKey || len(got.Candidates) != 1 || got.Candidates[0].Host != "10.0.0.2" {
		t.Fatalf("punch resp = %+v, want %+v", got, want)
	}
}

// TestRelayClientDialRelay: the in-process transport opens a direct-tcpip
// channel to the target and the stream is a byte pipe with a half-close.
func TestRelayClientDialRelay(t *testing.T) {
	fr := startFakeRelay(t, proto.PunchResp{}, relayBannerBackend)

	c := NewRelayClient(RelayClientConfig{Relay: fr.addr, Target: "tunn.sh+gpu", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub)})
	rw, err := c.DialRelay(context.Background())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer rw.Close()
	if _, err := rw.Write([]byte("ping\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := rw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	got, err := io.ReadAll(rw)
	if err != nil && err != io.EOF {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(got), "SSH-2.0-fake") || !strings.Contains(string(got), "ping\n") {
		t.Fatalf("relay stream = %q", got)
	}
	if fr.opened.Load() != 1 {
		t.Fatalf("direct-tcpip opens = %d, want 1", fr.opened.Load())
	}
}

// TestRelayClientRejectsWrongHostKey: a relay whose host key does not match the
// pinned callback is refused, so an impostor relay cannot serve the caller.
func TestRelayClientRejectsWrongHostKey(t *testing.T) {
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	other := testHostKey(t)
	otherSigner, err := ssh.NewSignerFromKey(other)
	if err != nil {
		t.Fatal(err)
	}
	c := NewRelayClient(RelayClientConfig{Relay: fr.addr, Target: "tunn.sh+gpu", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(otherSigner.PublicKey())})
	if _, err := c.StartPunch(context.Background()); err == nil {
		t.Fatal("StartPunch accepted a relay with the wrong host key")
	}
}

// ── end-to-end Run tests through the in-process transport ────────────────────

// TestRunInProcessDirectWins is TestRunDirect with the embedded transport: the
// caller has no stock ssh to exec, yet the direct QUIC link wins and the relay
// channel is never opened (zero relay bytes).
//
// The win is pinned by behaviour, not by the clock. HeadStart keeps the relay
// fallback ineligible long enough for a healthy direct link to settle, so a run
// that returns with fr.opened == 0 (and the raw "hello" echo, not the relay
// banner) proves the direct link won the race without the relay ever serving as
// a data path. A wall-clock bound here would measure host CPU contention as
// much as the dial, and reds the test under load while the link is healthy.
func TestRunInProcessDirectWins(t *testing.T) {
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := proto.PunchResp{OK: true, HostKey: node.hostKeyLine, Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}}}
	fr := startFakeRelay(t, resp, relayBannerBackend)

	var out strings.Builder
	err := Run(context.Background(), Config{
		Relay: fr.addr, Target: "tunn.sh+gpu", Port: "22", StunPrimary: "off",
		Stdin: strings.NewReader("hello\n"), Stdout: &out, Log: io.Discard,
		// Defer the relay fallback far past a loopback direct handshake: the
		// ordering gate the assertions below rely on.
		HeadStart: 3 * time.Second,
		RelayTransport: NewRelayClient(RelayClientConfig{
			Relay: fr.addr, Target: "tunn.sh+gpu", Port: "22",
			Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub),
		}),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The relay's node stand-in sends an "SSH-2.0-fake" banner before echoing,
	// so a bare "hello\n" proves the bytes came over the direct link.
	if out.String() != "hello\n" {
		t.Fatalf("echo = %q, want %q", out.String(), "hello\n")
	}
	if n := fr.opened.Load(); n != 0 {
		t.Errorf("the relay fallback opened %d channel(s) on a direct link", n)
	}
}

// TestRunInProcessRelayFallback: an unreachable candidate falls back to the
// relay channel the embedded transport opens, and the node's banner plus the
// echoed bytes come back.
func TestRunInProcessRelayFallback(t *testing.T) {
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := proto.PunchResp{OK: true, HostKey: node.hostKeyLine, Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: 1}}}
	fr := startFakeRelay(t, resp, relayBannerBackend)

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: fr.addr, Target: "tunn.sh+gpu", Port: "22", StunPrimary: "off",
		Stdin: strings.NewReader("hello\n"), Stdout: &out, Log: io.Discard,
		HeadStart: 50 * time.Millisecond,
		RelayTransport: NewRelayClient(RelayClientConfig{
			Relay: fr.addr, Target: "tunn.sh+gpu", Port: "22",
			Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub),
		}),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "SSH-2.0-fake") || !strings.Contains(out.String(), "hello\n") {
		t.Fatalf("relay output = %q", out.String())
	}
	if fr.opened.Load() < 1 {
		t.Error("the relay fallback did not open a channel")
	}
}
