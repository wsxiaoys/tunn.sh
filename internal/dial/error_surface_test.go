package dial

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

// errSurfaceTransport is a scripted RelayTransport for the dial error-surface
// tests: its punch Exchange fails with punchErr and it counts DialRelay calls
// (returning dialErr, or relay when that is nil), so a test can prove a
// definitive refusal never reaches the relay fallback while a transport failure
// still does.
type errSurfaceTransport struct {
	punchErr error
	dialErr  error
	relay    duplex
	dials    atomic.Int32
}

func (t *errSurfaceTransport) StartPunch(context.Context) (RelayPunch, error) {
	return &errSurfacePunch{t: t}, nil
}

func (t *errSurfaceTransport) DialRelay(context.Context) (duplex, error) {
	t.dials.Add(1)
	if t.dialErr != nil {
		return nil, t.dialErr
	}
	if t.relay == nil {
		return nil, errors.New("no relay")
	}
	return t.relay, nil
}

func (t *errSurfaceTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{}, errors.New("no peer relay")
}

type errSurfacePunch struct{ t *errSurfaceTransport }

func (p *errSurfacePunch) Exchange(proto.PunchReq) (proto.PunchResp, error) {
	return proto.PunchResp{}, p.t.punchErr
}

func (p *errSurfacePunch) Close() error { return nil }

// eofDuplex is a duplex that reads EOF at once and discards writes, so a fake
// relay winner lets Run's pipe complete with no bytes.
type eofDuplex struct{}

func (eofDuplex) Read([]byte) (int, error)    { return 0, io.EOF }
func (eofDuplex) Write(b []byte) (int, error) { return len(b), nil }
func (eofDuplex) Close() error                { return nil }
func (eofDuplex) CloseWrite() error           { return nil }

// errSurfaceConfig drives a real Run against the scripted transport with STUN
// and both on-disk caches disabled, over a loopback UDP socket.
func errSurfaceConfig(t *testing.T, tr RelayTransport) Config {
	t.Helper()
	dir := t.TempDir()
	return Config{
		Relay: "relay", Target: "gpu2.tunn", Port: "22",
		StunPrimary: "off", StunSecondary: "off",
		NATCachePath:  filepath.Join(dir, "nat.json"),
		PeerCachePath: filepath.Join(dir, "peers.json"),
		Stdin:         strings.NewReader(""), Stdout: io.Discard, Log: io.Discard,
		HeadStart: 20 * time.Millisecond, WanWindow: 50 * time.Millisecond,
		ColdStartBackoff: []time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
		RelayTransport:   tr,
		newSocket: func() (net.PacketConn, error) {
			return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		},
	}
}

