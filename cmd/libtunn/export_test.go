package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/tnet"
	"tunn.sh/internal/x/netiface"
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
// carries only the loopback address (unauthenticated proxy).
// Not parallel: shares process-global libtunnClient/socksProxies singletons.
func TestSocksStartReplyShape(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"laptop","host_key":"` + hostKey + `"}]`

	start := decodeReply(t, socksStart("127.0.0.1:2222", key, "", nodes))
	addr, _ := start["addr"].(string)
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("addr = %q, want a 127.0.0.1 listener", addr)
	}
	if len(start) != 1 {
		t.Fatalf("start reply has %d fields, want addr only: %v", len(start), start)
	}
	defer socksStop(addr)

	if got := decodeReply(t, socksUpdateNodes(addr, nodes)); got["ok"] != true {
		t.Fatalf("update_nodes = %v, want ok", got)
	}
	if got := decodeReply(t, socksUpdateNodes(addr, "")); got["ok"] != true {
		t.Fatalf("update_nodes(empty) = %v, want ok", got)
	}
	if got := decodeReply(t, socksSetRewriteHosts(addr, `["laptop.tunn:5173","laptop.tunn:80"]`)); got["ok"] != true {
		t.Fatalf("set_rewrite_hosts = %v, want ok", got)
	}
	if got := decodeReply(t, socksSetRewriteHosts(addr, "")); got["ok"] != true {
		t.Fatalf("set_rewrite_hosts(empty) = %v, want ok", got)
	}
	if got := decodeReply(t, socksSetRewriteHosts(addr, "{bad json")); got["error"] == nil {
		t.Fatalf("set_rewrite_hosts(bad json) = %v, want error", got)
	}
	if got := decodeReply(t, socksResume(addr)); got["ok"] != true || got["addr"] != addr {
		t.Fatalf("resume = %v, want ok with addr %q", got, addr)
	}
	if got := decodeReply(t, socksReset(addr)); got["ok"] != true || got["addr"] != addr {
		t.Fatalf("reset = %v, want ok with addr %q", got, addr)
	}

	// stop is idempotent, and a stopped proxy is unknown to every verb.
	socksStop(addr)
	socksStop(addr)
	if got := decodeReply(t, socksResume(addr)); got["error"] == nil {
		t.Fatalf("resume after stop = %v, want an error", got)
	}
	if got := decodeReply(t, socksReset(addr)); got["error"] == nil {
		t.Fatalf("reset after stop = %v, want an error", got)
	}
	if got := decodeReply(t, socksUpdateNodes(addr, "[]")); got["error"] == nil {
		t.Fatalf("update_nodes after stop = %v, want an error", got)
	}
	if got := decodeReply(t, socksSetRewriteHosts(addr, "[]")); got["error"] == nil {
		t.Fatalf("set_rewrite_hosts after stop = %v, want an error", got)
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
// Not parallel: shares process-global libtunnClient singleton.
func TestRoomInfoFailures(t *testing.T) {
	key, _ := testKeyPEM(t)
	cases := map[string]string{
		"bad key":      roomInfo("127.0.0.1:2222", "not a key", ""),
		"bad host key": roomInfo("127.0.0.1:2222", key, "not a host key"),
		"unreachable":  roomInfo("127.0.0.1:1", key, ""),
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
		"empty target": pingNode("127.0.0.1:2222", "", key, ""),
		"bad key":      pingNode("127.0.0.1:2222", "gpu", "not a key", ""),
		"bad host key": pingNode("127.0.0.1:2222", "gpu", key, "not a host key"),
		"unreachable":  pingNode("127.0.0.1:1", "gpu", key, ""),
	}
	for name, out := range cases {
		if decodeReply(t, out)["error"] == nil {
			t.Fatalf("%s = %s, want an error", name, out)
		}
	}
}

// TestRelayResetReply: dropping the pool always answers {"ok":true}, whether or
// not anything was pooled.
// Not parallel: resets process-global libtunnClient singleton.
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
	t.Parallel()
	key, _ := testKeyPEM(t)

	cases := map[string]string{
		"bad key":     socksStart("127.0.0.1:2222", "not a key", "", "[]"),
		"bad nodes":   socksStart("127.0.0.1:2222", key, "", "{not json"),
		"bad hostkey": socksStart("127.0.0.1:2222", key, "not a host key", "[]"),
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
	if got := decodeReply(t, roomWatchStart("127.0.0.1:22", "not a key", "", nil)); got["error"] == nil {
		t.Fatalf("bad key = %v, want error", got)
	}
	if got := decodeReply(t, roomWatchStart("127.0.0.1:22", key, "not a host key", nil)); got["error"] == nil {
		t.Fatalf("bad host key = %v, want error", got)
	}

	orig := roomWatchRunner
	t.Cleanup(func() { roomWatchRunner = orig })

	cancelled := make(chan struct{}, 1)
	roomWatchRunner = func(ctx context.Context, _ *tnet.Client, onLine func([]byte)) error {
		onLine([]byte(`{"room":"r1","self":"me","nodes":[]}`))
		onLine([]byte(`{"room":"r1","self":"me","nodes":[{"name":"gpu","status":"online"}]}`))
		<-ctx.Done()
		cancelled <- struct{}{}
		return ctx.Err()
	}

	lines := make(chan string, 4)
	reply := decodeReply(t, roomWatchStart("127.0.0.1:22", key, "", func(line string) bool {
		lines <- line
		return true
	}))
	id, _ := reply["id"].(string)
	if id == "" {
		t.Fatalf("roomWatchStart reply = %v, want non-empty id", reply)
	}

	for i, want := range []string{
		`{"room":"r1","self":"me","nodes":[]}`,
		`{"room":"r1","self":"me","nodes":[{"name":"gpu","status":"online"}]}`,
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
	reply2 := decodeReply(t, roomWatchStart("127.0.0.1:22", key, "", func(string) bool {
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
	roomWatchRunner = func(_ context.Context, _ *tnet.Client, onLine func([]byte)) error {
		onLine([]byte(`{"room":"r1","self":"me","nodes":[]}`))
		return nil
	}
	eofLines := make(chan string, 4)
	reply3 := decodeReply(t, roomWatchStart("127.0.0.1:22", key, "", func(line string) bool {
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

// startTestSSHExecServer starts a local SSH server on 127.0.0.1:0 that
// delegates "exec" requests on session channels to onExec. When wantClientPub
// is nil, any client auth is accepted; otherwise only user "tunn" presenting
// wantClientPub is allowed. Returning true from onExec closes the session
// channel; false continues reading requests on it.
func startTestSSHExecServer(t *testing.T, hostSigner ssh.Signer, wantClientPub ssh.PublicKey, onExec func(cmd string, ch ssh.Channel, req *ssh.Request) bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: wantClientPub == nil}
	if wantClientPub != nil {
		wantWire := wantClientPub.Marshal()
		srvCfg.PublicKeyCallback = func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() != "tunn" {
				return nil, fmt.Errorf("unexpected user %q", conn.User())
			}
			if key.Type() != wantClientPub.Type() || !bytes.Equal(key.Marshal(), wantWire) {
				return nil, fmt.Errorf("unexpected client key %s", ssh.FingerprintSHA256(key))
			}
			return &ssh.Permissions{}, nil
		}
	}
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
							if err := ssh.Unmarshal(r.Payload, &p); err != nil {
								_ = r.Reply(false, nil)
								return
							}
							if onExec(p.Command, ch, r) {
								return
							}
						}
					}()
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

// TestRoomInfoHostKeyPinning verifies that roomInfo reports the relay's
// observed host key on TOFU and matching-pin calls, and rejects a mismatched
// pin.
// Not parallel: shares process-global libtunnClient singleton.
func TestRoomInfoHostKeyPinning(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	hostKeyPEM, wantHostKey := testKeyPEM(t)
	hostSigner, err := ssh.ParsePrivateKey([]byte(hostKeyPEM))
	if err != nil {
		t.Fatal(err)
	}
	_, wrongHostKey := testKeyPEM(t)
	callerKeyPEM, _ := testKeyPEM(t)

	addr := startTestSSHExecServer(t, hostSigner, nil, func(cmd string, ch ssh.Channel, r *ssh.Request) bool {
		if cmd != "info --json" {
			_ = r.Reply(false, nil)
			return false
		}
		_ = r.Reply(true, nil)
		_, _ = ch.Write([]byte(`{"room":"r1","self":"me","nodes":[]}` + "\n"))
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		return true
	})

	// 1. TOFU (empty hostKeyLine): succeeds and includes relay_host_key.
	tofu := decodeReply(t, roomInfo(addr, callerKeyPEM, ""))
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
	pinned := decodeReply(t, roomInfo(addr, callerKeyPEM, wantHostKey))
	if pinned["error"] != nil {
		t.Fatalf("pinned roomInfo error: %v", pinned)
	}
	if pinned["relay_host_key"] != wantHostKey {
		t.Fatalf("pinned relay_host_key = %q, want %q", pinned["relay_host_key"], wantHostKey)
	}

	// 3. Mismatched pin: fails host-key verification.
	bad := decodeReply(t, roomInfo(addr, callerKeyPEM, wrongHostKey))
	if bad["error"] == nil {
		t.Fatalf("mismatched pin roomInfo = %v, want error", bad)
	}
}

// TestRelayExec verifies that relayExec runs commands over the shared relay
// pool, returns {"ok":true,"stdout":"..."} on success, and returns
// {"ok":false,"error":"..."} on invalid inputs or relay failures.
// Not parallel: shares process-global libtunnClient singleton.
func TestRelayExec(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	hostKeyPEM, wantHostKey := testKeyPEM(t)
	hostSigner, err := ssh.ParsePrivateKey([]byte(hostKeyPEM))
	if err != nil {
		t.Fatal(err)
	}
	callerKeyPEM, _ := testKeyPEM(t)

	// Input validation: empty command or bad private key fails with ok:false.
	if got := decodeReply(t, relayExec("127.0.0.1:22", callerKeyPEM, "", "   ")); got["ok"] != false || got["error"] == nil {
		t.Fatalf("empty cmd relayExec = %v, want ok:false with error", got)
	}
	if got := decodeReply(t, relayExec("127.0.0.1:22", "not-a-key", "", "push unregister")); got["ok"] != false || got["error"] == nil {
		t.Fatalf("bad key relayExec = %v, want ok:false with error", got)
	}

	addr := startTestSSHExecServer(t, hostSigner, nil, func(cmd string, ch ssh.Channel, r *ssh.Request) bool {
		_ = r.Reply(true, nil)
		if strings.HasPrefix(cmd, "push register ") {
			_, _ = ch.Write([]byte("registered\n"))
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			return true
		}
		if cmd == "push unregister" {
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			return true
		}
		_, _ = ch.Stderr().Write([]byte("unknown command\n"))
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
		return true
	})

	reg := decodeReply(t, relayExec(
		addr, callerKeyPEM, wantHostKey,
		"push register --platform ios --env sandbox --token deadbeef",
	))
	if reg["ok"] != true || reg["stdout"] != "registered\n" {
		t.Fatalf("push register relayExec = %v, want ok:true stdout registered", reg)
	}

	unreg := decodeReply(t, relayExec(
		addr, callerKeyPEM, wantHostKey,
		"push unregister",
	))
	if unreg["ok"] != true || unreg["stdout"] != "" {
		t.Fatalf("push unregister relayExec = %v, want ok:true empty stdout", unreg)
	}

	fail := decodeReply(t, relayExec(
		addr, callerKeyPEM, wantHostKey,
		"bogus",
	))
	if fail["ok"] != false || fail["error"] != "unknown command" {
		t.Fatalf("unknown cmd relayExec = %v, want ok:false unknown command", fail)
	}
}

// TestGenExportsBuildTagPredicate drives gen_exports.go's own table tests for
// the //go:build predicate. It lives in gen_exports.go, which is //go:build
// ignore and so cannot be unit tested in-process; the table is run through the
// generator's -selftest flag.
func TestGenExportsBuildTagPredicate(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "run", "gen_exports.go", "-selftest").CombinedOutput()
	if err != nil {
		t.Fatalf("go run gen_exports.go -selftest failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "build-tag predicate selftest:") {
		t.Fatalf("selftest produced incomplete pass summary:\n%s", out)
	}
}

// TestGenExportsDriftDetection builds gen_exports.go once and verifies `-check`
// passes on the current repo files and rejects drifted generated files
// (including the generated Swift and C FFI binding outputs).
func TestGenExportsDriftDetection(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	binName := "gen_exports"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(tmpDir, binName)
	buildCmd := exec.Command("go", "build", "-o", binPath, "gen_exports.go")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build gen_exports.go failed: %v\n%s", err, out)
	}

	// Real repo generated files must pass `-check`.
	if out, err := exec.Command(binPath, "-check").CombinedOutput(); err != nil {
		t.Fatalf("gen_exports -check failed on current repo files: %v\n%s", err, out)
	}

	// Generate into a synthetic repo root, verify `-check` passes, then mutate
	// each generated file in turn and assert `-check` reports drift.
	genRoot := filepath.Join(tmpDir, "repo")
	relTargets := []string{
		filepath.Join("flutter", "ios", "Runner", "tunn-exports.txt"),
		filepath.Join("flutter", "ios", "Flutter", "TunnExports.xcconfig"),
		filepath.Join("flutter", "lib", "core", "native", "tunn_ffi_bindings.g.dart"),
		filepath.Join("flutter", "ios", "PacketTunnel", "TunnFfiBindings.g.swift"),
		filepath.Join("flutter", "shared", "TunnHardwareFfiBindings.g.swift"),
		filepath.Join("flutter", "android", "app", "src", "main", "cpp", "tunn_ffi_bindings.g.h"),
	}
	for _, rel := range relTargets {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(genRoot, rel)), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
	}
	jniRelFiles := []string{
		filepath.Join("flutter", "android", "app", "src", "main", "kotlin", "sh", "tunn", "app", "TunnVpnNative.kt"),
		filepath.Join("flutter", "android", "app", "src", "main", "cpp", "tunn_vpn_jni.c"),
	}
	for _, rel := range jniRelFiles {
		src, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		dst := filepath.Join(genRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dst, err)
		}
		if err := os.WriteFile(dst, src, 0o644); err != nil {
			t.Fatalf("write %s: %v", dst, err)
		}
	}
	if out, err := exec.Command(binPath, "-repo-root", genRoot).CombinedOutput(); err != nil {
		t.Fatalf("gen_exports -repo-root failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(binPath, "-check", "-repo-root", genRoot).CombinedOutput(); err != nil {
		t.Fatalf("gen_exports -check -repo-root failed on fresh output: %v\n%s", err, out)
	}

	for _, rel := range relTargets {
		rel := rel
		t.Run(filepath.Base(rel), func(t *testing.T) {
			targetPath := filepath.Join(genRoot, rel)
			orig, err := os.ReadFile(targetPath)
			if err != nil {
				t.Fatalf("read %s: %v", targetPath, err)
			}
			defer func() {
				_ = os.WriteFile(targetPath, orig, 0o644)
			}()
			if err := os.WriteFile(targetPath, append(append([]byte{}, orig...), []byte("\n// drifted\n")...), 0o644); err != nil {
				t.Fatalf("write drifted %s: %v", targetPath, err)
			}
			out, err := exec.Command(binPath, "-check", "-repo-root", genRoot).CombinedOutput()
			if err == nil {
				t.Fatalf("gen_exports -check unexpectedly passed after mutating %s", rel)
			}
			if !strings.Contains(string(out), filepath.Base(rel)) {
				t.Fatalf("gen_exports -check output missing %s:\n%s", filepath.Base(rel), out)
			}
		})
	}
}

// TestFFIExportsSSOT verifies that cmd/libtunn/export.go is the single source
// of truth for every exported tunn_* C symbol and that all derived iOS linker
// files, Xcode configs, Dart/Swift/C FFI bindings, and helper scripts match it
// without drift.
func TestFFIExportsSSOT(t *testing.T) {
	t.Parallel()
	goSyms := genExportsList(t)
	repoRoot := filepath.Join("..", "..")

	t.Run("tunn-exports.txt", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(repoRoot, "flutter", "ios", "Runner", "tunn-exports.txt")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var got []string
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			sym, ok := strings.CutPrefix(line, "_")
			if !ok {
				t.Fatalf("%s: expected leading underscore, got %q (run `make ffi-exports`)", path, line)
			}
			got = append(got, sym)
		}
		if !slices.Equal(goSyms, got) {
			t.Fatalf("%s drifted from export.go (run `make ffi-exports`):\n got: %v\nwant: %v", path, got, goSyms)
		}
	})

	t.Run("list-ffi-exports.sh", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell script check skipped on Windows")
		}
		t.Parallel()
		scriptPath := filepath.Join(repoRoot, "scripts", "list-ffi-exports.sh")
		out, err := exec.Command("sh", scriptPath).CombinedOutput()
		if err != nil {
			t.Fatalf("sh %s failed: %v\n%s", scriptPath, err, out)
		}
		var got []string
		for _, raw := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line := strings.TrimSpace(raw); line != "" {
				got = append(got, line)
			}
		}
		if !slices.Equal(goSyms, got) {
			t.Fatalf("%s output drifted from gen_exports -list:\n got: %v\nwant: %v", scriptPath, got, goSyms)
		}
	})

	t.Run("TunnExports.xcconfig", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(repoRoot, "flutter", "ios", "Flutter", "TunnExports.xcconfig")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v (run `make ffi-exports`)", path, err)
		}
		var ldflags string
		var sawLDFlags bool
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "//") {
				continue
			}
			if strings.Contains(line, "OTHER_LDFLAGS") {
				t.Fatalf("%s: must not define OTHER_LDFLAGS directly: %q", path, line)
			}
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "TUNN_EXPORT_LDFLAGS" {
				if sawLDFlags {
					t.Fatalf("%s: duplicate TUNN_EXPORT_LDFLAGS definition (run `make ffi-exports`)", path)
				}
				sawLDFlags = true
				ldflags = v
			} else {
				t.Errorf("%s: unexpected directive %q (run `make ffi-exports`)", path, line)
			}
		}
		if !sawLDFlags {
			t.Fatalf("%s: missing TUNN_EXPORT_LDFLAGS assignment (run `make ffi-exports`)", path)
		}
		var got []string
		for _, tok := range strings.Fields(ldflags) {
			sym, ok := strings.CutPrefix(tok, "-Wl,-u,_")
			if !ok {
				t.Fatalf("%s: unexpected linker flag %q, want -Wl,-u,_<sym> (run `make ffi-exports`)", path, tok)
			}
			got = append(got, sym)
		}
		if !slices.Equal(goSyms, got) {
			t.Fatalf("%s drifted from export.go (run `make ffi-exports`):\n got: %v\nwant: %v", path, got, goSyms)
		}
	})

	t.Run("DebugAndReleaseXcconfig", func(t *testing.T) {
		t.Parallel()
		const wantInclude = `#include "TunnExports.xcconfig"`
		for _, name := range []string{"Debug.xcconfig", "Release.xcconfig"} {
			path := filepath.Join(repoRoot, "flutter", "ios", "Flutter", name)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			found := false
			for _, raw := range strings.Split(string(data), "\n") {
				if strings.TrimSpace(raw) == wantInclude {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: missing %s", path, wantInclude)
			}
		}
	})

	t.Run("project.pbxproj", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(repoRoot, "flutter", "ios", "Runner.xcodeproj", "project.pbxproj")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		src := string(data)
		if n := strings.Count(src, "-Wl,-u,_tunn_"); n != 0 {
			t.Errorf("%s: found %d hardcoded -Wl,-u,_tunn_ entries; use $(TUNN_EXPORT_LDFLAGS) instead", path, n)
		}
		if !strings.Contains(src, `"$(TUNN_EXPORT_LDFLAGS)"`) {
			t.Errorf("%s: missing \"$(TUNN_EXPORT_LDFLAGS)\" reference", path)
		}
		if !strings.Contains(src, `exported_symbols_list,$(PROJECT_DIR)/Runner/tunn-exports.txt`) {
			t.Errorf("%s: missing exported_symbols_list reference for tunn-exports.txt", path)
		}
		if !strings.Contains(src, `TunnFfiBindings.g.swift`) {
			t.Errorf("%s: missing TunnFfiBindings.g.swift reference in PacketTunnel target", path)
		}
		if !strings.Contains(src, `TunnHardwareFfiBindings.g.swift`) {
			t.Errorf("%s: missing TunnHardwareFfiBindings.g.swift reference in iOS project", path)
		}

		macPath := filepath.Join(repoRoot, "flutter", "macos", "Runner.xcodeproj", "project.pbxproj")
		macData, err := os.ReadFile(macPath)
		if err != nil {
			t.Fatalf("read %s: %v", macPath, err)
		}
		if !strings.Contains(string(macData), `TunnHardwareFfiBindings.g.swift`) {
			t.Errorf("%s: missing TunnHardwareFfiBindings.g.swift reference in macOS Runner target", macPath)
		}
	})

	t.Run("generated_bindings", func(t *testing.T) {
		t.Parallel()
		cmd := exec.Command("go", "run", "gen_exports.go", "-check")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go run gen_exports.go -check failed (run `make ffi-exports`): %v\n%s", err, out)
		}

		dartPath := filepath.Join(repoRoot, "flutter", "lib", "core", "native", "tunn_ffi_bindings.g.dart")
		dartData, err := os.ReadFile(dartPath)
		if err != nil {
			t.Fatalf("read %s: %v (run `make ffi-exports`)", dartPath, err)
		}
		reDart := regexp.MustCompile(`lookupFunction<[^>]+>\('(tunn_[a-zA-Z0-9_]+)'\)`)
		var gotDart []string
		for _, m := range reDart.FindAllStringSubmatch(string(dartData), -1) {
			gotDart = append(gotDart, m[1])
		}
		if !slices.Equal(goSyms, gotDart) {
			t.Fatalf("%s drifted from export.go (run `make ffi-exports`):\n got: %v\nwant: %v", dartPath, gotDart, goSyms)
		}

		swiftPath := filepath.Join(repoRoot, "flutter", "ios", "PacketTunnel", "TunnFfiBindings.g.swift")
		swiftData, err := os.ReadFile(swiftPath)
		if err != nil {
			t.Fatalf("read %s: %v (run `make ffi-exports`)", swiftPath, err)
		}
		sharedHwSwiftPath := filepath.Join(repoRoot, "flutter", "shared", "TunnHardwareFfiBindings.g.swift")
		sharedHwSwiftData, err := os.ReadFile(sharedHwSwiftPath)
		if err != nil {
			t.Fatalf("read %s: %v (run `make ffi-exports`)", sharedHwSwiftPath, err)
		}
		reSwift := regexp.MustCompile(`@_silgen_name\("(tunn_[a-zA-Z0-9_]+)"\)`)
		var gotPacketTunnelSwift, gotSharedHwSwift []string
		for _, m := range reSwift.FindAllStringSubmatch(string(swiftData), -1) {
			gotPacketTunnelSwift = append(gotPacketTunnelSwift, m[1])
		}
		for _, m := range reSwift.FindAllStringSubmatch(string(sharedHwSwiftData), -1) {
			gotSharedHwSwift = append(gotSharedHwSwift, m[1])
		}
		wantSharedHwSwift := []string{
			"tunn_set_hardware_ecdh_callback",
			"tunn_set_hardware_signer_callback",
		}
		if !slices.Equal(wantSharedHwSwift, gotSharedHwSwift) {
			t.Fatalf("%s drifted from export.go (run `make ffi-exports`):\n got: %v\nwant: %v", sharedHwSwiftPath, gotSharedHwSwift, wantSharedHwSwift)
		}
		gotSwift := append(append([]string{}, gotPacketTunnelSwift...), gotSharedHwSwift...)
		slices.Sort(gotSwift)
		if !slices.Equal(goSyms, gotSwift) {
			t.Fatalf("%s + %s drifted from export.go (run `make ffi-exports`):\n got: %v\nwant: %v", swiftPath, sharedHwSwiftPath, gotSwift, goSyms)
		}
		callbacksSwiftPath := filepath.Join(repoRoot, "flutter", "shared", "TunnHardwareLibtunnCallbacks.swift")
		callbacksSwiftData, err := os.ReadFile(callbacksSwiftPath)
		if err != nil {
			t.Fatalf("read %s: %v", callbacksSwiftPath, err)
		}
		if strings.Contains(string(callbacksSwiftData), "@_silgen_name") {
			t.Fatalf("%s must not declare manual @_silgen_name bindings; use generated TunnHardwareFfiBindings.g.swift", callbacksSwiftPath)
		}

		cHeaderPath := filepath.Join(repoRoot, "flutter", "android", "app", "src", "main", "cpp", "tunn_ffi_bindings.g.h")
		cHeaderData, err := os.ReadFile(cHeaderPath)
		if err != nil {
			t.Fatalf("read %s: %v (run `make ffi-exports`)", cHeaderPath, err)
		}
		cSrc := string(cHeaderData)
		allSection, tunSection, ok := strings.Cut(cSrc, "tunn_ffi_resolve_tun(")
		if !ok {
			t.Fatalf("%s missing tunn_ffi_resolve_tun (run `make ffi-exports`)", cHeaderPath)
		}
		reC := regexp.MustCompile(`dlsym\(handle, "(tunn_[a-zA-Z0-9_]+)"\)`)
		var gotC []string
		for _, m := range reC.FindAllStringSubmatch(allSection, -1) {
			gotC = append(gotC, m[1])
		}
		if !slices.Equal(goSyms, gotC) {
			t.Fatalf("%s tunn_ffi_resolve_all drifted from export.go (run `make ffi-exports`):\n got: %v\nwant: %v", cHeaderPath, gotC, goSyms)
		}
		var wantTunSyms []string
		for _, sym := range goSyms {
			if sym == "tunn_dial_free" ||
				sym == "tunn_netiface_set" ||
				sym == "tunn_netiface_set_nat64_prefix" ||
				sym == "tunn_set_hardware_signer_callback" ||
				sym == "tunn_set_hardware_ecdh_callback" ||
				strings.HasPrefix(sym, "tunn_tun_") {
				wantTunSyms = append(wantTunSyms, sym)
			}
		}
		var gotTunC []string
		for _, m := range reC.FindAllStringSubmatch(tunSection, -1) {
			gotTunC = append(gotTunC, m[1])
		}
		if !slices.Equal(wantTunSyms, gotTunC) {
			t.Fatalf("%s tunn_ffi_resolve_tun drifted from export.go (run `make ffi-exports`):\n got: %v\nwant: %v", cHeaderPath, gotTunC, wantTunSyms)
		}
	})
}

