package mesh

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

type errLookupStore struct {
	store.Store
	err   error
	calls atomic.Int64
}

func (s *errLookupStore) Lookup(key string) (store.LookupResult, bool, error) {
	s.calls.Add(1)
	if s.err != nil {
		return store.LookupResult{}, false, s.err
	}
	return s.Store.Lookup(key)
}

func encodeYamuxHeader(msgType uint8, flags uint16, streamID, length uint32) []byte {
	var hdr [12]byte
	hdr[0] = 0 // protoVersion
	hdr[1] = msgType
	binary.BigEndian.PutUint16(hdr[2:4], flags)
	binary.BigEndian.PutUint32(hdr[4:8], streamID)
	binary.BigEndian.PutUint32(hdr[8:12], length)
	return hdr[:]
}

func TestRefusalYamuxConfig(t *testing.T) {
	t.Parallel()
	cfg := refusalYamuxConfig(2 * time.Second)
	if err := yamux.VerifyConfig(cfg); err != nil {
		t.Fatalf("VerifyConfig(refusalYamuxConfig) = %v", err)
	}
	if cfg.AcceptBacklog != 1 {
		t.Fatalf("AcceptBacklog = %d, want 1", cfg.AcceptBacklog)
	}
	if cfg.MaxStreamWindowSize != 256*1024 {
		t.Fatalf("MaxStreamWindowSize = %d, want %d", cfg.MaxStreamWindowSize, 256*1024)
	}
	if cfg.EnableKeepAlive {
		t.Fatal("EnableKeepAlive = true, want false")
	}
}

func TestServeUnauthRefusalDeliversTypeErrorAndRejectsExtraStreams(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		getKey func(t *testing.T, f fixture) string
	}{
		{"unknown_key", func(t *testing.T, f fixture) string { return newKey(t) }},
		{"device_only_key", func(_ *testing.T, f fixture) string { return f.admin }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			key := tc.getKey(t, f)

			// 1. Verify stream 1 receives proto.TypeError(ErrNotNodeKey) and
			// extra streams are rejected with GOAWAY while stream 1 is open.
			srvConn, cliConn := net.Pipe()
			serveDone := make(chan error, 1)
			go func() { serveDone <- f.m.Serve(srvConn, key, "") }()

			cliCfg := yamux.DefaultConfig()
			cliCfg.LogOutput = io.Discard
			cliSess, err := yamux.Client(cliConn, cliCfg)
			if err != nil {
				t.Fatal(err)
			}
			defer cliSess.Close()

			st1, err := cliSess.OpenStream()
			if err != nil {
				t.Fatalf("OpenStream(1): %v", err)
			}

			// Server accepts stream 1 and immediately sends GOAWAY so any
			// subsequent OpenStream fails with ErrRemoteGoAway rather than
			// buffering up to 256 streams (64 MiB).
			gotGoAway := false
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				extra, err := cliSess.OpenStream()
				if errors.Is(err, yamux.ErrRemoteGoAway) {
					gotGoAway = true
					break
				}
				if err != nil {
					t.Fatalf("unexpected OpenStream error before GOAWAY: %v", err)
				}
				_ = extra.Close()
				time.Sleep(5 * time.Millisecond)
			}
			if !gotGoAway {
				t.Fatal("expected yamux.ErrRemoteGoAway for streams beyond stream 1 on unauthorized key")
			}

			// Stream 1 still completes the refusal handshake with TypeError.
			ctrl := proto.NewConn(st1)
			if err := ctrl.Send(proto.Msg{
				Type:     proto.TypeHello,
				Version:  proto.Version,
				Platform: "linux/amd64",
				Streams:  []string{proto.StreamSSH},
			}); err != nil {
				t.Fatalf("Send(hello): %v", err)
			}
			msg, err := ctrl.Recv()
			if err != nil {
				t.Fatalf("Recv: %v", err)
			}
			if msg.Type != proto.TypeError || msg.Error != ErrNotNodeKey.Error() {
				t.Fatalf("refusal msg = %+v, want TypeError(%q)", msg, ErrNotNodeKey.Error())
			}
			_ = cliSess.Close()

			select {
			case err := <-serveDone:
				if !errors.Is(err, ErrNotNodeKey) {
					t.Fatalf("Serve err = %v, want ErrNotNodeKey", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Serve did not return after refusal")
			}
		})
	}
}

