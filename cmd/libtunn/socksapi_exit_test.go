package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link/dial"
)

type stubExitSession struct{}

func (stubExitSession) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, errors.New("unused")
}

func (stubExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("unused")
}

func (stubExitSession) Close() error { return nil }

// Not parallel: shares process-global libtunnClient/socksProxies singletons.
func TestSocksSetExit(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	// Unknown proxy address returns error JSON.
	if got := decodeReply(t, socksSetExit("127.0.0.1:1", "tokyo-vps")); got["error"] == nil {
		t.Fatalf("socksSetExit(unknown addr) = %v, want error", got)
	}

	keyPEM, hostKey := testKeyPEM(t)
	nodes := `[{"name":"tokyo-vps","host_key":"` + hostKey + `"}]`
	start := decodeReply(t, socksStart("127.0.0.1:2222", keyPEM, hostKey, nodes))
	addr, _ := start["addr"].(string)
	if addr == "" {
		t.Fatalf("socksStart reply = %v, want addr", start)
	}
	t.Cleanup(func() { socksStop(addr) })

	// Unknown node returns error.
	if got := decodeReply(t, socksSetExit(addr, "missing")); got["error"] == nil {
		t.Fatalf("socksSetExit(missing) = %v, want error", got)
	}

	// Clearing exit returns ok + empty node + idle status.
	got := decodeReply(t, socksSetExit(addr, ""))
	if got["ok"] != true || got["node"] != "" || got["status"] != "idle" {
		t.Fatalf("socksSetExit(clear) = %v, want ok:true node:'' status:idle", got)
	}
}

// Not parallel: shares process-global libtunnClient/socksProxies singletons.
func TestSocksSetExitRoute(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	// Unknown proxy address returns error JSON.
	if got := decodeReply(t, socksSetExitRoute("127.0.0.1:1", "bypass:86")); got["error"] == nil {
		t.Fatalf("socksSetExitRoute(unknown addr) = %v, want error", got)
	}

	keyPEM, hostKey := testKeyPEM(t)
	nodes := `[{"name":"tokyo-vps","host_key":"` + hostKey + `"}]`
	start := decodeReply(t, socksStart("127.0.0.1:2222", keyPEM, hostKey, nodes))
	addr, _ := start["addr"].(string)
	if addr == "" {
		t.Fatalf("socksStart reply = %v, want addr", start)
	}
	t.Cleanup(func() { socksStop(addr) })

	// Valid policies return ok + canonical route.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"bypass:86", "bypass:86"},
		{"bypass:0x56", "bypass:86"},
		{"only:86", "only:86"},
		{"all", ""},
		{"", ""},
	} {
		got := decodeReply(t, socksSetExitRoute(addr, tc.raw))
		if got["ok"] != true || got["route"] != tc.want {
			t.Fatalf("socksSetExitRoute(%q) = %v, want ok:true route:%q", tc.raw, got, tc.want)
		}
	}

	// Invalid policy returns error JSON.
	if got := decodeReply(t, socksSetExitRoute(addr, "invalid:policy")); got["error"] == nil {
		t.Fatalf("socksSetExitRoute(invalid) = %v, want error", got)
	}
}

func TestSocksStartWiresDebugLog(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	dir := t.TempDir()
	t.Cleanup(func() {
		_ = appDebugLog.configure("", false)
		dial.SetDebug(false)
	})
	if err := appDebugLog.configure(dir, true); err != nil {
		t.Fatalf("appDebugLog.configure: %v", err)
	}

	keyPEM, hostKey := testKeyPEM(t)
	reply := decodeReply(t, socksStart("127.0.0.1:2222", keyPEM, hostKey, "[]"))
	addr, _ := reply["addr"].(string)
	if addr == "" {
		t.Fatalf("socksStart reply = %v, want addr", reply)
	}
	t.Cleanup(func() { socksStop(addr) })

	// Send an invalid SOCKS5 greeting so socks.Server logs a handshake diagnostic.
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("net.DialTimeout(%s): %v", addr, err)
	}
	_, _ = conn.Write([]byte{0x04, 0x01, 0x00})
	_ = conn.Close()

	logPath := filepath.Join(dir, "debug.log")
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		b, readErr := os.ReadFile(logPath)
		if readErr == nil && strings.Contains(string(b), "[socks]") && strings.Contains(string(b), "socks: handshake") {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("debug.log did not receive socks diagnostics; got:\n%s", string(b))
		}
	}
}
