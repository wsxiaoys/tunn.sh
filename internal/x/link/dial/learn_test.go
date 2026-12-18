package dial

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

// TestWanDirectUsable pins the session-race WAN gate (learnPeer's p.wan,
// computed by wanDirectUsable): a symmetric caller may attempt direct-wan when
// the node is a cone NAT (it advertises an srflx candidate), and stays skipped
// for a symmetric node (no node srflx), a caller that has no srflx without being
// symmetric (STUN off/failed), and a node that advertised no candidates.
func TestWanDirectUsable(t *testing.T) {
	t.Parallel()
	srflx := proto.Candidate{Type: "srflx", Host: "198.51.100.7", Port: 40000}
	host := proto.Candidate{Type: "host", Host: "10.0.0.9", Port: 40000}
	mySrflx := &proto.Candidate{Type: "srflx", Host: "203.0.113.5", Port: 5000}

	cases := []struct {
		name      string
		nodeCands []proto.Candidate
		srflx     *proto.Candidate
		symmetric bool
		want      bool
	}{
		{"cone caller, cone node", []proto.Candidate{host, srflx}, mySrflx, false, true},
		{"symmetric caller, cone node", []proto.Candidate{srflx}, nil, true, true},
		{"symmetric caller, host-only node (node symmetric)", []proto.Candidate{host}, nil, true, false},
		{"cone caller, host-only node", []proto.Candidate{host}, mySrflx, false, false},
		{"no-srflx caller, cone node (STUN off/failed)", []proto.Candidate{srflx}, nil, false, false},
		{"no node candidates (old node)", nil, mySrflx, false, false},
		{"no node candidates, symmetric caller", nil, nil, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := wanDirectUsable(tc.nodeCands, tc.srflx, tc.symmetric); got != tc.want {
				t.Fatalf("wanDirectUsable(%v, %v, sym=%v) = %v, want %v",
					tc.nodeCands, tc.srflx, tc.symmetric, got, tc.want)
			}
		})
	}
}

// TestRunPipesRelayWhenUDPInitFails verifies that when local UDP socket
// initialization fails, runner.run still pipes the winning relay connection
// instead of discarding it and returning nil immediately.
func TestRunPipesRelayWhenUDPInitFails(t *testing.T) {
	t.Parallel()
	tr := &fakeRelayTransport{relayBanner: true}
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := Run(ctx, Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		CacheDir:       t.TempDir(),
		StunPrimary:    "off",
		Stdin:          strings.NewReader("hello-over-relay\n"),
		Stdout:         &out,
		Log:            io.Discard,
		RelayTransport: tr,
		newSocket: func() (net.PacketConn, error) {
			return nil, errors.New("udp unavailable")
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "SSH-2.0-fake") || !strings.Contains(out.String(), "hello-over-relay\n") {
		t.Fatalf("stdout = %q, want relay banner and echoed payload", out.String())
	}
	if tr.relayDialed.Load() == 0 {
		t.Fatal("expected relay transport to be dialed when UDP init fails")
	}
}
