package mesh

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// recordingConn records every byte written to Conn so tests can deterministically
// inspect yamux wire frames without timing assumptions.
type recordingConn struct {
	net.Conn
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *recordingConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	c.buf.Write(b)
	c.mu.Unlock()
	return c.Conn.Write(b)
}

func (c *recordingConn) snapshot() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.buf.Bytes())
}

// TestYamux184_HalfClosePayloadAudit verifies tunn.sh's real Go<->Go yamux call
// paths against hashicorp/yamux#184 (where Stream.readData processes flagFIN
// before copying the data body into recvBuf, causing premature 0, io.EOF when
// a peer sends a typeData frame with flagFIN set and length > 0):
//
//  1. Wire-frame invariant: hashicorp/yamux v0.1.2 never emits flagFIN on a
//     typeData frame (Write emits typeData without FIN; Close emits a separate
//     0-length typeWindowUpdate|FIN frame), so recvLoop always copies the full
//     data body before processing FIN on tunn.sh's Go<->Go tunnels.
//  2. Concurrent ReadAll across Write+Close and mesh.relay() half-close never
//     drops payload bytes.
func TestYamux184_HalfClosePayloadAudit(t *testing.T) {
	t.Parallel()

	t.Run("go_yamux_never_piggybacks_fin_on_data_frame", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		rec := &recordingConn{Conn: c1}
		cfg := yamuxcfg.Config()
		cfg.EnableKeepAlive = false
		cli, err := yamux.Client(rec, cfg)
		if err != nil {
			t.Fatalf("yamux.Client: %v", err)
		}
		defer cli.Close()
		srv, err := yamux.Server(c2, cfg)
		if err != nil {
			t.Fatalf("yamux.Server: %v", err)
		}
		defer srv.Close()

		want := []byte("short-preface-before-half-close\n")
		readDone := make(chan []byte, 1)
		go func() {
			st, err := srv.AcceptStream()
			if err != nil {
				readDone <- nil
				return
			}
			b, _ := io.ReadAll(st)
			_ = st.Close()
			readDone <- b
		}()

		st, err := cli.OpenStream()
		if err != nil {
			t.Fatalf("OpenStream: %v", err)
		}
		if _, err := st.Write(want); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		got := <-readDone
		if !bytes.Equal(got, want) {
			t.Fatalf("server read %q, want %q", got, want)
		}

		// Parse recorded yamux v0 wire frames from client -> server:
		// 12-byte header: version(1) type(1) flags(2) streamID(4) length(4).
		const (
			typeData         = 0
			typeWindowUpdate = 1
			flagFIN          = 4
		)
		wire := rec.snapshot()
		var sawData, sawFin bool
		for len(wire) >= 12 {
			typ := wire[1]
			flags := binary.BigEndian.Uint16(wire[2:4])
			length := binary.BigEndian.Uint32(wire[8:12])
			wire = wire[12:]
			if typ == typeData {
				sawData = true
				if flags&flagFIN != 0 {
					t.Fatalf("yamux client piggybacked flagFIN on typeData frame (flags=%#x, length=%d): revisit hashicorp/yamux#184!", flags, length)
				}
				if int(length) > len(wire) {
					t.Fatalf("truncated data frame: need %d bytes, have %d", length, len(wire))
				}
				wire = wire[length:]
			} else if typ == typeWindowUpdate && flags&flagFIN != 0 {
				sawFin = true
			}
		}
		if !sawData || !sawFin {
			t.Fatalf("expected both typeData (%v) and separate typeWindowUpdate|FIN (%v) frames", sawData, sawFin)
		}
	})

	t.Run("go_yamux_write_close_concurrent_read", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		cfg := yamuxcfg.Config()
		cfg.EnableKeepAlive = false
		cli, err := yamux.Client(c1, cfg)
		if err != nil {
			t.Fatalf("yamux.Client: %v", err)
		}
		defer cli.Close()
		srv, err := yamux.Server(c2, cfg)
		if err != nil {
			t.Fatalf("yamux.Server: %v", err)
		}
		defer srv.Close()

		const iterations = 64
		want := []byte("short-preface-payload-before-fin\n")
		for i := 0; i < iterations; i++ {
			accepted := make(chan *yamux.Stream, 1)
			go func() {
				st, err := srv.AcceptStream()
				if err == nil {
					accepted <- st
				}
			}()

			st, err := cli.OpenStream()
			if err != nil {
				t.Fatalf("iter %d OpenStream: %v", i, err)
			}
			writeDone := make(chan error, 1)
			go func() {
				_, werr := st.Write(want)
				cerr := st.Close()
				if werr != nil {
					writeDone <- werr
					return
				}
				writeDone <- cerr
			}()

			srvSt := <-accepted
			got, rerr := io.ReadAll(srvSt)
			_ = srvSt.Close()
			if werr := <-writeDone; werr != nil {
				t.Fatalf("iter %d write/close: %v", i, werr)
			}
			if rerr != nil {
				t.Fatalf("iter %d ReadAll: %v", i, rerr)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("iter %d payload loss: got %q (%d bytes), want %q (%d bytes)", i, got, len(got), want, len(want))
			}
		}
	})

	t.Run("mesh_relay_half_close_preserves_short_payload", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		cfg := yamuxcfg.Config()
		cfg.EnableKeepAlive = false
		cli, err := yamux.Client(c1, cfg)
		if err != nil {
			t.Fatalf("yamux.Client: %v", err)
		}
		defer cli.Close()
		srv, err := yamux.Server(c2, cfg)
		if err != nil {
			t.Fatalf("yamux.Server: %v", err)
		}
		defer srv.Close()

		const iterations = 32
		wantReq := []byte("req-before-fin\n")
		wantResp := []byte("resp-before-fin\n")
		for i := 0; i < iterations; i++ {
			nodeErr := make(chan error, 1)
			go func() {
				nst, err := srv.AcceptStream()
				if err != nil {
					nodeErr <- err
					return
				}
				defer nst.Close()
				got, err := io.ReadAll(nst)
				if err != nil {
					nodeErr <- err
					return
				}
				if !bytes.Equal(got, wantReq) {
					nodeErr <- errors.New("short req mismatch: " + string(got))
					return
				}
				_, err = nst.Write(wantResp)
				nodeErr <- err
			}()

			st, err := cli.OpenStream()
			if err != nil {
				t.Fatalf("iter %d OpenStream: %v", i, err)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("iter %d Listen: %v", i, err)
			}
			nearCh := make(chan *net.TCPConn, 1)
			go func() {
				c, err := ln.Accept()
				_ = ln.Close()
				if err == nil {
					nearCh <- c.(*net.TCPConn)
				}
			}()
			farRaw, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatalf("iter %d Dial: %v", i, err)
			}
			callerFar := farRaw.(*net.TCPConn)
			callerNear := <-nearCh

			relayDone := make(chan struct{})
			go func() {
				defer close(relayDone)
				relay(callerNear, callerNear.CloseWrite, st, nil, nil, nil, "local")
			}()

			if _, err := callerFar.Write(wantReq); err != nil {
				t.Fatalf("iter %d caller Write: %v", i, err)
			}
			if err := callerFar.CloseWrite(); err != nil {
				t.Fatalf("iter %d caller CloseWrite: %v", i, err)
			}
			gotResp, rerr := io.ReadAll(callerFar)
			_ = callerFar.Close()
			<-relayDone
			if err := <-nodeErr; err != nil {
				t.Fatalf("iter %d node side: %v", i, err)
			}
			if rerr != nil {
				t.Fatalf("iter %d caller ReadAll: %v", i, rerr)
			}
			if !bytes.Equal(gotResp, wantResp) {
				t.Fatalf("iter %d response loss after half-close: got %q, want %q", i, gotResp, wantResp)
			}
		}
	})
}