// TestDefinitiveRefusal pins which punch errors short-circuit the dial and which
// still fall back to the relay. Classification is driven by structured
// proto.ErrCode* values rather than English message matching.
func TestDefinitiveRefusal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"not_found", proto.NewSignalError(proto.ErrCodeNotFound, `tunn.sh: unknown node "gpu2" (did you mean "gpu-2"?)`), true},
		{"offline", proto.NewSignalError(proto.ErrCodeOffline, `tunn.sh: gpu is offline`), true},
		{"denied", proto.NewSignalError(proto.ErrCodeDenied, `tunn.sh: permission denied`), true},
		{"no_room", proto.NewSignalError(proto.ErrCodeNoRoom, `tunn.sh: permission denied (this key is not in a room)`), true},
		{"device_only", proto.NewSignalError(proto.ErrCodeDeviceOnly, `tunn.sh: this key is browser device mac; it only works in the web app`), true},
		{"bad_target", proto.NewSignalError(proto.ErrCodeBadTarget, `tunn.sh: unknown target`), true},
		// Not refusals: an old node without punch, no peer relay, a flaky
		// transport, a canceled dial, or an unstructured plain string error.
		{"unsupported", proto.NewSignalError(proto.ErrCodeUnsupported, `tunn.sh: unsupported: the node's tunn client is too old for punch streams; update it`), false},
		{"no_relay", proto.NewSignalError(proto.ErrCodeNoRelay, `no peer relay available`), false},
		{"unstructured_english_offline", errors.New(`tunn.sh: gpu is offline`), false},
		{"timeout", errors.New(`ssh: connect to host relay port 22: connection timed out`), false},
		{"exit_255", errors.New(`exit status 255`), false},
		{"canceled", context.Canceled, false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := definitiveRefusal(tc.err); got != tc.want {
			t.Errorf("definitiveRefusal(%s: %v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// TestRunShortCircuitsDefinitivePunchRefusal proves a refusal from the punch is
// returned verbatim and never spends a second relay dial: the exact server
// message reaches the caller and DialRelay is never called.
func TestRunShortCircuitsDefinitivePunchRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code string
		msg  string
	}{
		{proto.ErrCodeNotFound, `tunn.sh: no node "gpu2"; did you mean "gpu-2"?`},
		{proto.ErrCodeOffline, `tunn.sh: gpu is offline`},
		{proto.ErrCodeDenied, `tunn.sh: permission denied`},
	} {
		t.Run(tc.code, func(t *testing.T) {
			t.Parallel()
			tr := &errSurfaceTransport{punchErr: proto.NewSignalError(tc.code, tc.msg)}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := Run(ctx, errSurfaceConfig(t, tr))
			if err == nil {
				t.Fatalf("Run returned nil; want the refusal %q", tc.msg)
			}
			if err.Error() != tc.msg {
				t.Fatalf("Run error = %q, want %q", err.Error(), tc.msg)
			}
			if n := tr.dials.Load(); n != 0 {
				t.Fatalf("DialRelay called %d time(s); a definitive refusal must not dial the relay", n)
			}
		})
	}
}

// TestRunFallsBackToRelayOnTransportPunchError proves the refusal short-circuit
// is not over-broad: a punch that failed for a transport/compatibility reason
// (an old server without punch) still falls back to the relay.
func TestRunFallsBackToRelayOnTransportPunchError(t *testing.T) {
	t.Parallel()
	tr := &errSurfaceTransport{
		punchErr: proto.NewSignalError(proto.ErrCodeUnsupported, `tunn.sh: unsupported: the node's tunn client is too old for punch streams; update it`),
		relay:    eofDuplex{},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Run(ctx, errSurfaceConfig(t, tr)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n := tr.dials.Load(); n != 1 {
		t.Fatalf("DialRelay called %d time(s); a transport punch failure must fall back to the relay", n)
	}
}

// TestRaceSurfacesRelayError proves the race reports the relay's own error when
// no candidate answered, instead of the generic "no path" line.
func TestRaceSurfacesRelayError(t *testing.T) {
	t.Parallel()
	msg := `tunn.sh: unknown node "gpu2" (did you mean "gpu-2"?)`
	tr := &errSurfaceTransport{
		punchErr: errors.New("ssh: dial tcp: i/o timeout"),
		dialErr:  errors.New(msg),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := Run(ctx, errSurfaceConfig(t, tr))
	if err == nil {
		t.Fatal("Run returned nil; want the relay's error")
	}
	if err.Error() != msg {
		t.Fatalf("Run error = %q, want the relay's own message %q", err.Error(), msg)
	}
	if n := tr.dials.Load(); n != 1 {
		t.Fatalf("DialRelay called %d time(s), want 1", n)
	}
}

// TestRaceGenericNoPathOnBareRelayEOF proves a relay failure that says nothing
// (a bare io.EOF) still yields the generic "no path" line rather than an empty
// or useless message.
func TestRaceGenericNoPathOnBareRelayEOF(t *testing.T) {
	t.Parallel()
	tr := &errSurfaceTransport{
		punchErr: errors.New("ssh: dial tcp: i/o timeout"),
		dialErr:  io.EOF,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := Run(ctx, errSurfaceConfig(t, tr))
	if err == nil {
		t.Fatal("Run returned nil; want a no-path error")
	}
	if !strings.Contains(err.Error(), "no path to gpu2.tunn") {
		t.Fatalf("Run error = %q, want the generic no-path line", err.Error())
	}
}

// TestRunSurfacesOfflineDuration proves an offline refusal carrying a last-seen
// duration from the punch reaches the caller's error line verbatim without
// falling back to the relay.
func TestRunSurfacesOfflineDuration(t *testing.T) {
	t.Parallel()
	msg := `tunn.sh: gpu.tunn: node is offline for 10m`
	tr := &errSurfaceTransport{punchErr: proto.NewSignalError(proto.ErrCodeOffline, msg)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := Run(ctx, errSurfaceConfig(t, tr))
	if err == nil {
		t.Fatalf("Run returned nil; want %q", msg)
	}
	if !strings.Contains(err.Error(), "offline for 10m") {
		t.Fatalf("Run error = %q, want substring %q", err.Error(), "offline for 10m")
	}
	if err.Error() != msg {
		t.Fatalf("Run error = %q, want %q", err.Error(), msg)
	}
	if n := tr.dials.Load(); n != 0 {
		t.Fatalf("DialRelay called %d time(s); a definitive offline refusal must not dial the relay", n)
	}
}
