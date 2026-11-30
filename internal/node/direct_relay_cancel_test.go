package node

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

// fakeRelay is a minimal stand-in for the in-room relay R that a target node
// dials in (*directLink).dialRelay: it accepts QUIC pinned to key and, per
// connection, reads the direct preface. When ack is false it then stalls —
// accepting the QUIC connection and the stream but never sending a DirectAck,
// exactly the losing candidate the cancellation fix must not leak. When ack is
// true it answers the ack, then reads the inner SSH banner B's session handler
// writes, proving the winning session started, and records it.
type fakeRelay struct {
	key  ed25519.PrivateKey
	tr   *quic.Transport
	ln   *quic.Listener
	pc   net.PacketConn
	port int
	ack  bool

	greetedOnce sync.Once
	greeted     chan struct{} // closed once a preface hello was read
	winOnce     sync.Once
	win         chan struct{} // closed once the winner's SSH banner was read

	mu    sync.Mutex
	conns []*quic.Conn
}

func startFakeRelay(t *testing.T, key ed25519.PrivateKey, ack bool) *fakeRelay {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := selfSignedCert(key)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRelay{
		key:     key,
		pc:      pc,
		port:    pc.LocalAddr().(*net.UDPAddr).Port,
		ack:     ack,
		greeted: make(chan struct{}),
		win:     make(chan struct{}),
	}
	f.tr = &quic.Transport{Conn: pc}
	ln, err := f.tr.Listen(&tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN},
		MinVersion:   tls.VersionTLS13,
	}, &quic.Config{MaxIdleTimeout: 60 * time.Second, KeepAlivePeriod: 25 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	f.ln = ln
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		_ = f.tr.Close()
		_ = pc.Close()
	})
	go f.serve(ctx)
	return f
}

func (f *fakeRelay) serve(ctx context.Context) {
	for {
		conn, err := f.ln.Accept(ctx)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns = append(f.conns, conn)
		f.mu.Unlock()
		go f.handle(ctx, conn)
	}
}

func (f *fakeRelay) handle(ctx context.Context, conn *quic.Conn) {
	st, err := conn.AcceptStream(ctx)
	if err != nil {
		return
	}
	if _, _, err := proto.ReadDirectHello(st); err != nil {
		return
	}
	f.greetedOnce.Do(func() { close(f.greeted) })
	if !f.ack {
		// Stalled preface: hold the stream open and never answer. Return only
		// when the client closes the connection (the cancellation under test).
		<-conn.Context().Done()
		return
	}
	if err := proto.WriteDirectAck(st, 0); err != nil {
		return
	}
	// The winning session handler (serveConn) now runs on the stream; it writes
	// the SSH version banner before reading anything, so reading "SSH-" proves
	// the session started.
	buf := make([]byte, 4)
	_ = st.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(st, buf); err == nil && string(buf) == "SSH-" {
		f.winOnce.Do(func() { close(f.win) })
	}
	// Answer the version line and close the stream so the inner SSH handshake
	// errors out and dialRelay returns.
	_, _ = st.Write([]byte("SSH-2.0-fakerelay\r\n"))
	_ = st.Close()
	<-conn.Context().Done()
}

// firstConn waits until the relay has accepted a connection and read its
// preface, so a test can be sure dialRelay is past Dial and blocked in the ack.
func (f *fakeRelay) firstConn(t *testing.T) *quic.Conn {
	t.Helper()
	select {
	case <-f.greeted:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled relay never received a preface")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.conns) == 0 {
		t.Fatal("relay accepted no connection")
	}
	return f.conns[0]
}

// fakeHostKeyString renders key as the authorized_keys line a RelayControl's
// RelayHostKey carries, so dialRelay pins the fake relay's QUIC certificate.
func fakeHostKeyString(key ed25519.PrivateKey) string {
	pub, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		panic(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

// A winning relayed dial cancels its losing candidates promptly: a candidate
// that accepts QUIC and the stream but stalls before DirectAck is closed as
// soon as another candidate wins, not at relayDialTimeout (15s).
func TestDialRelayCancelsStalledLoserOnWin(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dlB := startDirect2(t, srv, StunConfig{Primary: "off"})

	key := hostKey(t)
	stall := startFakeRelay(t, key, false)
	fast := startFakeRelay(t, key, true)

	ctrl := proto.RelayControl{
		Role:         "target",
		RelayHostKey: fakeHostKeyString(key),
		Token:        "relaytok",
		RelayCands: []proto.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: stall.port},
			{Type: "host", Host: "127.0.0.1", Port: fast.port},
		},
	}
	done := make(chan struct{})
	go func() {
		dlB.dialRelay(ctrl)
		close(done)
	}()

	// The fast candidate wins and B's session handler starts on its stream.
	select {
	case <-fast.win:
	case <-time.After(5 * time.Second):
		t.Fatal("winning relayed session never started")
	}

	// The stalled loser's QUIC connection must be closed promptly by the
	// cancellation, well before the 15s dial timeout.
	sconn := stall.firstConn(t)
	select {
	case <-sconn.Context().Done():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("stalled losing dial was not cancelled within 500ms (leaked for relayDialTimeout)")
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("dialRelay did not return after the winner ended")
	}
}

// Closing the direct link aborts an in-flight relayed dial promptly instead of
// leaving it blocked in the preface until relayDialTimeout.
func TestDialRelayShutdownAbortsInFlight(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dlB := startDirect2(t, srv, StunConfig{Primary: "off"})

	key := hostKey(t)
	stall := startFakeRelay(t, key, false)

	ctrl := proto.RelayControl{
		Role:         "target",
		RelayHostKey: fakeHostKeyString(key),
		Token:        "shut",
		RelayCands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: stall.port}},
	}
	done := make(chan struct{})
	go func() {
		dlB.dialRelay(ctrl)
		close(done)
	}()

	// Wait until the dial is established and blocked in the stalled ack.
	sconn := stall.firstConn(t)

	_ = dlB.Close()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("dialRelay did not abort on shutdown within 500ms")
	}
	select {
	case <-sconn.Context().Done():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("in-flight relayed conn stayed open after node shutdown")
	}
}
