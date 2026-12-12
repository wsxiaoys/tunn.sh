package node

import (
	"net"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

const (
	relayTestTimeout = 10 * time.Second
	relayCancelWait  = 5 * time.Second
)

// A winning Geneve bind cancels losing candidates promptly: a blackholed
// candidate does not stall bindRelay until BindLifetimeMs once a live relay
// candidate answers BindAck.
func TestBindRelayCancelsStalledLoserOnWin(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	b := newInnerServer(hostKey(t), "")
	dlB := startDirect2(t, b, StunConfig{Primary: "off"})

	const vni = uint32(0x556677)
	if _, ok := dlR.relays.install(vni, "cancelA", "cancelB", nil, nil, 0, 0); !ok {
		t.Fatal("install relay slot")
	}

	// Blackhole UDP port: never responds to BindReq.
	bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh.Close() })

	ctrl := proto.RelayControl{
		Role:           "target",
		VNI:            vni,
		Token:          "cancelB",
		PunchToken:     "cancelPunch",
		BindLifetimeMs: 15000,
		RelayCands: []proto.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port},
			{Type: "host", Host: "127.0.0.1", Port: dlR.port},
		},
	}

	done := make(chan struct{})
	go func() {
		dlB.bindRelay(ctrl)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(relayCancelWait):
		t.Fatal("bindRelay did not return promptly after live candidate bound")
	}
}

// Closing the direct link aborts an in-flight bindRelay promptly instead of
// leaving it blocked until BindLifetimeMs.
func TestBindRelayShutdownAbortsInFlight(t *testing.T) {
	t.Parallel()
	b := newInnerServer(hostKey(t), "")
	dlB := startDirect2(t, b, StunConfig{Primary: "off"})

	bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh.Close() })

	ctrl := proto.RelayControl{
		Role:           "target",
		VNI:            0x778899,
		Token:          "shutTok",
		PunchToken:     "shutPunch",
		BindLifetimeMs: 15000,
		RelayCands:     []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port}},
	}
	done := make(chan struct{})
	go func() {
		dlB.bindRelay(ctrl)
		close(done)
	}()

	time.Sleep(25 * time.Millisecond)
	_ = dlB.Close()
	select {
	case <-done:
	case <-time.After(relayCancelWait):
		t.Fatal("bindRelay did not abort on shutdown promptly")
	}
}
