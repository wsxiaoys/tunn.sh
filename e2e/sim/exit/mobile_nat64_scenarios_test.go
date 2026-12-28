package exitsim

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/exit"
)

// TestExitSimMobileSleepWakeAndMixedServerStorm wires exit.MixedServer (HTTP
// CONNECT + SOCKS5 TCP + SOCKS5 UDP) in front of sim.client and runs 4 rapid
// mobile sleep/wake cycles (ReclaimClientUDPSockets + client.Reset +
// dialer.ClearDegraded) concurrently with active proxy echo bursts, verifying
// clean post-wake convergence with zero deadlocks or leaked UDP sessions.
func TestExitSimMobileSleepWakeAndMixedServerStorm(t *testing.T) {
	t.Parallel()

	opts := defaultSimOptions(402)
	sim := newExitSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	// Local direct TCP echo server for MixedServer direct path.
	directEchoAddr := simutil.StartTCPEcho(t, "tcp", "127.0.0.1:0", "")

	mixed, err := exit.NewMixedServer(exit.MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: sim.client,
		DirectDial: func(dctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dctx, "tcp", directEchoAddr)
		},
		ResolveDirect: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{echoTargetIP}, nil
		},
		ListenDirectUDP: func() (net.PacketConn, error) {
			return simutil.NewEchoPacketConn(""), nil
		},
		Log: &sim.logBuf,
	})
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := mixed.Listen()
	if err != nil {
		t.Fatalf("mixed.Listen: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- mixed.Serve(ln) }()
	defer func() {
		_ = mixed.Close()
		<-serveDone
	}()
	proxyAddr := ln.Addr().String()

	httpEcho := func(target, msg string) error {
		got, code, err := simutil.HTTPConnectEcho(ctx, proxyAddr, target, msg)
		if err != nil {
			return err
		}
		if code != 200 {
			return fmt.Errorf("CONNECT %s status=%d", target, code)
		}
		if got != msg {
			return fmt.Errorf("CONNECT echo mismatch: got %q want %q", got, msg)
		}
		return nil
	}
	socks5TCPEcho := func(host string, port uint16, msg string) error {
		got, rep, err := simutil.SOCKS5TCPEcho(ctx, proxyAddr, host, port, msg)
		if err != nil {
			return err
		}
		if rep != 0x00 {
			return fmt.Errorf("SOCKS5 CONNECT rejected: rep=0x%02x", rep)
		}
		if got != msg {
			return fmt.Errorf("SOCKS5 TCP echo mismatch: got %q want %q", got, msg)
		}
		return nil
	}
	socks5UDPEcho := func(dstIP netip.Addr, dstPort uint16, msg string) error {
		got, err := simutil.SOCKS5UDPEcho(ctx, proxyAddr, dstIP, dstPort, msg)
		if err != nil {
			return err
		}
		if got != msg {
			return fmt.Errorf("SOCKS5 UDP echo mismatch: got %q want %q", got, msg)
		}
		return nil
	}

	if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("initial Select(exit-a): %v", err)
	}

	assertMixedConverges := func(stage string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		var httpErr, s5TCPErr, s5UDPErr error
		for {
			httpErr = httpEcho(fmt.Sprintf("%s:%d", echoTargetHost, echoTargetPort), "http-"+stage)
			if httpErr == nil {
				s5TCPErr = socks5TCPEcho(echoTargetHost, echoTargetPort, "s5tcp-"+stage)
			}
			if httpErr == nil && s5TCPErr == nil {
				s5UDPErr = socks5UDPEcho(echoTargetIP, echoTargetPort, "s5udp-"+stage)
			}
			if httpErr == nil && s5TCPErr == nil && s5UDPErr == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: MixedServer did not converge within 10s: http=%v s5tcp=%v s5udp=%v status=%q",
					stage, httpErr, s5TCPErr, s5UDPErr, sim.client.Status())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	assertMixedConverges("initial")

	const wakeCycles = 4
	for cycle := 1; cycle <= wakeCycles; cycle++ {
		// Launch concurrent HTTP CONNECT + SOCKS5 TCP + SOCKS5 UDP bursts racing
		// with mobile OS socket reclamation and Reset.
		var wg sync.WaitGroup
		for w := 0; w < 2; w++ {
			wg.Add(3)
			tag := fmt.Sprintf("c%d-w%d", cycle, w)
			go func() {
				defer wg.Done()
				_ = httpEcho(fmt.Sprintf("%s:%d", echoTargetHost, echoTargetPort), "storm-http-"+tag)
			}()
			go func() {
				defer wg.Done()
				_ = socks5TCPEcho(echoTargetHost, echoTargetPort, "storm-s5tcp-"+tag)
			}()
			go func() {
				defer wg.Done()
				_ = socks5UDPEcho(echoTargetIP, echoTargetPort, "storm-s5udp-"+tag)
			}()
		}

		// Brief stagger so in-flight dials/sessions are active when OS reclaims sockets.
		time.Sleep(25 * time.Millisecond)
		sim.ReclaimClientUDPSockets()
		sim.client.Reset()
		sim.dialer.ClearDegraded()

		wg.Wait()

		// Every post-wake cycle must converge cleanly to working HTTP CONNECT +
		// SOCKS5 TCP + SOCKS5 UDP.
		assertMixedConverges(fmt.Sprintf("post-wake-%d", cycle))
	}

	// Clean teardown must not deadlock and must reap all server-side UDP sessions.
	_ = mixed.Close()
	if err := sim.client.Close(); err != nil {
		t.Fatalf("client.Close: %v", err)
	}
	reapDeadline := time.Now().Add(7 * time.Second)
	for {
		if n := sim.exitA.Srv.ActiveUDPSessions(); n == 0 {
			break
		}
		if time.Now().After(reapDeadline) {
			t.Fatalf("ActiveUDPSessions() = %d after Close, want 0", sim.exitA.Srv.ActiveUDPSessions())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