func genExportsList(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("go", "run", "gen_exports.go", "-list").CombinedOutput()
	if err != nil {
		t.Fatalf("go run gen_exports.go -list failed: %v\n%s", err, out)
	}
	var syms []string
	for _, raw := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if sym := strings.TrimSpace(raw); sym != "" {
			syms = append(syms, sym)
		}
	}
	if len(syms) == 0 {
		t.Fatalf("gen_exports.go -list returned no symbols")
	}
	return syms
}

func TestNetifaceSet(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })

	// Invalid JSON returns {"error":...}.
	if got := decodeReply(t, netifaceSet("{bad")); got["error"] == nil {
		t.Fatalf("netifaceSet(bad) = %v, want error", got)
	}

	// Valid JSON installs the snapshot and feeds netiface.List(), including
	// normalizing IPv4-mapped IPv6 prefixes (::ffff:a.b.c.d/120 -> a.b.c.d/24).
	payload := `[
		{"name":"wlan0","addrs":["::ffff:192.168.10.25/120","fe80::1%wlan0/64"],"is_default":true,"is_up":true},
		{"name":"tun0","addrs":["10.9.0.2"],"is_default":false,"is_up":true,"is_point_to_point":true},
		{"name":"lo","addrs":["127.0.0.1/8"],"is_default":false,"is_up":true,"is_loopback":true}
	]`
	if got := decodeReply(t, netifaceSet(payload)); got["ok"] != true {
		t.Fatalf("netifaceSet(valid) = %v, want ok:true", got)
	}
	addrs := netiface.List()
	if len(addrs) != 2 || addrs[0].IP.String() != "192.168.10.25" || addrs[0].Prefix.String() != "192.168.10.0/24" || addrs[0].Iface != "wlan0" ||
		addrs[1].IP.String() != "10.9.0.2" || addrs[1].Iface != "tun0" {
		t.Fatalf("netiface.List() = %+v, want [192.168.10.25/24@wlan0, 10.9.0.2@tun0]", addrs)
	}

	// Empty array sets offline snapshot.
	if got := decodeReply(t, netifaceSet("[]")); got["ok"] != true {
		t.Fatalf("netifaceSet([]) = %v, want ok:true", got)
	}
	if addrs := netiface.List(); len(addrs) != 0 {
		t.Fatalf("netiface.List() after [] = %+v, want empty", addrs)
	}

	// Empty string / "null" clears back to OS enumeration.
	if got := decodeReply(t, netifaceSet("")); got["ok"] != true {
		t.Fatalf("netifaceSet(\"\") = %v, want ok:true", got)
	}
	if got := decodeReply(t, netifaceSet("null")); got["ok"] != true {
		t.Fatalf("netifaceSet(\"null\") = %v, want ok:true", got)
	}
}

