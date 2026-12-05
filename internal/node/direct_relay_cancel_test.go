package node

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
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

// The relayed-cancel tests below must not depend on goroutine scheduling: a
// fixed wall-clock window around the assertion flakes under -race and on a
// loaded host. Each waits on an observable signal instead, with a bound that is
// generous yet still far below relayDialTimeout (15s), so a regression that
// leaks the in-flight dial until the timeout still fails the test.
const (
	// relayTestTimeout bounds waits that only need to outlast normal
	// scheduling jitter (the signal is expected almost immediately).
	relayTestTimeout = 10 * time.Second
	// relayCancelWait bounds the assertion that a losing/in-flight dial was
	// aborted: it must fire well before relayDialTimeout.
	relayCancelWait = 5 * time.Second
)

// fakeRelay is a minimal stand-in for the in-room relay R that a target node
// dials in (*directLink).dialRelay: it accepts QUIC pinned to key and, per
// connection, reads the direct preface. When ack is false it then stalls —
// accepting the QUIC connection and the stream but never sending a DirectAck,
// exactly the losing candidate the cancellation fix must not leak. When ack is
// true it answers the ack, then reads the inner SSH banner B's session handler
// writes, proving the winning session started, and holds the session live until
// the test releases it (releaseSession) so a test can observe the loser's fate
// while the winner is still running.
//
// gate, when non-nil, delays the ack until it is closed: a test can order a
// gated winner strictly after another relay has delivered its preface, so the
// loser is deterministically a connected, preface-blocked candidate when the
// winner wins.
type fakeRelay struct {
	key  ed25519.PrivateKey
	tr   *quic.Transport
	ln   *quic.Listener
	pc   net.PacketConn
	port int
	ack  bool

	gate <-chan struct{} // optional: ack is withheld until closed

	greetedOnce sync.Once
	greeted     chan struct{} // closed once a preface hello was read
	winOnce     sync.Once
	win         chan struct{} // closed once the winner's SSH banner was read
	releaseOnce sync.Once
	release     chan struct{} // closed by releaseSession to end the winning session

	mu    sync.Mutex
	conns []*quic.Conn
}

func startFakeRelay(t *testing.T, key ed25519.PrivateKey, ack bool, gate <-chan struct{}) *fakeRelay {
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
		gate:    gate,
		greeted: make(chan struct{}),
		win:     make(chan struct{}),
		release: make(chan struct{}),
	}
	f.tr = &quic.Transport{Conn: pc}
	ln, err := f.tr.Listen(&tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN3},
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

