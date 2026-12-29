package listener

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
)

// resumeEntry is a DialFunc for a resume.Client that feeds each transport into
// a Listener via ServeResume, with optional offline/cut/slowFirstWrite seams.
type resumeEntry struct {
	dl *Listener

	mu             sync.Mutex
	offline        bool
	last           net.Conn
	slowFirstWrite time.Duration
}

func (d *resumeEntry) dial() (net.Conn, error) {
	d.mu.Lock()
	if d.offline {
		d.mu.Unlock()
		return nil, errors.New("resumeEntry: offline")
	}
	slow := d.slowFirstWrite
	d.mu.Unlock()

	cc, sc := net.Pipe()
	go d.dl.ServeResume(sc)

	d.mu.Lock()
	d.last = cc
	d.mu.Unlock()
	if slow > 0 {
		return &slowFirstWrite{Conn: cc, d: slow}, nil
	}
	return cc, nil
}

type slowFirstWrite struct {
	net.Conn
	d    time.Duration
	once sync.Once
}

func (c *slowFirstWrite) Write(p []byte) (int, error) {
	c.once.Do(func() { time.Sleep(c.d) })
	return c.Conn.Write(p)
}

func (d *resumeEntry) setOffline(v bool) {
	d.mu.Lock()
	d.offline = v
	d.mu.Unlock()
}

func (d *resumeEntry) cut() {
	d.mu.Lock()
	c := d.last
	d.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func runResumeClient(t *testing.T, d *resumeEntry) (*resume.Client, context.CancelFunc) {
	t.Helper()
	cl, err := resume.NewClient(d.dial, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go cl.Run(ctx)
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("resume client never became ready")
	}
	return cl, cancel
}

// TestResumeOverServeResume drops a ServeResume transport mid-session and
// proves the logical session survives reattach on a fresh stream, with a large
// 300KB payload crossing the drop delivered byte-for-byte.
func TestResumeOverServeResume(t *testing.T) {
	t.Parallel()
	const bigSize = 300000
	bigPayload := bytes.Repeat([]byte("z"), bigSize)

	dl := startListenerCfg(t, Config{
		HostKey:     hostKey(t),
		Stun:        StunConfig{Primary: "off"},
		DisableMDNS: true,
		OnStream: func(_ context.Context, c net.Conn) {
			defer c.Close()
			buf := make([]byte, 64)
			for {
				n, err := c.Read(buf)
				if n > 0 {
					if string(buf[:n]) == "BIG" {
						_, _ = c.Write(bigPayload)
					} else {
						_, _ = c.Write(buf[:n])
					}
				}
				if err != nil {
					return
				}
			}
		},
	})

	d := &resumeEntry{dl: dl}
	cl, _ := runResumeClient(t, d)
	vc := cl.Conn()

	roundTripEcho(t, vc, "before")

	if _, err := vc.Write([]byte("BIG")); err != nil {
		t.Fatal(err)
	}
	type res struct {
		b   []byte
		err error
	}
	started := make(chan struct{})
	ch := make(chan res, 1)
	go func() {
		var out bytes.Buffer
		first := make([]byte, 4096)
		k, rerr := vc.Read(first)
		if k > 0 {
			out.Write(first[:k])
		}
		close(started)
		if rerr != nil {
			ch <- res{nil, rerr}
			return
		}
		rest := make([]byte, bigSize-k)
		if _, rerr := io.ReadFull(vc, rest); rerr != nil {
			ch <- res{nil, rerr}
			return
		}
		out.Write(rest)
		ch <- res{out.Bytes(), nil}
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("large payload never started streaming")
	}
	d.cut()

	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("large output across drop: %v", r.err)
		}
		if len(r.b) != bigSize || !bytes.Equal(r.b, bigPayload) {
			t.Fatalf("large output across drop: got %d bytes (want %d, exact match=%v)",
				len(r.b), bigSize, bytes.Equal(r.b, bigPayload))
		}
	case <-time.After(15 * time.Second):
		t.Fatal("large output never completed after reattach")
	}

	roundTripEcho(t, vc, "after")
}

