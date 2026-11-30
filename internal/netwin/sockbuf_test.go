package netwin

import (
	"net"
	"testing"
	"time"
)

// fakeUDPConn is a net.PacketConn with the *net.UDPConn buffer setters, used to
// simulate a kernel cap. cap <= 0 rejects every size.
type fakeUDPConn struct {
	cap        int
	rcv, snd   int
	rcvCalls   int
	sndCalls   int
	rcvRejects int
	sndRejects int
}

func (f *fakeUDPConn) SetReadBuffer(n int) error {
	f.rcvCalls++
	if n <= f.cap {
		f.rcv = n
		return nil
	}
	f.rcvRejects++
	return &net.OpError{Op: "setsockopt", Err: errNoBufs}
}

func (f *fakeUDPConn) SetWriteBuffer(n int) error {
	f.sndCalls++
	if n <= f.cap {
		f.snd = n
		return nil
	}
	f.sndRejects++
	return &net.OpError{Op: "setsockopt", Err: errNoBufs}
}

func (f *fakeUDPConn) ReadFrom(p []byte) (int, net.Addr, error)  { return 0, nil, nil }
func (f *fakeUDPConn) WriteTo(p []byte, a net.Addr) (int, error) { return 0, nil }
func (f *fakeUDPConn) Close() error                              { return nil }
func (f *fakeUDPConn) LocalAddr() net.Addr                       { return &net.UDPAddr{} }
func (f *fakeUDPConn) SetDeadline(t time.Time) error             { return nil }
func (f *fakeUDPConn) SetReadDeadline(t time.Time) error         { return nil }
func (f *fakeUDPConn) SetWriteDeadline(t time.Time) error        { return nil }

// errNoBufs stands in for ENOBUFS: the kernel refusing a buffer above its cap.
type errNoBufsType struct{}

func (errNoBufsType) Error() string   { return "no buffer space available" }
func (errNoBufsType) Timeout() bool   { return false }
func (errNoBufsType) Temporary() bool { return false }

var errNoBufs = errNoBufsType{}

// A step-down succeeds at the largest size the simulated kernel accepts.
func TestTuneUDPBuffersStepsDown(t *testing.T) {
	f := &fakeUDPConn{cap: 2 << 20}
	rcv, snd := TuneUDPBuffers(f)
	if rcv != 2<<20 || snd != 2<<20 {
		t.Fatalf("TuneUDPBuffers = (%d, %d), want (%d, %d)", rcv, snd, 2<<20, 2<<20)
	}
	if f.rcvCalls != 3 || f.sndCalls != 3 {
		t.Errorf("calls = (rcv %d, snd %d), want (3, 3): 7/4 MiB rejected, 2 MiB accepted", f.rcvCalls, f.sndCalls)
	}
}

// A kernel that rejects every target yields (0, 0) and does not panic.
func TestTuneUDPBuffersAllRejected(t *testing.T) {
	f := &fakeUDPConn{cap: 0}
	rcv, snd := TuneUDPBuffers(f)
	if rcv != 0 || snd != 0 {
		t.Fatalf("TuneUDPBuffers = (%d, %d), want (0, 0)", rcv, snd)
	}
	if f.rcvCalls != len(udpBufferTargets) || f.sndCalls != len(udpBufferTargets) {
		t.Errorf("calls = (rcv %d, snd %d), want (%d, %d)", f.rcvCalls, f.sndCalls, len(udpBufferTargets), len(udpBufferTargets))
	}
}

// A net.PacketConn without the buffer setters is a clean no-op.
func TestTuneUDPBuffersNoSetters(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	// net.ListenPacket returns a *net.UDPConn, which DOES have the setters, so
	// wrap it to strip them and confirm the no-op path.
	rcv, snd := TuneUDPBuffers(plainPacketConn{pc})
	if rcv != 0 || snd != 0 {
		t.Fatalf("TuneUDPBuffers = (%d, %d), want (0, 0) for a conn without setters", rcv, snd)
	}
}

// plainPacketConn exposes only the net.PacketConn methods, hiding the *net.UDPConn
// buffer setters.
type plainPacketConn struct{ net.PacketConn }

// A real *net.UDPConn tunes without error on localhost.
func TestTuneUDPBuffersRealSocket(t *testing.T) {
	uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()
	rcv, snd := TuneUDPBuffers(uc)
	if rcv == 0 || snd == 0 {
		t.Errorf("TuneUDPBuffers = (%d, %d), want both > 0 on a real socket", rcv, snd)
	}
}
