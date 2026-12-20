package main

import (
	"context"
	"net"
	"testing"
	"time"

	"tunn.sh/internal/device/bridge"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/x/link"
)

type noopDialSession struct{}

func (noopDialSession) Write([]byte) error { return nil }
func (noopDialSession) Probe()             {}
func (noopDialSession) Close() error       { return nil }

func TestLibtunnClientCanonicalKey(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	keyPEM, hostKey := testKeyPEM(t)

	base, err := libtunnClient("tunn.sh:22", keyPEM, hostKey)
	if err != nil {
		t.Fatalf("libtunnClient(tunn.sh:22): %v", err)
	}
	if base == nil {
		t.Fatal("libtunnClient returned nil client")
	}
	if got := base.Status().Relay; got != "tunn.sh:22" {
		t.Fatalf("base.Status().Relay = %q, want %q", got, "tunn.sh:22")
	}

	equivalent := []struct {
		name    string
		relay   string
		key     string
		hostKey string
	}{
		{name: "bare default host", relay: "tunn.sh", key: keyPEM, hostKey: hostKey},
		{name: "empty relay", relay: "", key: keyPEM, hostKey: hostKey},
		{name: "whitespace and uppercase", relay: " TUNN.SH ", key: keyPEM, hostKey: hostKey},
		{name: "mixed case with default port", relay: "Tunn.Sh:22", key: keyPEM, hostKey: hostKey},
		{name: "host key with whitespace and comment", relay: "tunn.sh", key: keyPEM, hostKey: "  " + hostKey + " relay-comment \n"},
		{name: "key PEM with surrounding whitespace", relay: "tunn.sh:22", key: "\n" + keyPEM + "\n", hostKey: hostKey},
	}
	for _, tc := range equivalent {
		got, err := libtunnClient(tc.relay, tc.key, tc.hostKey)
		if err != nil {
			t.Fatalf("libtunnClient(%s): %v", tc.name, err)
		}
		if got != base {
			t.Fatalf("libtunnClient(%s) returned new client %p, want identical %p", tc.name, got, base)
		}
	}

	// Non-default port must open a distinct client.
	altPort, err := libtunnClient("tunn.sh:2222", keyPEM, hostKey)
	if err != nil {
		t.Fatalf("libtunnClient(tunn.sh:2222): %v", err)
	}
	if altPort == base {
		t.Fatal("libtunnClient(tunn.sh:2222) returned the same client as tunn.sh:22, want a distinct client")
	}
	if got := altPort.Status().Relay; got != "tunn.sh:2222" {
		t.Fatalf("altPort.Status().Relay = %q, want %q", got, "tunn.sh:2222")
	}

	// Different host-key pin must open a distinct client.
	_, hostKey2 := testKeyPEM(t)
	altPin, err := libtunnClient("tunn.sh:2222", keyPEM, hostKey2)
	if err != nil {
		t.Fatalf("libtunnClient(alt hostKey): %v", err)
	}
	if altPin == altPort {
		t.Fatal("libtunnClient(alt hostKey) returned the same client, want a distinct client")
	}
}