// TestResumeCrossTransportQUICToServeResume opens a resume session over the
// direct QUIC leg, drops it, and reattaches over ServeResume — proving both
// entry points share one resume manager.
func TestResumeCrossTransportQUICToServeResume(t *testing.T) {
	t.Parallel()
	priv := hostKey(t)
	dl := startListener(t, priv, StunConfig{Primary: "off"})
	if r := dl.HandlePunch(t.Context(), link.PunchReq{Token: "resume-quic"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	relayed := &resumeEntry{dl: dl}

	var (
		mu       sync.Mutex
		qconn    *quic.Conn
		attempts int
	)
	dial := func() (net.Conn, error) {
		relayed.mu.Lock()
		off := relayed.offline
		relayed.mu.Unlock()
		if off {
			return nil, errors.New("offline")
		}
		mu.Lock()
		attempts++
		first := attempts == 1
		mu.Unlock()
		if first {
			conn := quicDial(t, dl, priv, "resume-quic", link.DirectFlagResume)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			st, err := conn.OpenStreamSync(ctx)
			if err != nil {
				return nil, err
			}
			mu.Lock()
			qconn = conn
			mu.Unlock()
			return &quicStreamConn{Stream: st, conn: conn}, nil
		}
		return relayed.dial()
	}

	cl, err := resume.NewClient(dial, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cl.Run(ctx)
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("resume client never became ready")
	}

	roundTripEcho(t, cl.Conn(), "over-quic")

	// Drop the QUIC transport; the session must reattach over ServeResume.
	mu.Lock()
	qc := qconn
	mu.Unlock()
	if qc != nil {
		_ = qc.CloseWithError(0, "")
	}
	roundTripEcho(t, cl.Conn(), "over-relay")
}

func TestRevokeDetachedResumeSession(t *testing.T) {
	t.Parallel()
	var dl *Listener
	dl = startListenerCfg(t, Config{
		HostKey:     hostKey(t),
		Stun:        StunConfig{Primary: "off"},
		DisableMDNS: true,
		OnStream: func(_ context.Context, c net.Conn) {
			defer c.Close()
			if !dl.IsResumedConn(c) {
				t.Errorf("IsResumedConn = false for accepted resumed conn")
			}
			if !dl.AttachResumeOwner(c, "ssh:caller-1") {
				t.Errorf("AttachResumeOwner returned false")
			}
			_, _ = io.Copy(c, c)
		},
	})

	d := &resumeEntry{dl: dl}
	cl, err := resume.NewClient(d.dial, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- cl.Run(ctx) }()
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("resume client never became ready")
	}
	roundTripEcho(t, cl.Conn(), "live")

	// Detach and keep it detached: cut the transport and refuse to reconnect.
	d.setOffline(true)
	d.cut()
	eventually(t, 5*time.Second, "resume session to detach", func() bool {
		n, _ := dl.BusyResumeSessions(time.Minute)
		return n == 0
	})

	dl.CloseResumeByOwner("ssh:caller-1")

	// Let the client try to reattach: it must be told the session is gone.
	d.setOffline(false)
	select {
	case err := <-runErr:
		if !errors.Is(err, resume.ErrInvalidSession) {
			t.Fatalf("client Run = %v, want ErrInvalidSession", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("client never failed after revoking a detached session")
	}
}

// TestPunchAdvertisesResume checks the PunchResp.Resume capability is set only
// when the listener's resume manager is enabled.
func TestPunchAdvertisesResume(t *testing.T) {
	t.Parallel()
	dlOff := startListenerCfg(t, Config{
		HostKey:       hostKey(t),
		Stun:          StunConfig{Primary: "off"},
		DisableMDNS:   true,
		DisableResume: true,
	})
	if r := dlOff.HandlePunch(t.Context(), link.PunchReq{Token: "no-resume"}); r.Resume {
		t.Fatal("resume advertised while resume is disabled")
	}
	dlOn := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	if r := dlOn.HandlePunch(t.Context(), link.PunchReq{Token: "resume"}); !r.Resume {
		t.Fatal("resume not advertised with resume enabled")
	}
}

// TestResumeRelayedSlowFirstByte proves ServeResume has no sniff timer: even
// when the caller's resume magic arrives 500ms late, the session opens on the
// first try.
func TestResumeRelayedSlowFirstByte(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	d := &resumeEntry{dl: dl, slowFirstWrite: 500 * time.Millisecond}
	cl, _ := runResumeClient(t, d)
	roundTripEcho(t, cl.Conn(), "late")
}

// TestResumeDirectSlowFirstByte proves the direct-QUIC leg routes a resume-
// flagged hello straight to the resume engine with no timer: a caller whose
// resume magic arrives 500ms late still opens on the first try over real QUIC.
func TestResumeDirectSlowFirstByte(t *testing.T) {
	t.Parallel()
	priv := hostKey(t)
	dl := startListener(t, priv, StunConfig{Primary: "off"})
	if r := dl.HandlePunch(t.Context(), link.PunchReq{Token: "slow-direct"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	dial := func() (net.Conn, error) {
		conn := quicDial(t, dl, priv, "slow-direct", link.DirectFlagResume)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		st, err := conn.OpenStreamSync(ctx)
		if err != nil {
			return nil, err
		}
		return &slowFirstWrite{Conn: &quicStreamConn{Stream: st, conn: conn}, d: 500 * time.Millisecond}, nil
	}
	cl, err := resume.NewClient(dial, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cl.Run(ctx)
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("resume client never became ready over the direct leg")
	}

	roundTripEcho(t, cl.Conn(), "late-quic")
}

// openLoopbackQUICStreamPair creates a loopback QUIC connection pair with a
// tight receive window on the client side so flow-control backpressure is easy
// to trigger deterministically in unit tests.
func openLoopbackQUICStreamPair(t *testing.T) (server *quicStreamConn, client *quic.Stream) {
	t.Helper()
	cert, err := selfSignedCert(hostKey(t))
	if err != nil {
		t.Fatalf("selfSignedCert: %v", err)
	}
	srvPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen server udp: %v", err)
	}
	srvTr := &quic.Transport{Conn: srvPC}
	t.Cleanup(func() {
		_ = srvTr.Close()
		_ = srvPC.Close()
	})
	ln, err := srvTr.Listen(
		&tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"tunn-test"}},
		&quic.Config{MaxIdleTimeout: 30 * time.Second},
	)
	if err != nil {
		t.Fatalf("quic listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	cliPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen client udp: %v", err)
	}
	cliTr := &quic.Transport{Conn: cliPC}
	t.Cleanup(func() {
		_ = cliTr.Close()
		_ = cliPC.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type accepted struct {
		conn *quic.Conn
		st   *quic.Stream
		err  error
	}
	accCh := make(chan accepted, 1)
	go func() {
		c, aerr := ln.Accept(ctx)
		if aerr != nil {
			accCh <- accepted{err: aerr}
			return
		}
		st, serr := c.AcceptStream(ctx)
		accCh <- accepted{conn: c, st: st, err: serr}
	}()

	cliConn, err := cliTr.Dial(
		ctx,
		srvPC.LocalAddr(),
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"tunn-test"}},
		&quic.Config{
			MaxIdleTimeout:             30 * time.Second,
			InitialStreamReceiveWindow: 16 << 10,
			MaxStreamReceiveWindow:     16 << 10,
		},
	)
	if err != nil {
		t.Fatalf("quic dial: %v", err)
	}
	t.Cleanup(func() { _ = cliConn.CloseWithError(0, "") })

	cliStream, err := cliConn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := cliStream.Write([]byte{1}); err != nil {
		t.Fatalf("client prime write: %v", err)
	}

	acc := <-accCh
	if acc.err != nil {
		t.Fatalf("server accept: %v", acc.err)
	}
	t.Cleanup(func() { _ = acc.conn.CloseWithError(0, "") })

	var prime [1]byte
	if _, err := io.ReadFull(acc.st, prime[:]); err != nil {
		t.Fatalf("server prime read: %v", err)
	}
	return &quicStreamConn{Stream: acc.st, conn: acc.conn}, cliStream
}

// TestQUICStreamConnCloseUnblocksFlowControlledWrite verifies both invariants
// of quicStreamConn.Close:
//  1. A concurrent Write blocked on QUIC flow control unblocks promptly on
//     Close (instead of waiting for MaxIdleTimeout).
//  2. On a live stream, bytes written just before Close are still delivered
//     cleanly with FIN (no RESET_STREAM), preserving frameInvalid delivery.
func TestQUICStreamConnCloseUnblocksFlowControlledWrite(t *testing.T) {
	t.Parallel()

	t.Run("unblocks_flow_controlled_write", func(t *testing.T) {
		t.Parallel()
		srvQC, _ := openLoopbackQUICStreamPair(t)

		wrote := make(chan int, 64)
		writeErr := make(chan error, 1)
		go func() {
			chunk := bytes.Repeat([]byte("a"), 4096)
			for {
				n, err := srvQC.Write(chunk)
				if err != nil {
					writeErr <- err
					return
				}
				select {
				case wrote <- n:
				default:
				}
			}
		}()

		quiet := time.NewTimer(100 * time.Millisecond)
		defer quiet.Stop()
		deadline := time.After(5 * time.Second)
	waitBlocked:
		for {
			select {
			case err := <-writeErr:
				t.Fatalf("Write failed unexpectedly before Close: %v", err)
			case <-wrote:
				if !quiet.Stop() {
					select {
					case <-quiet.C:
					default:
					}
				}
				quiet.Reset(100 * time.Millisecond)
			case <-quiet.C:
				break waitBlocked
			case <-deadline:
				t.Fatal("Write never blocked on QUIC flow control")
			}
		}

		_ = srvQC.Close()
		select {
		case err := <-writeErr:
			if err == nil {
				t.Fatal("blocked Write returned nil error after Close")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("quicStreamConn.Close did not unblock flow-controlled Write promptly")
		}
	})

	t.Run("delivers_buffered_bytes_and_fin", func(t *testing.T) {
		t.Parallel()
		srvQC, cliStream := openLoopbackQUICStreamPair(t)

		const payload = "frame-invalid-graceful-close"
		if _, err := srvQC.Write([]byte(payload)); err != nil {
			t.Fatalf("server Write: %v", err)
		}
		if err := srvQC.Close(); err != nil {
			t.Fatalf("server Close: %v", err)
		}

		_ = cliStream.SetReadDeadline(time.Now().Add(3 * time.Second))
		got, err := io.ReadAll(cliStream)
		if err != nil {
			t.Fatalf("client ReadAll after server Close: %v (got=%q)", err, string(got))
		}
		if string(got) != payload {
			t.Fatalf("client read = %q, want %q", string(got), payload)
		}
	})
}

func TestResumeServerConfigGraceTTL(t *testing.T) {
	t.Parallel()
	defaults := resume.ServerDefaults()
	cases := []struct {
		name     string
		ttl      time.Duration
		wantTTL  time.Duration
		wantReap time.Duration
	}{
		{"zero_uses_default", 0, defaults.GraceTTL, defaults.ReapInterval},
		{"negative_uses_default", -2 * time.Second, defaults.GraceTTL, defaults.ReapInterval},
		{"valid_short", 2 * time.Second, 2 * time.Second, 500 * time.Millisecond},
		{"valid_very_short_clamps_reap", 100 * time.Millisecond, 100 * time.Millisecond, 50 * time.Millisecond},
		{"valid_large_keeps_default_reap", 10 * time.Minute, 10 * time.Minute, defaults.ReapInterval},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := resumeServerConfig(tc.ttl)
			if cfg.GraceTTL != tc.wantTTL {
				t.Fatalf("GraceTTL = %v, want %v", cfg.GraceTTL, tc.wantTTL)
			}
			if cfg.ReapInterval != tc.wantReap {
				t.Fatalf("ReapInterval = %v, want %v", cfg.ReapInterval, tc.wantReap)
			}
		})
	}
}

func TestCloseAllResumeSessionsNilSafe(t *testing.T) {
	t.Parallel()
	var nilListener *Listener
	if n := nilListener.CloseAllResumeSessions(); n != 0 {
		t.Fatalf("nil Listener.CloseAllResumeSessions() = %d, want 0", n)
	}
	if n := (&Listener{}).CloseAllResumeSessions(); n != 0 {
		t.Fatalf("Listener without resume manager CloseAllResumeSessions() = %d, want 0", n)
	}
}

func TestClassifyRoute(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		pathKind string
		remote   net.Addr
		want     string
	}{
		{
			name:     "relay",
			pathKind: "relay",
			remote:   &net.UDPAddr{IP: net.ParseIP("198.51.100.10"), Port: 443},
			want:     "relay",
		},
		{
			name:     "peer-relay ignores LAN IP",
			pathKind: "peer-relay",
			remote:   &net.UDPAddr{IP: net.ParseIP("192.168.1.20"), Port: 41234},
			want:     "peer-relay",
		},
		{
			name:     "direct private IPv4",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("10.0.0.5"), Port: 51000},
			want:     "direct-lan",
		},
		{
			name:     "direct loopback IPv4",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 51000},
			want:     "direct-lan",
		},
		{
			name:     "direct loopback IPv6",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("::1"), Port: 51000},
			want:     "direct-lan",
		},
		{
			name:     "direct link-local IPv6",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 51000},
			want:     "direct-lan",
		},
		{
			name:     "direct IPv4-mapped private IPv6",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("::ffff:192.168.1.5"), Port: 51000},
			want:     "direct-lan",
		},
		{
			name:     "direct public IPv4",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("203.0.113.42"), Port: 51000},
			want:     "direct-wan",
		},
		{
			name:     "direct public IPv6",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("2001:db8::42"), Port: 51000},
			want:     "direct-wan",
		},
		{
			name:     "direct nil addr defaults to direct-wan",
			pathKind: "direct",
			remote:   nil,
			want:     "direct-wan",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyRoute(tc.pathKind, tc.remote); got != tc.want {
				t.Fatalf("ClassifyRoute(%q, %v) = %q, want %q", tc.pathKind, tc.remote, got, tc.want)
			}
		})
	}
}

