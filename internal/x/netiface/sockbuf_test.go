package netiface

import (
	"net"
	"syscall"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// A buffer already at or above every target is left untouched: the setter must
// never be called to shrink it, and the reported size is the effective one.
func TestTuneDirectionGrowOnly(t *testing.T) {
	t.Parallel()
	// Read clearly above the top target once the platform's readback factor is
	// applied (Linux doubles the raw value, so the extra factor covers both).
	raw := (16 << 20) * readbackFactor
	sets := 0
	got := tuneDirection(
		func() (int, error) { return raw, nil },
		func(size int, force bool) error { sets++; return nil },
	)
	if sets != 0 {
		t.Errorf("setter called %d times, want 0: an already-larger buffer must not be shrunk", sets)
	}
	if want := raw / readbackFactor; got != want {
		t.Errorf("tuneDirection = %d, want %d (the untouched effective size)", got, want)
	}
}

// The privileged variant is attempted only at the top target, and a rejected
// FORCE still lets the unforced step-down claim the highest accepted target.
func TestTuneDirectionForceOnlyAtTopTarget(t *testing.T) {
	t.Parallel()
	const cap = 2 << 20
	forces, unforced := 0, 0
	got := tuneDirection(
		func() (int, error) { return 0, nil }, // no readable current size -> pure step-down
		func(size int, force bool) error {
			if force {
				forces++
				return syscall.EPERM // unprivileged FORCE, rejected before the fallback
			}
			unforced++
			if size > cap {
				return errNoBufs
			}
			return nil
		},
	)
	if got != cap {
		t.Errorf("tuneDirection = %d, want %d: step-down claims the highest accepted target", got, cap)
	}
	if forces != 1 {
		t.Errorf("FORCE attempted %d times, want 1 (only at the top target)", forces)
	}
}

// When the kernel silently clamps setsockopt to a lower cap (as Linux does with
// net.core.rmem_max), tuneDirection reads back the actual granted size via get
// and returns it divided by readbackFactor instead of blindly returning the
// requested target.
func TestTuneDirectionReadsBackClampedSize(t *testing.T) {
	t.Parallel()
	const clampedEffective = 212992
	curRaw := 106496 * readbackFactor
	got := tuneDirection(
		func() (int, error) { return curRaw, nil },
		func(size int, force bool) error {
			// Simulate Linux silently clamping the 7 MiB request to rmem_max.
			curRaw = clampedEffective * readbackFactor
			return nil
		},
	)
	if got != clampedEffective {
		t.Errorf("tuneDirection = %d, want %d (readback clamped size)", got, clampedEffective)
	}
}

// On a real socket the buffer seen by the kernel never shrinks: SO_RCVBUF and
// SO_SNDBUF after TuneUDPBuffers are >= their pre-call values.
func TestTuneUDPBuffersRealSocketGrowOnly(t *testing.T) {
	t.Parallel()
	uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()
	preRcv, preSnd := rawSockBufs(t, uc)
	TuneUDPBuffers(uc)
	postRcv, postSnd := rawSockBufs(t, uc)
	if postRcv < preRcv {
		t.Errorf("SO_RCVBUF shrank: %d -> %d", preRcv, postRcv)
	}
	if postSnd < preSnd {
		t.Errorf("SO_SNDBUF shrank: %d -> %d", preSnd, postSnd)
	}
}

// rawSockBufs reads the socket's current SO_RCVBUF/SO_SNDBUF straight from the
// kernel, in the kernel's own units, so a test can compare a buffer before and
// after TuneUDPBuffers.
func rawSockBufs(t *testing.T, conn syscall.Conn) (rcv, snd int) {
	t.Helper()
	rc, err := conn.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}
	var readErr error
	if err := rc.Control(func(fd uintptr) {
		rcv, snd, readErr = getRawSockBufs(fd)
	}); err != nil {
		t.Fatalf("Control: %v", err)
	}
	if readErr != nil {
		t.Fatalf("getsockopt: %v", readErr)
	}
	return rcv, snd
}