// TestSocksResetConcurrency exercises socksReset concurrently with
// socksUpdateNodes, lookupSocks, and socksStop under the race detector,
// verifying that socksReset does not hold socksMu across srv.Reset() and that a
// stopped server is never re-inserted into socksServers.
// Not parallel: shares process-global libtunnClient/socksProxies singletons.
func TestSocksResetConcurrency(t *testing.T) {
	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"laptop","host_key":"` + hostKey + `"}]`

	start := decodeReply(t, socksStart("127.0.0.1:2222", key, "", nodes))
	addr, _ := start["addr"].(string)
	if addr == "" {
		t.Fatalf("socksStart reply missing addr: %v", start)
	}
	t.Cleanup(func() { socksStop(addr) })

	// Phase 1: concurrent socksReset + socksUpdateNodes + lookupSocks.
	srv := lookupSocks(addr)
	if srv == nil {
		t.Fatalf("lookupSocks(%q) = nil immediately after start", addr)
	}
	var wg sync.WaitGroup
	var curAddrMu sync.Mutex
	curAddr := addr
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				curAddrMu.Lock()
				a := curAddr
				curAddrMu.Unlock()
				reply := decodeReply(t, socksReset(a))
				if next, ok := reply["addr"].(string); ok && next != "" {
					curAddrMu.Lock()
					curAddr = next
					curAddrMu.Unlock()
				}
			}
		}()
	}
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				curAddrMu.Lock()
				a := curAddr
				curAddrMu.Unlock()
				_ = decodeReply(t, socksUpdateNodes(a, nodes))
				_ = lookupSocks(a)
			}
		}()
	}
	wg.Wait()

	// Registry key must stay synchronized with srv.Addr() after concurrent resets.
	liveAddr := srv.Addr()
	if got := lookupSocks(liveAddr); got != srv {
		t.Fatalf("lookupSocks(%q) = %v after concurrent resets, want %v", liveAddr, got, srv)
	}

	// Phase 2: concurrent socksReset + socksStop; stopped server must stay removed.
	var phase2AddrsMu sync.Mutex
	phase2Addrs := []string{liveAddr}

	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 5 {
			reply := decodeReply(t, socksReset(liveAddr))
			if next, ok := reply["addr"].(string); ok && next != "" {
				phase2AddrsMu.Lock()
				phase2Addrs = append(phase2Addrs, next)
				phase2AddrsMu.Unlock()
			}
		}
	}()
	go func() {
		defer wg.Done()
		socksStop(liveAddr)
	}()
	wg.Wait()

	// Clean up any address it may have moved to before stop, then verify gone.
	for _, a := range phase2Addrs {
		socksStop(a)
	}
	socksMu.Lock()
	for k, v := range socksServers {
		if v.proxy == srv {
			socksMu.Unlock()
			t.Fatalf("socksServers[%q] still holds stopped server after stop", k)
		}
	}
	socksMu.Unlock()
}

func TestNetifaceSetNAT64Prefix(t *testing.T) {
	t.Cleanup(func() {
		netiface.ClearPlatformNAT64Prefix()
		netiface.SetPlatformInterfaces(nil)
	})
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "pdp_ip0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("2001:db8:c001::1/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})

	// CIDR prefix (Apple Review custom NAT64 prefix).
	got := decodeReply(t, netifaceSetNAT64Prefix("2001:2:0:aab1::/96"))
	if got["ok"] != true || got["prefix"] != "2001:2:0:aab1::/96" {
		t.Fatalf("netifaceSetNAT64Prefix(cidr) = %v, want ok:true prefix:2001:2:0:aab1::/96", got)
	}
	if pfx, ok := netiface.NAT64Cached(); !ok || pfx.String() != "2001:2:0:aab1::/96" {
		t.Fatalf("NAT64Cached() = (%s, %v), want 2001:2:0:aab1::/96", pfx, ok)
	}

	// Synthesized IPv6 address from NWConnection(host: .ipv4("192.0.0.170")) with optional zone/brackets.
	got = decodeReply(t, netifaceSetNAT64Prefix("[2001:db8:122:344:00c0:0000:aa00:0000%pdp_ip0]"))
	if got["ok"] != true || got["prefix"] != "2001:db8:122:344::/64" {
		t.Fatalf("netifaceSetNAT64Prefix(synth /64) = %v, want ok:true prefix:2001:db8:122:344::/64", got)
	}
	if pfx, ok := netiface.NAT64Cached(); !ok || pfx.String() != "2001:db8:122:344::/64" {
		t.Fatalf("NAT64Cached(/64) = (%s, %v), want 2001:db8:122:344::/64", pfx, ok)
	}

	// Reject invalid inputs.
	for _, bad := range []string{"not-an-ip", "2001:db8::1", "192.0.0.170", "2001:db8::/72"} {
		if rep := decodeReply(t, netifaceSetNAT64Prefix(bad)); rep["error"] == nil {
			t.Errorf("netifaceSetNAT64Prefix(%q) = %v, want error", bad, rep)
		}
	}

	// Clear with "" and "null".
	if rep := decodeReply(t, netifaceSetNAT64Prefix("")); rep["ok"] != true {
		t.Fatalf("netifaceSetNAT64Prefix(\"\") = %v, want ok:true", rep)
	}
	if pfx, ok := netiface.NAT64Cached(); ok {
		t.Fatalf("NAT64Cached() after clear = (%s, true), want false", pfx)
	}
	if rep := decodeReply(t, netifaceSetNAT64Prefix("null")); rep["ok"] != true {
		t.Fatalf("netifaceSetNAT64Prefix(\"null\") = %v, want ok:true", rep)
	}
}

// TestSocksResumeConcurrency exercises socksResume concurrently with
// socksUpdateNodes, lookupSocks, and socksStop under the race detector.
// Not parallel: shares process-global libtunnClient/socksProxies singletons.
func TestSocksResumeConcurrency(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"laptop","host_key":"` + hostKey + `"}]`

	start := decodeReply(t, socksStart("127.0.0.1:2222", key, "", nodes))
	addr, _ := start["addr"].(string)
	if addr == "" {
		t.Fatalf("socksStart reply missing addr: %v", start)
	}
	t.Cleanup(func() { socksStop(addr) })

	srv := lookupSocks(addr)
	if srv == nil {
		t.Fatalf("lookupSocks(%q) = nil immediately after start", addr)
	}

	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				reply := decodeReply(t, socksResume(addr))
				if reply["ok"] != true || reply["addr"] != addr {
					t.Errorf("socksResume = %v, want ok:true addr:%q", reply, addr)
				}
			}
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 15 {
				_ = decodeReply(t, socksUpdateNodes(addr, nodes))
				_ = lookupSocks(addr)
			}
		}()
	}
	wg.Wait()

	if got := lookupSocks(addr); got != srv {
		t.Fatalf("lookupSocks(%q) = %v after concurrent resumes, want %v", addr, got, srv)
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 5 {
			_ = decodeReply(t, socksResume(addr))
		}
	}()
	go func() {
		defer wg.Done()
		socksStop(addr)
	}()
	wg.Wait()

	socksStop(addr)
	socksMu.Lock()
	for k, v := range socksServers {
		if v.proxy == srv {
			socksMu.Unlock()
			t.Fatalf("socksServers[%q] still holds stopped server after stop", k)
		}
	}
	socksMu.Unlock()
}