func TestLibtunnClientSharedAcrossEntrypoints(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	origRoomInfo := roomInfoRunner
	origRoomWatch := roomWatchRunner
	origPing := pingRunner
	origDialStart := dialStartSession
	origDialTransport := dialRelayTransport
	t.Cleanup(func() {
		roomInfoRunner = origRoomInfo
		roomWatchRunner = origRoomWatch
		pingRunner = origPing
		dialStartSession = origDialStart
		dialRelayTransport = origDialTransport
	})

	keyPEM, hostKey := testKeyPEM(t)
	nodes := `[{"name":"laptop","host_key":"` + hostKey + `"}]`

	// 1. Start SOCKS proxy using bare default relay ("tunn.sh").
	startReply := decodeReply(t, socksStart("tunn.sh", "tunn", keyPEM, hostKey, nodes))
	addr, _ := startReply["addr"].(string)
	if addr == "" {
		t.Fatalf("socksStart reply = %v, want addr", startReply)
	}
	t.Cleanup(func() { socksStop(addr) })

	client := libtunnCurrentClient()
	if client == nil {
		t.Fatal("libtunnCurrentClient() = nil after socksStart")
	}

	// 2. roomInfo with explicit ":22" must reuse the same client and pool.
	var roomInfoCfg relayssh.RelayClientConfig
	roomInfoRunner = func(_ context.Context, cfg relayssh.RelayClientConfig) ([]byte, string, error) {
		roomInfoCfg = cfg
		return []byte(`{"room":"r1","self":"me","nodes":[]}`), hostKey, nil
	}
	infoReply := decodeReply(t, roomInfo("tunn.sh:22", "tunn", keyPEM, hostKey))
	if infoReply["error"] != nil {
		t.Fatalf("roomInfo reply = %v, want success", infoReply)
	}
	if libtunnCurrentClient() != client {
		t.Fatalf("roomInfo replaced client: got %p, want %p", libtunnCurrentClient(), client)
	}
	if roomInfoCfg.Relay != "tunn.sh:22" {
		t.Fatalf("roomInfo Relay = %q, want %q", roomInfoCfg.Relay, "tunn.sh:22")
	}
	if roomInfoCfg.Pool != client.RelayPool() {
		t.Fatal("roomInfo did not reuse the shared client's RelayPool")
	}

	// 3. roomWatchStart with uppercase/whitespace relay must reuse the same client.
	watchClientCh := make(chan *tnet.Client, 1)
	roomWatchRunner = func(ctx context.Context, c *tnet.Client, _ func([]byte)) error {
		watchClientCh <- c
		<-ctx.Done()
		return ctx.Err()
	}
	watchReply := decodeReply(t, roomWatchStart(" TUNN.SH:22 ", "tunn", keyPEM, hostKey, func(string) bool { return true }))
	watchID, _ := watchReply["id"].(string)
	if watchID == "" {
		t.Fatalf("roomWatchStart reply = %v, want id", watchReply)
	}
	select {
	case wc := <-watchClientCh:
		if wc != client {
			t.Fatalf("roomWatchStart used client %p, want %p", wc, client)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for roomWatchRunner")
	}
	roomWatchStop(watchID)
	if libtunnCurrentClient() != client {
		t.Fatalf("roomWatchStart replaced client: got %p, want %p", libtunnCurrentClient(), client)
	}

	// 4. pingNode with mixed-case bare host must reuse the same client.
	var pingCfg ping.PingConfig
	pingRunner = func(_ context.Context, cfg ping.PingConfig) (ping.PingResult, error) {
		pingCfg = cfg
		return ping.PingResult{Target: cfg.Target}, nil
	}
	pingReply := decodeReply(t, pingNode("Tunn.Sh", "laptop", "tunn", keyPEM, hostKey))
	if pingReply["error"] != nil {
		t.Fatalf("pingNode reply = %v, want success", pingReply)
	}
	if libtunnCurrentClient() != client {
		t.Fatalf("pingNode replaced client: got %p, want %p", libtunnCurrentClient(), client)
	}
	if pingCfg.Relay != "tunn.sh:22" {
		t.Fatalf("pingNode Relay = %q, want %q", pingCfg.Relay, "tunn.sh:22")
	}

	// 5. dialStart with empty relay must reuse the same client.
	var dialCfg bridge.Config
	var dialClient *tnet.Client
	dialRelayTransport = func(c *tnet.Client, target, port string) link.RelayTransport {
		dialClient = c
		return &stubRelayTransport{}
	}
	dialStartSession = func(cfg bridge.Config) (dialSession, error) {
		dialCfg = cfg
		return noopDialSession{}, nil
	}
	dialReply := decodeReply(t, dialStart("", "laptop.tunn", "22", "tunn", keyPEM, hostKey, "r1", nil, nil))
	if dialReply["error"] != nil {
		t.Fatalf("dialStart reply = %v, want success", dialReply)
	}
	if idFloat, ok := dialReply["id"].(float64); ok {
		dialStop(uint64(idFloat))
	}
	if libtunnCurrentClient() != client {
		t.Fatalf("dialStart replaced client: got %p, want %p", libtunnCurrentClient(), client)
	}
	if dialClient != client {
		t.Fatalf("dialStart passed client %p to dialRelayTransport, want %p", dialClient, client)
	}
	if dialCfg.Relay != "tunn.sh:22" {
		t.Fatalf("dialStart bridge.Config.Relay = %q, want %q", dialCfg.Relay, "tunn.sh:22")
	}

	// 6. The live SOCKS proxy started in step 1 must still be alive and usable
	// after roomInfo/roomWatchStart/pingNode/dialStart (its parent client was
	// never closed or replaced).
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("SOCKS proxy at %s died after cross-entrypoint calls: %v", addr, err)
	}
	_ = conn.Close()
	if got := decodeReply(t, socksUpdateNodes(addr, nodes)); got["ok"] != true {
		t.Fatalf("socksUpdateNodes after cross-entrypoint calls = %v, want ok", got)
	}
}