// releaseSession ends a held-open winning session so dialRelay returns.
func (f *fakeRelay) releaseSession() {
	f.releaseOnce.Do(func() { close(f.release) })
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
	// A rung-3 relay leg carries its token and flags in the TLS handshake and
	// writes only the one-byte leg-open marker: consume it and treat the stream
	// as greeted.
	_ = st.SetReadDeadline(time.Now().Add(5 * time.Second))
	if err := proto.ReadRelayLegOpen(st); err != nil {
		return
	}
	f.greetedOnce.Do(func() { close(f.greeted) })
	if !f.ack {
		// Stalled preface: hold the stream open and never answer. Return only
		// when the client closes the connection (the cancellation under test).
		<-conn.Context().Done()
		return
	}
	if f.gate != nil {
		// Withhold the ack until the gated peer's preface has been delivered,
		// so this relay deterministically wins only after that peer is a
		// connected, preface-blocked loser.
		select {
		case <-f.gate:
		case <-conn.Context().Done():
			return
		}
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
	// Hold the winning session live until the test releases it: the loser's
	// cancellation must not depend on the winner's session ending.
	select {
	case <-f.release:
	case <-conn.Context().Done():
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
	case <-time.After(relayTestTimeout):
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
// soon as another candidate wins, not at relayDialTimeout (15s). The winner's
// session is held open for the whole assertion, so a regression that only
// closes losers when dialRelay returns (rather than on the win) still fails.
func TestDialRelayCancelsStalledLoserOnWin(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dlB := startDirect2(t, srv, StunConfig{Primary: "off"})

	key := hostKey(t)
	stall := startFakeRelay(t, key, false, nil)
	// Gate the winner's ack on the stalled loser's preface: the loser is a
	// connected, preface-blocked candidate by the time the winner wins.
	fast := startFakeRelay(t, key, true, stall.greeted)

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
	// Because the ack is gated on stall.greeted, the stalled loser has already
	// delivered its preface here — no scheduling race with the winner.
	select {
	case <-fast.win:
	case <-time.After(relayTestTimeout):
		t.Fatal("winning relayed session never started")
	}

	// The stalled loser's QUIC connection must be closed promptly by the
	// cancellation, while the winning session is still live and well before
	// the 15s dial timeout.
	sconn := stall.firstConn(t)
	select {
	case <-sconn.Context().Done():
	case <-time.After(relayCancelWait):
		t.Fatal("stalled losing dial was not cancelled on win (leaked for relayDialTimeout)")
	}

	// Release the winning session and confirm dialRelay returns.
	fast.releaseSession()
	select {
	case <-done:
	case <-time.After(relayTestTimeout):
		t.Fatal("dialRelay did not return after the winner ended")
	}
}

// Closing the direct link aborts an in-flight relayed dial promptly instead of
// leaving it blocked in the preface until relayDialTimeout.
func TestDialRelayShutdownAbortsInFlight(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dlB := startDirect2(t, srv, StunConfig{Primary: "off"})

	key := hostKey(t)
	stall := startFakeRelay(t, key, false, nil)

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
	_ = stall.firstConn(t)

	// The observable client-side signal that the in-flight dial aborted on
	// shutdown is that dialRelay returns. The stalled relay's own conn context
	// is NOT a usable signal here: Close tears down the shared QUIC transport
	// and socket, which drops the connection without a CONNECTION_CLOSE frame,
	// so the peer only notices at its idle timeout — asserting on it races the
	// transport teardown. dialRelay returning promptly (well before
	// relayDialTimeout) is the guarantee, and it goes red if the shutdown abort
	// is removed (the dial then blocks until the 15s context deadline).
	_ = dlB.Close()
	select {
	case <-done:
	case <-time.After(relayCancelWait):
		t.Fatal("dialRelay did not abort on shutdown promptly (blocked past relayCancelWait, would leak for relayDialTimeout)")
	}
}

// TestDialRelayAbortsFallbackConnOnCancel pins the connection a cancelled relay
// dial closes on the 0-RTT fallback path. openRelayLeg arms the cancel-abort
// per-connection: the pre-0-RTT conn before the first open, and the
// NextConnection fallback conn before the retry. This drives a REAL fallback —
// a rotated-away session ticket makes R reject the 0-RTT attempt, so
// OpenStreamSync reports quic.Err0RTTRejected — and asserts that the live abort
// is armed on the conn the leg runs on and that a cancellation closes exactly
// that conn. A fix that merely captures the first conn by value (silencing the
// race detector without re-arming the fallback) cannot satisfy the "live abort"
// assertion: it would arm the conn the leg has left.
func TestDialRelayAbortsFallbackConnOnCancel(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	const d = 60 * time.Millisecond
	dl := startDirectOn(t, srv, newDelayConn(loopbackPacketConn(t), d))
	for _, tok := range []string{"fb-a", "fb-b"} {
		if r := punch(t, srv, proto.PunchReq{Token: tok}); !r.OK {
			t.Fatalf("punch refused: %+v", r)
		}
	}

	pc := newDelayConn(loopbackPacketConn(t), d)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}
	cache := &constSessionCache{}

	// Warm a session ticket under token "fb-a", then rotate the relay's ticket
	// key: the cached ticket is now stale, so R rejects the 0-RTT attempt.
	warmTicket(t, tr, addr, srv, "fb-a", cache)
	dl.rotateTicketKey()

	earlyTLS := clientTLS3(t, srv.hostPriv, "fb-b", 0)
	earlyTLS.ClientSessionCache = cache
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := tr.DialEarly(ctx, addr, earlyTLS, &quic.Config{})
	if err != nil {
		t.Fatalf("0-RTT dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseWithError(0, "") })

	// Wait for the rejection to land: quic-go closes the stream map with
	// quic.Err0RTTRejected and keeps it reset until NextConnection, so
	// openRelayLeg's first OpenStreamSync reports it — a deterministic entry
	// into the fallback branch. Polling the same call the production code makes
	// keeps the trigger faithful; opening in the 0-RTT window instead would
	// take the non-fallback path.
	deadline := time.Now().Add(relayTestTimeout)
	for {
		sctx, scancel := context.WithTimeout(ctx, 200*time.Millisecond)
		st, oerr := conn.OpenStreamSync(sctx)
		scancel()
		if st != nil {
			_ = st.Close()
		}
		if errors.Is(oerr, quic.Err0RTTRejected) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the relay never rejected the 0-RTT attempt (ticket not stale?)")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Observe the abort registrations: every conn openRelayLeg arms, in order,
	// and whether its stop was invoked.
	type armRecord struct {
		conn    *quic.Conn
		stopped bool
	}
	var mu sync.Mutex
	var records []*armRecord
	arm := func(c *quic.Conn) func() bool {
		stop := context.AfterFunc(ctx, func() { _ = c.CloseWithError(0, "") })
		rec := &armRecord{conn: c}
		mu.Lock()
		records = append(records, rec)
		mu.Unlock()
		return func() bool {
			mu.Lock()
			rec.stopped = true
			mu.Unlock()
			return stop()
		}
	}

	st, used, stopCancel, err := dl.openRelayLeg(ctx, conn, arm)
	if err != nil {
		t.Fatalf("openRelayLeg on the fallback path: %v", err)
	}
	if st == nil {
		t.Fatal("openRelayLeg returned no stream on the fallback path")
	}
	defer func() { _ = st.Close() }()

	mu.Lock()
	got := append([]*armRecord(nil), records...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("openRelayLeg armed %d conns; want 2 (the pre-0-RTT conn, then the NextConnection fallback conn)", len(got))
	}
	if !got[0].stopped {
		t.Fatal("the pre-0-RTT conn's abort was not stopped on the fallback: a cancellation would still close the conn the leg left")
	}
	// The live abort must be armed on the conn the leg runs on. On quic-go
	// v0.66.0 NextConnection hands back the same *quic.Conn, so got[0].conn and
	// got[1].conn are the same object here; this assertion is the invariant
	// that survives a version which returns a distinct fallback handle.
	if got[1].conn != used {
		t.Fatal("the live abort is armed on a conn different from the one the leg runs on")
	}

	// A cancellation must close the conn the leg ended on.
	cancel()
	select {
	case <-used.Context().Done():
	case <-time.After(relayCancelWait):
		t.Fatal("cancelling the dial did not close the fallback conn the leg runs on")
	}
	stopCancel()
}