func TestServeUnauthRawStreamFloodRejectedByBacklog(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	stranger := newKey(t)

	// Use TCP so the attacker can pipeline many raw SYN+DATA frames in one burst
	// without blocking on net.Pipe synchronization.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srvConnCh := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			srvConnCh <- c
		}
	}()

	cliConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.Close()

	srvConn := <-srvConnCh
	serveDone := make(chan error, 1)
	go func() { serveDone <- f.m.Serve(srvConn, stranger, "") }()

	// Stream 1: SYN + partial hello (no newline) so Serve waits on stream 1.
	const (
		typeData         = 0x0
		typeWindowUpdate = 0x1
		typeGoAway       = 0x3
		flagSYN          = 0x1
		flagRST          = 0x8
	)
	partial := []byte(`{"type":"hel`)
	var burst []byte
	burst = append(burst, encodeYamuxHeader(typeData, flagSYN, 1, uint32(len(partial)))...)
	burst = append(burst, partial...)

	// Flood 32 extra streams (odd client stream IDs 3, 5, ..., 65), each with a
	// 1 KiB payload. With AcceptBacklog=1 + immediate GoAway, almost all (and
	// every stream once backlog/GoAway engages) must be answered with RST/GOAWAY.
	const extraStreams = 32
	payload := make([]byte, 1024)
	for i := 0; i < extraStreams; i++ {
		id := uint32(3 + 2*i)
		burst = append(burst, encodeYamuxHeader(typeData, flagSYN, id, uint32(len(payload)))...)
		burst = append(burst, payload...)
	}
	if _, err := cliConn.Write(burst); err != nil {
		t.Fatalf("write burst: %v", err)
	}

	// Read frames emitted by the server until we see RSTs for the flooded
	// streams or the session closes.
	_ = cliConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	rstCount := 0
	sawGoAway := false
	hdr := make([]byte, 12)
	for rstCount < extraStreams-1 {
		if _, err := io.ReadFull(cliConn, hdr); err != nil {
			break
		}
		mt := hdr[1]
		flags := binary.BigEndian.Uint16(hdr[2:4])
		length := binary.BigEndian.Uint32(hdr[8:12])
		if mt == typeData && length > 0 {
			if _, err := io.CopyN(io.Discard, cliConn, int64(length)); err != nil {
				break
			}
		}
		if mt == typeWindowUpdate && flags&flagRST != 0 {
			rstCount++
		}
		if mt == typeGoAway {
			sawGoAway = true
		}
	}
	if rstCount < extraStreams-1 {
		t.Fatalf("RST count = %d, want >= %d (sawGoAway=%v)", rstCount, extraStreams-1, sawGoAway)
	}

	_ = cliConn.Close()
	select {
	case <-serveDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after client closed")
	}
}

func TestServeUnauthOversizedHelloBounded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	stranger := newKey(t)

	srvConn, cliConn := net.Pipe()
	serveDone := make(chan error, 1)
	go func() { serveDone <- f.m.Serve(srvConn, stranger, "") }()

	cliCfg := yamux.DefaultConfig()
	cliCfg.LogOutput = io.Discard
	cliSess, err := yamux.Client(cliConn, cliCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cliSess.Close()

	st, err := cliSess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	// Write > refusalMaxHelloBytes without a newline; Serve must abort cleanly.
	chunk := []byte(strings.Repeat("a", 8192))
	go func() {
		for i := 0; i < (refusalMaxHelloBytes/len(chunk))+4; i++ {
			if _, err := st.Write(chunk); err != nil {
				return
			}
		}
	}()

	select {
	case err := <-serveDone:
		if err == nil {
			t.Fatal("Serve returned nil for oversized refusal hello, want error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not abort on oversized refusal hello")
	}
}

func TestServeUnauthRefusalStallTimeout(t *testing.T) {
	// Not t.Parallel(): overrides package-level refusalTimeout.
	orig := refusalTimeout
	refusalTimeout = 120 * time.Millisecond
	t.Cleanup(func() { refusalTimeout = orig })

	f := newFixture(t)

	t.Run("stalled_accept_stream", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()

		cliCfg := yamux.DefaultConfig()
		cliCfg.LogOutput = io.Discard
		cliSess, err := yamux.Client(c1, cliCfg)
		if err != nil {
			t.Fatal(err)
		}
		defer cliSess.Close()

		start := time.Now()
		errCh := make(chan error, 1)
		go func() { errCh <- f.m.Serve(c2, newKey(t), "") }()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("Serve returned nil for stalled unauthorized AcceptStream, want error")
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("Serve took %v to time out, want ~%v", elapsed, refusalTimeout)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not time out on stalled unauthorized AcceptStream")
		}
	})

	t.Run("stalled_partial_hello", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()

		cliCfg := yamux.DefaultConfig()
		cliCfg.LogOutput = io.Discard
		cliSess, err := yamux.Client(c1, cliCfg)
		if err != nil {
			t.Fatal(err)
		}
		defer cliSess.Close()

		start := time.Now()
		errCh := make(chan error, 1)
		go func() { errCh <- f.m.Serve(c2, newKey(t), "") }()

		st, err := cliSess.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		// Partial JSON line without trailing newline stalls ctrl.Recv().
		if _, err := st.Write([]byte(`{"type":"hello"`)); err != nil {
			t.Fatal(err)
		}

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("Serve returned nil for stalled unauthorized hello, want error")
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("Serve took %v to time out, want ~%v", elapsed, refusalTimeout)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not time out on stalled unauthorized hello")
		}
	})
}

