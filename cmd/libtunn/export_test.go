package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/dial"
)

// These tests pin the JSON contract the Swift and Dart sides bind to. They call
// the cgo-free helpers behind the C exports (a Go test cannot import "C"), so
// they run under both CGO_ENABLED=0 and 1. Nothing is dialed: socksStart only
// listens on loopback.

// testKeyPEM is one caller identity: its OpenSSH private key, and the
// authorized_keys line a node would pin.
func testKeyPEM(t *testing.T) (string, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block)), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk)))
}

// decodeReply decodes a helper's JSON reply, failing the test on malformed
// output.
func decodeReply(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("reply %q is not JSON: %v", s, err)
	}
	return m
}

// TestSocksStartReplyShape: a valid key starts the listener, and the reply
// carries the address plus per-start credentials.
func TestSocksStartReplyShape(t *testing.T) {
	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"laptop","host_key":"` + hostKey + `"}]`

	start := decodeReply(t, socksStart("127.0.0.1:2222", "tunn", key, "", nodes))
	addr, _ := start["addr"].(string)
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("addr = %q, want a 127.0.0.1 listener", addr)
	}
	if start["user"] == "" || start["pass"] == "" {
		t.Fatalf("credentials missing from %v", start)
	}
	if start["user"] == start["pass"] {
		t.Fatalf("username and password are identical in %v", start)
	}
	if len(start) != 3 {
		t.Fatalf("start reply has %d fields, want exactly addr/user/pass: %v", len(start), start)
	}
	defer socksStop(addr)

	if got := decodeReply(t, socksUpdateNodes(addr, nodes)); got["ok"] != true {
		t.Fatalf("update_nodes = %v, want ok", got)
	}
	if got := decodeReply(t, socksUpdateNodes(addr, "")); got["ok"] != true {
		t.Fatalf("update_nodes(empty) = %v, want ok", got)
	}
	if got := decodeReply(t, socksReset(addr)); got["ok"] != true || got["addr"] != addr {
		t.Fatalf("reset = %v, want ok with addr %q", got, addr)
	}

	// stop is idempotent, and a stopped proxy is unknown to every verb.
	socksStop(addr)
	socksStop(addr)
	if got := decodeReply(t, socksReset(addr)); got["error"] == nil {
		t.Fatalf("reset after stop = %v, want an error", got)
	}
	if got := decodeReply(t, socksUpdateNodes(addr, "[]")); got["error"] == nil {
		t.Fatalf("update_nodes after stop = %v, want an error", got)
	}
}

// TestDialStartBadInputs: dialStart rejects a malformed private key or relay
// host key with an {"error":"..."} reply via relayConfig.
func TestDialStartBadInputs(t *testing.T) {
	key, _ := testKeyPEM(t)
	if got := decodeReply(t, dialStart("127.0.0.1:2222", "workstation-a", "22", "dev", "not-a-key", "")); got["error"] == nil {
		t.Fatalf("dialStart(bad key) = %v, want an error", got)
	}
	if got := decodeReply(t, dialStart("127.0.0.1:2222", "workstation-a", "22", "dev", key, "not-a-host-key")); got["error"] == nil {
		t.Fatalf("dialStart(bad host key) = %v, want an error", got)
	}
}

// TestDialStatusJSON: the tunn_dial_status contract carries the resume link
// state alongside the route, and adding it leaves state/route/rtt_ms untouched,
// so a client that knows only those three keys keeps working.
func TestDialStatusJSON(t *testing.T) {
	rt := dial.Route{Kind: "direct", RTT: 12 * time.Millisecond}

	up := decodeReply(t, dialStatusJSON(rt, true, true, true))
	down := decodeReply(t, dialStatusJSON(rt, true, false, true))
	if up["link"] != "up" {
		t.Fatalf(`link up reply = %v, want "up"`, up)
	}
	if down["link"] != "down" {
		t.Fatalf(`link down reply = %v, want "down"`, down)
	}
	// The three pre-existing keys must be identical in both states: a client
	// that ignores "link" (the header badge) sees no change on a link flip.
	for _, key := range []string{"state", "route", "rtt_ms"} {
		if up[key] != down[key] {
			t.Fatalf("%s differs across a link flip: %v vs %v", key, up[key], down[key])
		}
	}
	if up["state"] != "ready" || up["route"] != "direct" || up["rtt_ms"] != float64(12) {
		t.Fatalf("ready reply = %v, want state/route/rtt_ms = ready/direct/12", up)
	}

	cases := map[string]map[string]any{
		// Proxy up, no winner yet: the link rides along with "pending".
		"pending with a live link": {
			"state": "pending", "link": "up",
		},
		// No session has reported: the field is omitted, never guessed as "down".
		"route known, link unknown": {
			"state": "ready", "route": "relay", "rtt_ms": float64(0),
		},
	}
	got := decodeReply(t, dialStatusJSON(dial.Route{}, false, true, true))
	if !sameReply(got, cases["pending with a live link"]) {
		t.Fatalf("pending reply = %v, want %v", got, cases["pending with a live link"])
	}
	got = decodeReply(t, dialStatusJSON(dial.Route{Kind: "relay"}, true, false, false))
	if !sameReply(got, cases["route known, link unknown"]) {
		t.Fatalf("unknown-link reply = %v, want %v", got, cases["route known, link unknown"])
	}
}

// TestDialStatusUnknownProxy: an address no live proxy owns is reported with
// the frozen error text and no link field.
func TestDialStatusUnknownProxy(t *testing.T) {
	got := decodeReply(t, dialStatus("127.0.0.1:1"))
	if got["error"] != "unknown proxy" {
		t.Fatalf("dialStatus(unknown) = %v, want the frozen \"unknown proxy\"", got)
	}
	if len(got) != 1 {
		t.Fatalf("dialStatus(unknown) = %v, want exactly one key", got)
	}
}

// sameReply reports whether got and want carry the same keys and values.
func sameReply(got, want map[string]any) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

// TestRoomInfoFailures: room-info returns a JSON {"error":...} for a bad key
// and for an unreachable relay, never a nil string and never a panic.
func TestRoomInfoFailures(t *testing.T) {
	key, _ := testKeyPEM(t)
	cases := map[string]string{
		"bad key":      roomInfo("127.0.0.1:2222", "tunn", "not a key", ""),
		"bad host key": roomInfo("127.0.0.1:2222", "tunn", key, "not a host key"),
		"unreachable":  roomInfo("127.0.0.1:1", "tunn", key, ""),
	}
	for name, out := range cases {
		if decodeReply(t, out)["error"] == nil {
			t.Fatalf("%s = %s, want an error", name, out)
		}
	}
}

// TestPingFailures: ping returns a JSON {"error":...} for an empty target, a
// bad key, a bad host key and an unreachable relay, never a nil string and
// never a panic.
func TestPingFailures(t *testing.T) {
	// RTT-only diagnostics do not need a STUN mapping: keep the run off the
	// network so an unreachable-relay case fails on the dial alone.
	t.Setenv("TUNN_STUN", "off")
	key, _ := testKeyPEM(t)
	cases := map[string]string{
		"empty target": pingNode("127.0.0.1:2222", "", "tunn", key, ""),
		"bad key":      pingNode("127.0.0.1:2222", "gpu", "tunn", "not a key", ""),
		"bad host key": pingNode("127.0.0.1:2222", "gpu", "tunn", key, "not a host key"),
		"unreachable":  pingNode("127.0.0.1:1", "gpu", "tunn", key, ""),
	}
	for name, out := range cases {
		if decodeReply(t, out)["error"] == nil {
			t.Fatalf("%s = %s, want an error", name, out)
		}
	}
}

// TestRelayResetReply: dropping the pool always answers {"ok":true}, whether or
// not anything was pooled.
func TestRelayResetReply(t *testing.T) {
	for i := 0; i < 2; i++ {
		got := decodeReply(t, relayReset())
		if got["ok"] != true {
			t.Fatalf("relayReset = %v, want ok", got)
		}
	}
}

// TestSocksStartRejectsBadInput: every failure is a JSON {"error":...}, never a
// nil string and never a panic.
func TestSocksStartRejectsBadInput(t *testing.T) {
	key, _ := testKeyPEM(t)

	cases := map[string]string{
		"bad key":     socksStart("127.0.0.1:2222", "tunn", "not a key", "", "[]"),
		"bad nodes":   socksStart("127.0.0.1:2222", "tunn", key, "", "{not json"),
		"bad hostkey": socksStart("127.0.0.1:2222", "tunn", key, "not a host key", "[]"),
	}
	for name, out := range cases {
		if decodeReply(t, out)["error"] == nil {
			t.Fatalf("%s = %s, want an error", name, out)
		}
	}
}

// TestRoomWatchStartStopAndFraming verifies the libtunn room-watch bridge:
// bad inputs return JSON errors, valid start streams lines verbatim to post,
// stop cancels idempotently, and a false return from post cancels the watch.
func TestRoomWatchStartStopAndFraming(t *testing.T) {
	key, _ := testKeyPEM(t)

	// Bad key / hostkey return JSON error synchronously.
	if got := decodeReply(t, roomWatchStart("127.0.0.1:22", "tunn", "not a key", "", nil)); got["error"] == nil {
		t.Fatalf("bad key = %v, want error", got)
	}
	if got := decodeReply(t, roomWatchStart("127.0.0.1:22", "tunn", key, "not a host key", nil)); got["error"] == nil {
		t.Fatalf("bad host key = %v, want error", got)
	}

	orig := roomWatchRunner
	t.Cleanup(func() { roomWatchRunner = orig })

	cancelled := make(chan struct{}, 1)
	roomWatchRunner = func(ctx context.Context, _ dial.RelayClientConfig, onLine func([]byte)) error {
		onLine([]byte(`{"room":"r1","self":"me","nodes":[]}`))
		onLine([]byte(`{"room":"r1","self":"me","nodes":[{"name":"gpu","online":true}]}`))
		<-ctx.Done()
		cancelled <- struct{}{}
		return ctx.Err()
	}

	lines := make(chan string, 4)
	reply := decodeReply(t, roomWatchStart("127.0.0.1:22", "tunn", key, "", func(line string) bool {
		lines <- line
		return true
	}))
	id, _ := reply["id"].(string)
	if id == "" {
		t.Fatalf("roomWatchStart reply = %v, want non-empty id", reply)
	}

	for i, want := range []string{
		`{"room":"r1","self":"me","nodes":[]}`,
		`{"room":"r1","self":"me","nodes":[{"name":"gpu","online":true}]}`,
	} {
		select {
		case got := <-lines:
			if got != want {
				t.Fatalf("line %d = %q, want %q", i, got, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for line %d", i)
		}
	}

	// Stop is idempotent and cancels the underlying runner context.
	roomWatchStop(id)
	roomWatchStop(id)
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("roomWatchStop did not cancel runner")
	}

	// Returning false from post (closed Dart port) also cancels the watch.
	reply2 := decodeReply(t, roomWatchStart("127.0.0.1:22", "tunn", key, "", func(string) bool {
		return false
	}))
	if reply2["id"] == nil {
		t.Fatalf("roomWatchStart(2) = %v, want id", reply2)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("post returning false did not cancel runner")
	}

	// Clean server-side stream end (runner emits a line and returns nil without
	// stopping) must still post an error/EOF message so the client reconnects.
	roomWatchRunner = func(_ context.Context, _ dial.RelayClientConfig, onLine func([]byte)) error {
		onLine([]byte(`{"room":"r1","self":"me","nodes":[]}`))
		return nil
	}
	eofLines := make(chan string, 4)
	reply3 := decodeReply(t, roomWatchStart("127.0.0.1:22", "tunn", key, "", func(line string) bool {
		eofLines <- line
		return true
	}))
	if reply3["id"] == nil {
		t.Fatalf("roomWatchStart(3) = %v, want id", reply3)
	}
	select {
	case got := <-eofLines:
		if got != `{"room":"r1","self":"me","nodes":[]}` {
			t.Fatalf("first line = %q, want snapshot", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for snapshot before clean EOF")
	}
	select {
	case got := <-eofLines:
		msg := decodeReply(t, got)
		if msg["error"] == nil {
			t.Fatalf("post-EOF message = %v, want {\"error\":...}", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("clean server-side stream end did not post an error/EOF message")
	}
}

// TestRoomInfoHostKeyPinning verifies that roomInfo reports the relay's
// observed host key on TOFU and matching-pin calls, and rejects a mismatched
// pin.
func TestRoomInfoHostKeyPinning(t *testing.T) {
	t.Cleanup(func() { dial.DefaultRelayPool().Reset() })

	hostKeyPEM, wantHostKey := testKeyPEM(t)
	hostSigner, err := ssh.ParsePrivateKey([]byte(hostKeyPEM))
	if err != nil {
		t.Fatal(err)
	}
	_, wrongHostKey := testKeyPEM(t)
	callerKeyPEM, _ := testKeyPEM(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(r.Payload, &p)
							if p.Command != "info --json" {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							_, _ = ch.Write([]byte(`{"room":"r1","self":"me","nodes":[]}` + "\n"))
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}()
				}
			}(c)
		}
	}()

	// 1. TOFU (empty hostKeyLine): succeeds and includes relay_host_key.
	tofu := decodeReply(t, roomInfo(ln.Addr().String(), "tunn", callerKeyPEM, ""))
	if tofu["error"] != nil {
		t.Fatalf("TOFU roomInfo error: %v", tofu)
	}
	if tofu["relay_host_key"] != wantHostKey {
		t.Fatalf("TOFU relay_host_key = %q, want %q", tofu["relay_host_key"], wantHostKey)
	}
	if out, _ := tofu["output"].(string); strings.TrimSpace(out) != `{"room":"r1","self":"me","nodes":[]}` {
		t.Fatalf("TOFU output = %q", out)
	}

	// 2. Matching pin: succeeds and includes relay_host_key.
	pinned := decodeReply(t, roomInfo(ln.Addr().String(), "tunn", callerKeyPEM, wantHostKey))
	if pinned["error"] != nil {
		t.Fatalf("pinned roomInfo error: %v", pinned)
	}
	if pinned["relay_host_key"] != wantHostKey {
		t.Fatalf("pinned relay_host_key = %q, want %q", pinned["relay_host_key"], wantHostKey)
	}

	// 3. Mismatched pin: fails host-key verification.
	bad := decodeReply(t, roomInfo(ln.Addr().String(), "tunn", callerKeyPEM, wrongHostKey))
	if bad["error"] == nil {
		t.Fatalf("mismatched pin roomInfo = %v, want error", bad)
	}
}

// TestRelayExec verifies that relayExec runs commands over the shared relay
// pool, returns {"ok":true,"stdout":"..."} on success, and returns
// {"ok":false,"error":"..."} on invalid inputs or relay failures.
func TestRelayExec(t *testing.T) {
	t.Cleanup(func() { dial.DefaultRelayPool().Reset() })

	hostKeyPEM, wantHostKey := testKeyPEM(t)
	hostSigner, err := ssh.ParsePrivateKey([]byte(hostKeyPEM))
	if err != nil {
		t.Fatal(err)
	}
	callerKeyPEM, _ := testKeyPEM(t)

	// Input validation: empty command or bad private key fails with ok:false.
	if got := decodeReply(t, relayExec("127.0.0.1:22", "tunn", callerKeyPEM, "", "   ")); got["ok"] != false || got["error"] == nil {
		t.Fatalf("empty cmd relayExec = %v, want ok:false with error", got)
	}
	if got := decodeReply(t, relayExec("127.0.0.1:22", "tunn", "not-a-key", "", "push unregister")); got["ok"] != false || got["error"] == nil {
		t.Fatalf("bad key relayExec = %v, want ok:false with error", got)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(r.Payload, &p)
							_ = r.Reply(true, nil)
							if strings.HasPrefix(p.Command, "push register ") {
								_, _ = ch.Write([]byte("registered\n"))
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							}
							if p.Command == "push unregister" {
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							}
							_, _ = ch.Stderr().Write([]byte("unknown command\n"))
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
							return
						}
					}()
				}
			}(c)
		}
	}()

	reg := decodeReply(t, relayExec(
		ln.Addr().String(), "tunn.sh", callerKeyPEM, wantHostKey,
		"push register --platform ios --env sandbox --token deadbeef",
	))
	if reg["ok"] != true || reg["stdout"] != "registered\n" {
		t.Fatalf("push register relayExec = %v, want ok:true stdout registered", reg)
	}

	unreg := decodeReply(t, relayExec(
		ln.Addr().String(), "tunn.sh", callerKeyPEM, wantHostKey,
		"push unregister",
	))
	if unreg["ok"] != true || unreg["stdout"] != "" {
		t.Fatalf("push unregister relayExec = %v, want ok:true empty stdout", unreg)
	}

	fail := decodeReply(t, relayExec(
		ln.Addr().String(), "tunn.sh", callerKeyPEM, wantHostKey,
		"bogus",
	))
	if fail["ok"] != false || fail["error"] != "unknown command" {
		t.Fatalf("unknown cmd relayExec = %v, want ok:false unknown command", fail)
	}
}
