package geneve

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
)

func TestPacketConnReadWriteAndDeadlines(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var (
			mu      sync.Mutex
			written []byte
			dstAddr net.Addr
		)
		writeTo := func(p []byte, a net.Addr) (int, error) {
			mu.Lock()
			written = append([]byte(nil), p...)
			dstAddr = a
			mu.Unlock()
			return len(p), nil
		}
		local := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5555}
		parentClosed := make(chan struct{})
		pc := NewPacketConn(writeTo, func() net.Addr { return local }, parentClosed)
		defer pc.Close()

		relayAP := netip.MustParseAddrPort("198.51.100.10:4433")
		addr := NewAddr(relayAP, 0x112233)

		// WriteTo prepends 8-byte Geneve header with GeneveProtoQUIC.
		payload := []byte("hello-quic-packet")
		n, err := pc.WriteTo(payload, addr)
		if err != nil || n != len(payload) {
			t.Fatalf("WriteTo = (%d, %v); want (%d, nil)", n, err, len(payload))
		}
		mu.Lock()
		gotWire := written
		gotDst := dstAddr
		mu.Unlock()
		et, vni, ok := link.ParseGeneveHeader(gotWire)
		if !ok || et != link.GeneveProtoQUIC || vni != 0x112233 {
			t.Fatalf("wire header = (%x, %x, %v)", et, vni, ok)
		}
		if !bytes.Equal(gotWire[link.GeneveHeaderLen:], payload) {
			t.Fatalf("wire payload = %q; want %q", gotWire[link.GeneveHeaderLen:], payload)
		}
		if gotDst.String() != "198.51.100.10:4433" {
			t.Fatalf("dst = %v; want 198.51.100.10:4433", gotDst)
		}

		// Deliver and ReadFrom round-trip, verifying payload copy isolation.
		srcBuf := []byte("incoming-quic")
		pc.Deliver(0x112233, relayAP, srcBuf)
		srcBuf[0] = 'X' // mutate caller buffer after Deliver
		buf := make([]byte, 64)
		rn, raddr, err := pc.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom: %v", err)
		}
		if string(buf[:rn]) != "incoming-quic" {
			t.Fatalf("ReadFrom data = %q; want %q", buf[:rn], "incoming-quic")
		}
		if raddr.String() != addr.String() {
			t.Fatalf("ReadFrom addr = %v; want %v", raddr, addr)
		}

		// Read deadline expiry.
		_ = pc.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		if _, _, err := pc.ReadFrom(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("ReadFrom after deadline = %v; want os.ErrDeadlineExceeded", err)
		}
		_ = pc.SetReadDeadline(time.Time{})

		// Close unblocks blocked ReadFrom with net.ErrClosed.
		done := make(chan error, 1)
		go func() {
			_, _, err := pc.ReadFrom(buf)
			done <- err
		}()
		synctest.Wait()
		_ = pc.Close()
		if err := <-done; !errors.Is(err, net.ErrClosed) {
			t.Fatalf("ReadFrom after Close = %v; want net.ErrClosed", err)
		}
		if _, err := pc.WriteTo(payload, addr); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("WriteTo after Close = %v; want net.ErrClosed", err)
		}
	})
}

