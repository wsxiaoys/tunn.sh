package main

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
)

// Not parallel: mutates process-global libtunnClient singleton.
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
	origSSHDial := sshDialTransport
	origSSHTransport := sshRelayTransport
	t.Cleanup(func() {
		roomInfoRunner = origRoomInfo
		roomWatchRunner = origRoomWatch
		pingRunner = origPing
		sshDialTransport = origSSHDial
		sshRelayTransport = origSSHTransport
	})

	keyPEM, hostKey := testKeyPEM(t)
	nodes := `[{"name":"laptop","host_key":"` + hostKey + `"}]`

	// 1. Start SOCKS proxy using bare default relay ("tunn.sh").
	startReply := decodeReply(t, socksStart("tunn.sh", keyPEM, hostKey, nodes))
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
	infoReply := decodeReply(t, roomInfo("tunn.sh:22", keyPEM, hostKey))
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
	watchReply := decodeReply(t, roomWatchStart(" TUNN.SH:22 ", keyPEM, hostKey, func(string) bool { return true }))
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
	pingReply := decodeReply(t, pingNode("Tunn.Sh", "laptop", keyPEM, hostKey))
	if pingReply["error"] != nil {
		t.Fatalf("pingNode reply = %v, want success", pingReply)
	}
	if libtunnCurrentClient() != client {
		t.Fatalf("pingNode replaced client: got %p, want %p", libtunnCurrentClient(), client)
	}
	if pingCfg.Relay != "tunn.sh:22" {
		t.Fatalf("pingNode Relay = %q, want %q", pingCfg.Relay, "tunn.sh:22")
	}

	// 5. sshConnect with empty relay must reuse the same client.
	dialCfgCh := make(chan dial.Config, 1)
	sshClientCh := make(chan *tnet.Client, 1)
	sshRelayTransport = func(c *tnet.Client, target, port string) link.RelayTransport {
		select {
		case sshClientCh <- c:
		default:
		}
		return &stubRelayTransport{}
	}
	sshDialTransport = func(ctx context.Context, cfg dial.Config) (net.Conn, error) {
		select {
		case dialCfgCh <- cfg:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	sshReq := jsonString(sshConnectRequest{
		Mode:         sshModeProbe,
		Relay:        "",
		Target:       "laptop.tunn",
		Port:         "22",
		KeySpec:      keyPEM,
		RelayHostKey: hostKey,
		Room:         "r1",
	})
	dialReply := decodeReply(t, sshConnect(sshReq, nil, nil))
	if dialReply["error"] != nil {
		t.Fatalf("sshConnect reply = %v, want success", dialReply)
	}
	if idFloat, ok := dialReply["id"].(float64); ok {
		defer sshClose(uint64(idFloat))
	}
	select {
	case gotClient := <-sshClientCh:
		if gotClient != client {
			t.Fatalf("sshConnect passed client %p to sshRelayTransport, want %p", gotClient, client)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sshConnect did not invoke sshRelayTransport")
	}
	select {
	case gotCfg := <-dialCfgCh:
		if gotCfg.Relay != "tunn.sh:22" {
			t.Fatalf("sshConnect dial.Config.Relay = %q, want %q", gotCfg.Relay, "tunn.sh:22")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sshConnect did not invoke sshDialTransport")
	}
	if libtunnCurrentClient() != client {
		t.Fatalf("sshConnect replaced client: got %p, want %p", libtunnCurrentClient(), client)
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

func TestNormalizeRelayIPv6(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"", "tunn.sh:22"},
		{"tunn.sh", "tunn.sh:22"},
		{" TUNN.SH:22 ", "tunn.sh:22"},
		{"tunn.sh:2222", "tunn.sh:2222"},
		{"[::1]", "[::1]:22"},
		{" [::1] ", "[::1]:22"},
		{"[::1]:22", "[::1]:22"},
		{"::1", "[::1]:22"},
		{"[2001:DB8::1]", "[2001:db8::1]:22"},
		{"[2001:db8::1]:2222", "[2001:db8::1]:2222"},
	}
	for _, tc := range cases {
		if got := normalizeRelay(tc.in); got != tc.want {
			t.Errorf("normalizeRelay(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if a, b := normalizeRelay("[::1]"), normalizeRelay("[::1]:22"); a != b {
		t.Fatalf("normalizeRelay([::1]) = %q != normalizeRelay([::1]:22) = %q", a, b)
	}
}

func TestLibtunnClientReplacementEvictsOwnedSocks(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	keyPEM1, hostKey1 := testKeyPEM(t)
	keyPEM2, hostKey2 := testKeyPEM(t)
	nodes := `[{"name":"laptop","host_key":"` + hostKey1 + `"}]`

	// Start a proxy under identity A.
	start1 := decodeReply(t, socksStart("tunn.sh", keyPEM1, hostKey1, nodes))
	oldAddr, _ := start1["addr"].(string)
	if oldAddr == "" {
		t.Fatalf("socksStart(A) reply = %v, want addr", start1)
	}
	t.Cleanup(func() { socksStop(oldAddr) })

	// Repeated libtunnClient calls with the SAME canonical identity keep the proxy alive.
	oldProxy := lookupSocks(oldAddr)
	if oldProxy == nil {
		t.Fatalf("lookupSocks(%q) = nil after socksStart(A)", oldAddr)
	}
	clientA := libtunnCurrentClient()
	sameClient, err := libtunnClient(" TUNN.SH:22 ", keyPEM1, " "+hostKey1+"\n")
	if err != nil {
		t.Fatalf("libtunnClient(same A): %v", err)
	}
	if sameClient != clientA {
		t.Fatalf("libtunnClient(same A) replaced client: got %p, want %p", sameClient, clientA)
	}
	if lookupSocks(oldAddr) != oldProxy {
		t.Fatalf("lookupSocks(%q) changed after same-identity libtunnClient", oldAddr)
	}
	if got := decodeReply(t, socksUpdateNodes(oldAddr, nodes)); got["ok"] != true {
		t.Fatalf("socksUpdateNodes after same-identity libtunnClient = %v, want ok", got)
	}

	// Switch identity to A' (different signer and host key pin).
	clientB, err := libtunnClient("tunn.sh:22", keyPEM2, hostKey2)
	if err != nil {
		t.Fatalf("libtunnClient(A'): %v", err)
	}
	if clientB == clientA {
		t.Fatal("libtunnClient(A') returned same client as A")
	}

	// Old proxy must be evicted from the registry, not left as a zombie.
	if got := lookupSocks(oldAddr); got != nil {
		t.Fatalf("lookupSocks(%q) = %v after client replacement, want nil", oldAddr, got)
	}
	if got := decodeReply(t, socksUpdateNodes(oldAddr, "[]")); got["error"] == nil {
		t.Fatalf("socksUpdateNodes(%q) after client replacement = %v, want error", oldAddr, got)
	}
	if got := decodeReply(t, socksReset(oldAddr)); got["error"] == nil {
		t.Fatalf("socksReset(%q) after client replacement = %v, want error", oldAddr, got)
	}

	// A fresh socksStart under A' returns a new working proxy.
	start2 := decodeReply(t, socksStart("tunn.sh:22", keyPEM2, hostKey2, nodes))
	newAddr, _ := start2["addr"].(string)
	if newAddr == "" {
		t.Fatalf("socksStart(A') reply = %v, want addr", start2)
	}
	t.Cleanup(func() { socksStop(newAddr) })
	newProxy := lookupSocks(newAddr)
	if newProxy == nil || newProxy == oldProxy {
		t.Fatalf("lookupSocks(%q) = %p, want non-nil distinct from %p", newAddr, newProxy, oldProxy)
	}
	conn, err := net.DialTimeout("tcp", newAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial fresh proxy %s: %v", newAddr, err)
	}
	_ = conn.Close()
	if got := decodeReply(t, socksUpdateNodes(newAddr, nodes)); got["ok"] != true {
		t.Fatalf("socksUpdateNodes(newAddr) = %v, want ok", got)
	}

	// resetLibtunnClient must also evict owned proxies.
	resetLibtunnClient()
	if got := lookupSocks(newAddr); got != nil {
		t.Fatalf("lookupSocks(%q) = %v after resetLibtunnClient, want nil", newAddr, got)
	}
	if got := decodeReply(t, socksUpdateNodes(newAddr, "[]")); got["error"] == nil {
		t.Fatalf("socksUpdateNodes(%q) after resetLibtunnClient = %v, want error", newAddr, got)
	}
}

func TestSocksStartRaceWithClientReplacementAndReset(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	keyPEM1, hostKey1 := testKeyPEM(t)
	keyPEM2, hostKey2 := testKeyPEM(t)
	nodes := `[{"name":"laptop","host_key":"` + hostKey1 + `"}]`

	type identity struct {
		relay   string
		keyPEM  string
		hostKey string
	}
	identities := []identity{
		{relay: "tunn.sh:22", keyPEM: keyPEM1, hostKey: hostKey1},
		{relay: "tunn.sh:2222", keyPEM: keyPEM2, hostKey: hostKey2},
	}

	var (
		seenMu    sync.Mutex
		seenAddrs = map[string]struct{}{}
	)
	recordAddr := func(addr string) {
		if addr == "" {
			return
		}
		seenMu.Lock()
		seenAddrs[addr] = struct{}{}
		seenMu.Unlock()
	}

	const iterations = 25
	var wg sync.WaitGroup

	// Concurrent socksStart callers alternating across identities.
	for worker := range 3 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				ident := identities[(id+i)%len(identities)]
				reply := decodeReply(t, socksStart(ident.relay, ident.keyPEM, ident.hostKey, nodes))
				if addr, ok := reply["addr"].(string); ok && addr != "" {
					recordAddr(addr)
				}
			}
		}(worker)
	}

	// Concurrent client replacement via libtunnClient with alternating identities.
	for worker := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				ident := identities[(id+i+1)%len(identities)]
				if _, err := libtunnClient(ident.relay, ident.keyPEM, ident.hostKey); err != nil {
					t.Errorf("libtunnClient: %v", err)
				}
			}
		}(worker)
	}

	// Concurrent resetLibtunnClient calls.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range iterations {
			resetLibtunnClient()
		}
	}()

	wg.Wait()

	// Every entry remaining in socksServers must be owned by the current client.
	cur := libtunnCurrentClient()
	socksMu.Lock()
	for addr, entry := range socksServers {
		if cur == nil || entry.owner != cur {
			t.Errorf("zombie socks entry %q: owner=%p, currentClient=%p", addr, entry.owner, cur)
		}
	}
	socksMu.Unlock()

	// Final reset must evict every remaining entry and invalidate all observed addrs.
	resetLibtunnClient()

	socksMu.Lock()
	remaining := len(socksServers)
	socksMu.Unlock()
	if remaining != 0 {
		t.Fatalf("socksServers has %d entries after final resetLibtunnClient, want 0", remaining)
	}

	for addr := range seenAddrs {
		if got := lookupSocks(addr); got != nil {
			t.Fatalf("lookupSocks(%q) = %v after final resetLibtunnClient, want nil", addr, got)
		}
		if got := decodeReply(t, socksUpdateNodes(addr, "[]")); got["error"] == nil {
			t.Fatalf("socksUpdateNodes(%q) after final resetLibtunnClient = %v, want error", addr, got)
		}
		socksStop(addr)
	}
}