func TestResumeVirtualConnRoutePropagationAndChange(t *testing.T) {
	t.Parallel()
	m := resume.NewManager(resume.ServerDefaults())
	defer m.Close()

	clientC1, serverC1 := net.Pipe()
	go func() {
		_ = m.Serve(WithRouteKind(serverC1, "relay"))
	}()

	dialed := false
	cl, err := resume.NewClient(func() (net.Conn, error) {
		if !dialed {
			dialed = true
			return clientC1, nil
		}
		return nil, net.ErrClosed
	}, resume.ClientDefaults())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer cl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	go func() {
		_ = cl.Run(ctx)
	}()

	vc, err := m.Accept()
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	defer vc.Close()

	select {
	case <-cl.Ready():
	case <-ctx.Done():
		t.Fatal("timed out waiting for client ready")
	}

	if got := ConnRouteKind(vc); got != "relay" {
		t.Fatalf("initial ConnRouteKind(vc) = %q, want %q", got, "relay")
	}

	routeCh := make(chan string, 1)
	OnConnRouteChange(vc, func(route string) {
		routeCh <- route
	})
	defer OnConnRouteChange(vc, nil)

	// Swap client onto a direct-lan transport.
	clientC2, serverC2 := net.Pipe()
	go func() {
		_ = m.Serve(WithRouteKind(serverC2, "direct-lan"))
	}()
	if err := cl.SwapTransport(ctx, clientC2); err != nil {
		t.Fatalf("SwapTransport: %v", err)
	}

	select {
	case got := <-routeCh:
		if got != "direct-lan" {
			t.Fatalf("OnConnRouteChange got %q, want %q", got, "direct-lan")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for route change callback")
	}

	if got := ConnRouteKind(vc); got != "direct-lan" {
		t.Fatalf("updated ConnRouteKind(vc) = %q, want %q", got, "direct-lan")
	}
}