func TestBinder3WayHandshakeAndLossRetry(t *testing.T) {
	t.Parallel()
	const vni = uint32(0x424242)
	const tok = "0123456789abcdef0123456789abcdef"
	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9000}
	var nonce [link.GeneveNonceLen]byte
	for i := range nonce {
		nonce[i] = byte(i + 7)
	}

	var (
		binder   *Binder
		reqCount atomic.Int32
		ansCount atomic.Int32
		closedCh = make(chan struct{})
	)
	defer close(closedCh)

	writeTo := func(p []byte, a net.Addr) (int, error) {
		et, gotVNI, ok := link.ParseGeneveHeader(p)
		if !ok || et != link.GeneveProtoControl || gotVNI != vni {
			return len(p), nil
		}
		payload := p[link.GeneveHeaderLen:]
		switch payload[0] {
		case link.GeneveBindReq:
			gotTok, ok := link.DecodeGeneveBindReq(payload)
			if !ok || gotTok != tok {
				t.Errorf("bad BindReq token: %q, %v", gotTok, ok)
				return len(p), nil
			}
			// Drop the first BindReq to exercise retry.
			if reqCount.Add(1) == 1 {
				return len(p), nil
			}
			// Reply from an IPv4-mapped IPv6 UDPAddr to test unmapping!
			mappedFrom := &net.UDPAddr{IP: net.ParseIP("::ffff:127.0.0.1"), Port: 9000}
			chal := link.EncodeGeneveBindChallenge(vni, nonce)
			go binder.HandleControl(vni, mappedFrom, chal[link.GeneveHeaderLen:])
		case link.GeneveBindAnswer:
			gotNonce, gotTok, ok := link.DecodeGeneveBindAnswer(payload)
			if !ok || gotNonce != nonce || gotTok != tok {
				t.Errorf("bad BindAnswer: nonce=%x tok=%q ok=%v", gotNonce, gotTok, ok)
				return len(p), nil
			}
			// Drop the first BindAnswer to exercise BindAnswer retry.
			if ansCount.Add(1) == 1 {
				return len(p), nil
			}
			ack := link.EncodeGeneveBindAck(vni)
			go binder.HandleControl(vni, relayAddr, ack[link.GeneveHeaderLen:])
		}
		return len(p), nil
	}

	binder = NewBinder(writeTo, closedCh)

	// Test waitAck=true (target B mode).
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := binder.Bind(ctx, relayAddr, vni, tok, true); err != nil {
		t.Fatalf("Bind(waitAck=true): %v", err)
	}
	if reqCount.Load() < 2 {
		t.Errorf("reqCount = %d; want >= 2 (retry after drop)", reqCount.Load())
	}
	if ansCount.Load() < 2 {
		t.Errorf("ansCount = %d; want >= 2 (retry after drop)", ansCount.Load())
	}

	// Test waitAck=false (caller A pipelining mode).
	reqCount.Store(0)
	ansCount.Store(0)
	if err := binder.Bind(ctx, relayAddr, vni, tok, false); err != nil {
		t.Fatalf("Bind(waitAck=false): %v", err)
	}
	// Background retry should still drive ansCount to >= 2 and receive BindAck.
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for ansCount.Load() < 2 {
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("background BindAnswer retry did not fire: ansCount = %d", ansCount.Load())
		}
	}
}

func TestBinderBindCancelStopsBackgroundRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const vni = uint32(0x535353)
		const tok = "0123456789abcdef0123456789abcdef"
		relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9001}
		var nonce [link.GeneveNonceLen]byte
		for i := range nonce {
			nonce[i] = byte(i + 1)
		}

		var (
			binder   *Binder
			ansCount atomic.Int32
			closedCh = make(chan struct{})
		)
		defer close(closedCh)

		writeTo := func(p []byte, _ net.Addr) (int, error) {
			et, gotVNI, ok := link.ParseGeneveHeader(p)
			if !ok || et != link.GeneveProtoControl || gotVNI != vni {
				return len(p), nil
			}
			payload := p[link.GeneveHeaderLen:]
			switch payload[0] {
			case link.GeneveBindReq:
				chal := link.EncodeGeneveBindChallenge(vni, nonce)
				go binder.HandleControl(vni, relayAddr, chal[link.GeneveHeaderLen:])
			case link.GeneveBindAnswer:
				// Never send BindAck so only cancel() can stop retryAnswerBG.
				ansCount.Add(1)
			}
			return len(p), nil
		}

		binder = NewBinder(writeTo, closedCh)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		cancelBind, err := binder.BindCancel(ctx, relayAddr, vni, tok, false)
		if err != nil {
			t.Fatalf("BindCancel: %v", err)
		}
		if cancelBind == nil {
			t.Fatal("BindCancel returned nil cancel func on success")
		}
		cancelBind()
		// Calling cancelBind again must be idempotent.
		cancelBind()

		afterCancel := ansCount.Load()
		time.Sleep(180 * time.Millisecond)
		synctest.Wait()
		if got := ansCount.Load(); got != afterCancel {
			t.Fatalf("BindAnswer retries continued after cancelBind: before=%d after=%d", afterCancel, got)
		}
	})
}