type stubRelayTransport struct {
	link.RelayTransport
}

// Not parallel: mutates process-global libtunnClient singleton.
func TestLibtunnClientWithConfig(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	keyPEM, hostKey := testKeyPEM(t)
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(hostKey))
	if err != nil {
		t.Fatalf("ParseAuthorizedKey: %v", err)
	}
	wantPin := ssh.FingerprintSHA256(pub)

	c1, cfg1, err := libtunnClientWithConfig(" TUNN.SH ", keyPEM, "  "+hostKey+" comment\n")
	if err != nil {
		t.Fatalf("libtunnClientWithConfig(1): %v", err)
	}
	if c1 == nil {
		t.Fatal("libtunnClientWithConfig(1) returned nil client")
	}
	if cfg1.Relay != "tunn.sh:22" {
		t.Fatalf("cfg1.Relay = %q, want %q", cfg1.Relay, "tunn.sh:22")
	}
	if cfg1.User != "tunn" {
		t.Fatalf("cfg1.User = %q, want %q", cfg1.User, "tunn")
	}
	if cfg1.Signer == nil {
		t.Fatal("cfg1.Signer = nil, want parsed signer")
	}
	if cfg1.HostKey == nil {
		t.Fatal("cfg1.HostKey = nil, want fixed host key callback")
	}
	if cfg1.HostKeyPin != wantPin {
		t.Fatalf("cfg1.HostKeyPin = %q, want %q", cfg1.HostKeyPin, wantPin)
	}

	// Canonical equivalent reuses the same *tnet.Client and returns an equivalent config.
	c2, cfg2, err := libtunnClientWithConfig("tunn.sh:22", keyPEM, hostKey)
	if err != nil {
		t.Fatalf("libtunnClientWithConfig(2): %v", err)
	}
	if c2 != c1 {
		t.Fatalf("libtunnClientWithConfig(2) returned new client %p, want %p", c2, c1)
	}
	if cfg2.Relay != "tunn.sh:22" || cfg2.HostKeyPin != wantPin || cfg2.Signer == nil {
		t.Fatalf("cfg2 = %+v, want relay=tunn.sh:22 pin=%q non-nil signer", cfg2, wantPin)
	}

	// Invalid credentials fail without evicting the existing client.
	if _, _, err := libtunnClientWithConfig("tunn.sh:22", "bad-pem", hostKey); err == nil {
		t.Fatal("libtunnClientWithConfig(bad key) succeeded, want error")
	}
	if _, _, err := libtunnClientWithConfig("tunn.sh:22", keyPEM, "not-a-host-key"); err == nil {
		t.Fatal("libtunnClientWithConfig(bad hostKey) succeeded, want error")
	}
	if libtunnCurrentClient() != c1 {
		t.Fatalf("libtunnCurrentClient() = %p after error, want %p", libtunnCurrentClient(), c1)
	}
}