func TestServeTransientStoreErrorReturnsWithoutYamuxOrTypeError(t *testing.T) {
	t.Parallel()
	base, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	es := &errLookupStore{Store: base, err: store.ErrUnavailable}
	m := New(es)

	srvConn, cliConn := net.Pipe()
	defer cliConn.Close()

	serveDone := make(chan error, 1)
	go func() { serveDone <- m.Serve(srvConn, newKey(t), "") }()

	// Server must close srvConn immediately without writing any yamux or
	// proto.TypeError bytes so a real node retries instead of treating it as
	// a fatal refusal.
	_ = cliConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	n, readErr := cliConn.Read(buf)
	if n != 0 {
		t.Fatalf("Serve wrote %d bytes (%q) on transient store error, want 0", n, buf[:n])
	}
	if !errors.Is(readErr, io.EOF) {
		t.Fatalf("peer Read err = %v, want io.EOF", readErr)
	}

	select {
	case err := <-serveDone:
		if !errors.Is(err, store.ErrUnavailable) {
			t.Fatalf("Serve err = %v, want store.ErrUnavailable", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return on transient store error")
	}
	if got := es.calls.Load(); got != 1 {
		t.Fatalf("Store.Lookup calls = %d, want 1", got)
	}
}

func TestServeAuthorizedNodePreservesOutboundSynChHeadroom(t *testing.T) {
	t.Parallel()

	// yamuxcfg.Config() must remain untouched with full AcceptBacklog headroom
	// (>= 256) for both authenticated nodes and interedge pools.
	cfg := yamuxcfg.Config()
	if cfg.AcceptBacklog < 256 {
		t.Fatalf("yamuxcfg.Config().AcceptBacklog = %d, want >= 256", cfg.AcceptBacklog)
	}

	f := newFixture(t)
	// Connect an authenticated node over TCP so outbound SYNs do not block on
	// net.Pipe backpressure when the node has not yet drained AcceptStream.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srvConnCh := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			srvConnCh <- c
		}
	}()

	cliConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.Close()

	srvConn := <-srvConnCh
	serveDone := make(chan error, 1)
	go func() { serveDone <- f.m.Serve(srvConn, f.gpu, "") }()

	cliSess, err := yamux.Client(cliConn, yamuxcfg.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer cliSess.Close()

	ctrlStream, err := cliSess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := proto.NewConn(ctrlStream)
	if err := ctrl.Send(proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamPunch},
	}); err != nil {
		t.Fatal(err)
	}
	w, err := ctrl.Recv()
	if err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("welcome = (%+v, %v), want TypeWelcome", w, err)
	}
	waitOnline(t, f.m, f.room, 1)

	// Open MaxNodeDataStreams (48) concurrent outbound streams while the node has
	// not yet acknowledged them: synCh must have >= 48 (in fact 256) headroom
	// and never stall on a shrunken backlog.
	node, err := f.m.Resolve(f.admin, "gpu.tunn")
	if err != nil {
		t.Fatal(err)
	}

	const wantConcurrent = MaxNodeDataStreams
	var wg sync.WaitGroup
	errs := make(chan error, wantConcurrent)
	opened := make([]*Stream, wantConcurrent)
	for i := 0; i < wantConcurrent; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			st, err := f.m.Open(ctx, node, proto.StreamSSH)
			if err != nil {
				errs <- err
				return
			}
			opened[idx] = st
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Open failed (synCh regression?): %v", err)
	}
	for _, st := range opened {
		if st != nil {
			st.Close()
		}
	}
	_ = cliSess.Close()
	<-serveDone
}