func TestBinderWaitAckRefreshesChallengeAfterRejection(t *testing.T) {
	t.Parallel()
	const vni = uint32(0x646464)
	const tok = "0123456789abcdef0123456789abcdef"
	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9002}
	var nonce1, nonce2 [link.GeneveNonceLen]byte
	for i := range nonce1 {
		nonce1[i] = byte(i + 1)
		nonce2[i] = byte(i + 101)
	}

	var (
		binder   *Binder
		reqCount atomic.Int32
		closedCh = make(chan struct{})
	)
	defer close(closedCh)

	writeTo := func(p []byte, _ net.Addr) (int, error) {
		et, gotVNI, ok := link.ParseGeneveHeader(p)
		if !ok || et != link.GeneveProtoControl || gotVNI != vni {
			return len(p), nil
		}
		payload := p[link.GeneveHeaderLen:]
		switch payload[0] {
		case link.GeneveBindReq:
			n := reqCount.Add(1)
			nonce := nonce1
			if n >= 2 {
				nonce = nonce2
			}
			chal := link.EncodeGeneveBindChallenge(vni, nonce)
			go binder.HandleControl(vni, relayAddr, chal[link.GeneveHeaderLen:])
		case link.GeneveBindAnswer:
			gotNonce, gotTok, ok := link.DecodeGeneveBindAnswer(payload)
			if !ok || gotTok != tok {
				return len(p), nil
			}
			// Simulate R consuming and rejecting nonce1 (e.g. stale dataSeq
			// during roam), then accepting the refreshed nonce2.
			if gotNonce == nonce2 {
				ack := link.EncodeGeneveBindAck(vni)
				go binder.HandleControl(vni, relayAddr, ack[link.GeneveHeaderLen:])
			}
		}
		return len(p), nil
	}

	binder = NewBinder(writeTo, closedCh)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := binder.Bind(ctx, relayAddr, vni, tok, true); err != nil {
		t.Fatalf("Bind(waitAck=true) did not recover after rejected challenge: %v", err)
	}
	if got := reqCount.Load(); got < 2 {
		t.Fatalf("reqCount = %d; want >= 2 (Phase 2 must refresh BindReq)", got)
	}
}

func TestBinderUnbindEmitsValidControlDatagram(t *testing.T) {
	t.Parallel()
	const vni = uint32(0x789abc)
	const tok = "0123456789abcdef0123456789abcdef"
	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9123}

	var (
		mu  sync.Mutex
		got []byte
		dst net.Addr
	)
	closedCh := make(chan struct{})
	defer close(closedCh)
	b := NewBinder(func(p []byte, a net.Addr) (int, error) {
		mu.Lock()
		got = append([]byte(nil), p...)
		dst = a
		mu.Unlock()
		return len(p), nil
	}, closedCh)

	b.Unbind(relayAddr, vni, tok)

	mu.Lock()
	defer mu.Unlock()
	et, gotVNI, ok := link.ParseGeneveHeader(got)
	if !ok || et != link.GeneveProtoControl || gotVNI != vni {
		t.Fatalf("Unbind header = (%x, %x, %v)", et, gotVNI, ok)
	}
	gotTok, ok := link.DecodeGeneveUnbind(got[link.GeneveHeaderLen:])
	if !ok || gotTok != tok {
		t.Fatalf("DecodeGeneveUnbind = (%q, %v), want (%q, true)", gotTok, ok, tok)
	}
	if dst.String() != relayAddr.String() {
		t.Fatalf("Unbind dst = %v, want %v", dst, relayAddr)
	}
}

func TestPacketConnBufferMethodsAndNoQUICWarning(t *testing.T) {
	local := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5556}
	parentClosed := make(chan struct{})
	defer close(parentClosed)
	pc := NewPacketConn(
		func(p []byte, _ net.Addr) (int, error) { return len(p), nil },
		func() net.Addr { return local },
		parentClosed,
	)
	defer pc.Close()

	var (
		rc interface{ SetReadBuffer(int) error }  = pc
		wc interface{ SetWriteBuffer(int) error } = pc
	)
	if err := rc.SetReadBuffer(7 << 20); err != nil {
		t.Fatalf("SetReadBuffer: %v", err)
	}
	if err := wc.SetWriteBuffer(7 << 20); err != nil {
		t.Fatalf("SetWriteBuffer: %v", err)
	}

	var logBuf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	tr := &quic.Transport{Conn: pc}
	if err := tr.Close(); err != nil {
		t.Fatalf("quic.Transport.Close: %v", err)
	}
	if got := logBuf.String(); strings.Contains(got, "buffer") || strings.Contains(got, "UDPConn") {
		t.Fatalf("unexpected quic-go buffer warning logged: %q", got)
	}
}
