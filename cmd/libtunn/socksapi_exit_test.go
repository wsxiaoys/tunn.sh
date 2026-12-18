package main

import (
	"context"
	"errors"
	"net"
	"testing"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/socks"
)

type stubExitSession struct{}

func (stubExitSession) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, errors.New("unused")
}

func (stubExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("unused")
}

func (stubExitSession) Close() error { return nil }

func TestSocksSetExit(t *testing.T) {
	// Unknown proxy address returns error JSON.
	if got := decodeReply(t, socksSetExit("127.0.0.1:1", "tokyo-vps")); got["error"] == nil {
		t.Fatalf("socksSetExit(unknown addr) = %v, want error", got)
	}

	_, hostKey := testKeyPEM(t)
	srv, err := socks.Start(socks.Config{
		Relay:  "127.0.0.1:2222",
		Nodes:  []socks.NodeEntry{{Name: "tokyo-vps", HostKey: hostKey}},
		Dialer: stubSocksDialer{},
		ExitDial: func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			if node.Name == "blocked" {
				return exit.DialResult{}, exit.ErrUDPBlocked
			}
			return exit.DialResult{
				Session:  stubExitSession{},
				PathKind: "direct-wan",
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("socks.Start: %v", err)
	}
	addr := srv.Addr()
	socksMu.Lock()
	socksServers[addr] = srv
	socksMu.Unlock()
	t.Cleanup(func() { socksStop(addr) })

	// Unknown node returns error.
	if got := decodeReply(t, socksSetExit(addr, "missing")); got["error"] == nil {
		t.Fatalf("socksSetExit(missing) = %v, want error", got)
	}

	// Selecting known node returns ok + node + status.
	got := decodeReply(t, socksSetExit(addr, "tokyo-vps"))
	if got["ok"] != true || got["node"] != "tokyo-vps" || got["status"] != "direct-wan" {
		t.Fatalf("socksSetExit(tokyo-vps) = %v, want ok:true node:tokyo-vps status:direct-wan", got)
	}

	// Clearing exit returns ok + empty node + idle status.
	got = decodeReply(t, socksSetExit(addr, ""))
	if got["ok"] != true || got["node"] != "" || got["status"] != "idle" {
		t.Fatalf("socksSetExit(clear) = %v, want ok:true node:'' status:idle", got)
	}
}

type stubSocksDialer struct{}

func (stubSocksDialer) Dial(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
	return nil, nil, errors.New("unused")
}