type stallWriteConn struct {
	net.Conn
	mu       sync.Mutex
	block    bool
	release  chan struct{}
	writeHit chan struct{}
	hitOnce  sync.Once
}

func (c *stallWriteConn) startStalling() {
	c.mu.Lock()
	c.block = true
	c.mu.Unlock()
}

func (c *stallWriteConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	block := c.block
	c.mu.Unlock()
	if block {
		c.hitOnce.Do(func() { close(c.writeHit) })
		<-c.release
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(b)
}

// TestYamux192_WriteDeadlineAndAbort verifies hashicorp/yamux#192 mitigations
// on internal/mesh's live call paths:
//  1. Native sendWindow == 0 honors SetWriteDeadline with yamux.ErrTimeout.
//  2. Mesh.openNode enforces ctx deadline promptly when the underlying node
//     transport is stalled (waitForSendErr ignoring SetWriteDeadline) and
//     releases the data-stream slot immediately.
//  3. abort() wakes a blocked Stream.Read immediately even when the underlying
//     transport write is stalled (SetDeadline runs before Stream.Close).
func TestYamux192_WriteDeadlineAndAbort(t *testing.T) {
	t.Parallel()

	t.Run("window_zero_honors_write_deadline", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		cfg := yamuxcfg.Config()
		cfg.MaxStreamWindowSize = 256 * 1024
		cfg.EnableKeepAlive = false
		cli, err := yamux.Client(c1, cfg)
		if err != nil {
			t.Fatalf("yamux.Client: %v", err)
		}
		defer cli.Close()
		srv, err := yamux.Server(c2, cfg)
		if err != nil {
			t.Fatalf("yamux.Server: %v", err)
		}
		defer srv.Close()

		accepted := make(chan *yamux.Stream, 1)
		go func() {
			st, err := srv.AcceptStream()
			if err == nil {
				accepted <- st
			}
		}()
		st, err := cli.OpenStream()
		if err != nil {
			t.Fatalf("OpenStream: %v", err)
		}
		defer st.Close()

		fill := make([]byte, 256*1024)
		if _, err := st.Write(fill); err != nil {
			t.Fatalf("fill Write: %v", err)
		}
		srvSt := <-accepted
		defer srvSt.Close()

		_ = st.SetWriteDeadline(time.Now().Add(80 * time.Millisecond))
		start := time.Now()
		_, err = st.Write([]byte("x"))
		elapsed := time.Since(start)
		if !errors.Is(err, yamux.ErrTimeout) {
			t.Fatalf("window==0 Write err = %v, want yamux.ErrTimeout", err)
		}
		if elapsed > time.Second {
			t.Fatalf("window==0 Write took %v, expected ~80ms", elapsed)
		}
	})

	t.Run("openNode_stalled_transport_honors_ctx_deadline", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		release := make(chan struct{})
		var relOnce sync.Once
		unblock := func() { relOnce.Do(func() { close(release) }) }

		stalled := &stallWriteConn{
			Conn:     c1,
			release:  release,
			writeHit: make(chan struct{}),
		}

		cfg := yamuxcfg.Config()
		cfg.EnableKeepAlive = false
		srvSess, err := yamux.Server(stalled, cfg)
		if err != nil {
			t.Fatalf("yamux.Server: %v", err)
		}
		cliSess, err := yamux.Client(c2, cfg)
		if err != nil {
			t.Fatalf("yamux.Client: %v", err)
		}
		defer func() {
			unblock()
			_ = cliSess.Close()
			_ = srvSess.Close()
		}()

		st, err := store.Open("")
		if err != nil {
			t.Fatal(err)
		}
		m := New(st)
		n := &Node{
			Room:  "r1",
			Key:   "k1",
			Kinds: []string{proto.StreamSSH},
			sess:  srvSess,
		}

		stalled.startStalling()

		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()

		done := make(chan error, 1)
		start := time.Now()
		go func() {
			_, oerr := m.openNode(ctx, n, proto.StreamSSH, []byte("hello"))
			done <- oerr
		}()

		<-stalled.writeHit
		select {
		case oerr := <-done:
			if !errors.Is(oerr, context.DeadlineExceeded) {
				t.Fatalf("openNode err = %v, want context.DeadlineExceeded", oerr)
			}
			if d := time.Since(start); d > time.Second {
				t.Fatalf("openNode took %v, want bounded by ctx deadline (120ms)", d)
			}
			if got := n.dataStreams.Load(); got != 0 {
				t.Fatalf("dataStreams = %d after timed-out openNode, want 0", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("openNode stalled past ctx deadline (hashicorp/yamux#192)")
		}
	})

	t.Run("abort_wakes_read_even_when_write_stalled", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		release := make(chan struct{})
		var relOnce sync.Once
		unblock := func() { relOnce.Do(func() { close(release) }) }

		stalled := &stallWriteConn{
			Conn:     c1,
			release:  release,
			writeHit: make(chan struct{}),
		}
		cfg := yamuxcfg.Config()
		cfg.EnableKeepAlive = false
		cliSess, err := yamux.Client(stalled, cfg)
		if err != nil {
			t.Fatalf("yamux.Client: %v", err)
		}
		srvSess, err := yamux.Server(c2, cfg)
		if err != nil {
			t.Fatalf("yamux.Server: %v", err)
		}
		defer func() {
			unblock()
			_ = srvSess.Close()
			_ = cliSess.Close()
		}()

		accepted := make(chan *yamux.Stream, 1)
		go func() {
			st, err := srvSess.AcceptStream()
			if err == nil {
				accepted <- st
			}
		}()
		st, err := cliSess.OpenStream()
		if err != nil {
			t.Fatalf("OpenStream: %v", err)
		}
		far := <-accepted
		defer far.Close()

		// Now stall all further writes on cliSess so st.Close() -> sendClose()
		// blocks in waitForSendErr.
		stalled.startStalling()

		readDone := make(chan error, 1)
		readStarted := make(chan struct{})
		go func() {
			close(readStarted)
			_, rerr := st.Read(make([]byte, 16))
			readDone <- rerr
		}()
		<-readStarted

		// Run abort asynchronously (its Close will block on stalled write),
		// and verify Read wakes immediately because SetDeadline runs BEFORE Close.
		go abort(st)

		select {
		case rerr := <-readDone:
			if !errors.Is(rerr, yamux.ErrTimeout) {
				t.Fatalf("Read after abort = %v, want yamux.ErrTimeout", rerr)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("abort did not wake blocked Read while transport write was stalled")
		}
	})
}
