package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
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

	"tunn.sh/internal/device/bridge"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/x/link"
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
	if got := decodeReply(t, socksSetRewriteHosts(addr, "[]")); got["error"] == nil {
		t.Fatalf("set_rewrite_hosts after stop = %v, want an error", got)
	}
}

// TestDialStartBadInputs: dialStart rejects a malformed private key or relay
// host key with an {"error":"..."} reply via relayConfig.
func TestDialStartBadInputs(t *testing.T) {
	t.Parallel()
	key, _ := testKeyPEM(t)
	if got := decodeReply(t, dialStart("127.0.0.1:2222", "workstation-a", "22", "not-a-key", "", "", nil, nil)); got["error"] == nil {
		t.Fatalf("dialStart(bad key) = %v, want an error", got)
	}
	if got := decodeReply(t, dialStart("127.0.0.1:2222", "workstation-a", "22", key, "not-a-host-key", "", nil, nil)); got["error"] == nil {
		t.Fatalf("dialStart(bad host key) = %v, want an error", got)
	}
}

// TestDialStatusEventJSON: pushed status events carry event:"status" alongside
// the route and resume link state, and closed events carry event:"closed" with
// an optional error.
func TestDialStatusEventJSON(t *testing.T) {
	t.Parallel()
	rt := link.Route{Kind: "direct", RTT: 12 * time.Millisecond}

	up := decodeReply(t, dialStatusEventJSON(rt, true, true, true, link.ReconnectStatus{}))
	down := decodeReply(t, dialStatusEventJSON(rt, true, false, true, link.ReconnectStatus{}))
	if up["event"] != "status" || down["event"] != "status" {
		t.Fatalf("status event missing event:\"status\": up=%v down=%v", up, down)
	}
	if up["link"] != "up" {
		t.Fatalf(`link up reply = %v, want "up"`, up)
	}
	if down["link"] != "down" {
		t.Fatalf(`link down reply = %v, want "down"`, down)
	}
	for _, key := range []string{"state", "route", "rtt_ms"} {
		if up[key] != down[key] {
			t.Fatalf("%s differs across a link flip: %v vs %v", key, up[key], down[key])
		}
	}
	if up["state"] != "ready" || up["route"] != "direct" || up["rtt_ms"] != float64(12) {
		t.Fatalf("ready reply = %v, want state/route/rtt_ms = ready/direct/12", up)
	}

	cases := map[string]map[string]any{
		"pending with a live link": {
			"event": "status", "state": "pending", "link": "up",
		},
		"route known, link unknown": {
			"event": "status", "state": "ready", "route": "relay", "rtt_ms": float64(0),
		},
	}
	got := decodeReply(t, dialStatusEventJSON(link.Route{}, false, true, true, link.ReconnectStatus{}))
	if !sameReply(got, cases["pending with a live link"]) {
		t.Fatalf("pending reply = %v, want %v", got, cases["pending with a live link"])
	}
	got = decodeReply(t, dialStatusEventJSON(link.Route{Kind: "relay"}, true, false, false, link.ReconnectStatus{}))
	if !sameReply(got, cases["route known, link unknown"]) {
		t.Fatalf("unknown-link reply = %v, want %v", got, cases["route known, link unknown"])
	}

	// Reconnect diagnostics appear only when link is down and Phase is non-empty.
	reconn := link.ReconnectStatus{Phase: "backoff", Attempt: 2, LastErr: "dial tcp: timeout"}
	gotDown := decodeReply(t, dialStatusEventJSON(rt, true, false, true, reconn))
	wantDown := map[string]any{
		"event":             "status",
		"state":             "ready",
		"route":             "direct",
		"rtt_ms":            float64(12),
		"link":              "down",
		"reconnect_phase":   "backoff",
		"reconnect_attempt": float64(2),
		"reconnect_error":   "dial tcp: timeout",
	}
	if !sameReply(gotDown, wantDown) {
		t.Fatalf("down+reconnect reply = %v, want %v", gotDown, wantDown)
	}
	gotDownNoErr := decodeReply(t, dialStatusEventJSON(rt, true, false, true, link.ReconnectStatus{Phase: "dial", Attempt: 1}))
	if _, hasErr := gotDownNoErr["reconnect_error"]; hasErr {
		t.Fatalf("unexpected reconnect_error when LastErr is empty: %v", gotDownNoErr)
	}
	if gotDownNoErr["reconnect_phase"] != "dial" || gotDownNoErr["reconnect_attempt"] != float64(1) {
		t.Fatalf("down+dial reply = %v, want phase=dial attempt=1", gotDownNoErr)
	}
	gotUpWithReconn := decodeReply(t, dialStatusEventJSON(rt, true, true, true, reconn))
	for _, k := range []string{"reconnect_phase", "reconnect_attempt", "reconnect_error"} {
		if _, exists := gotUpWithReconn[k]; exists {
			t.Fatalf("link=up reply must omit %s: %v", k, gotUpWithReconn)
		}
	}

	// Amp peer-relay includes "amp":true; non-amp peer-relay omits "amp".
	gotAmp := decodeReply(t, dialStatusEventJSON(link.Route{Kind: "peer-relay", RTT: 18 * time.Millisecond, Amp: true}, true, true, true, link.ReconnectStatus{}))
	if gotAmp["route"] != "peer-relay" || gotAmp["amp"] != true {
		t.Fatalf("amp status event = %v, want route=peer-relay amp=true", gotAmp)
	}
	gotNonAmp := decodeReply(t, dialStatusEventJSON(link.Route{Kind: "peer-relay", RTT: 18 * time.Millisecond, Amp: false}, true, true, true, link.ReconnectStatus{}))
	if gotNonAmp["route"] != "peer-relay" {
		t.Fatalf("non-amp status event = %v, want route=peer-relay", gotNonAmp)
	}
	if _, hasAmp := gotNonAmp["amp"]; hasAmp {
		t.Fatalf("non-amp status event must omit amp: %v", gotNonAmp)
	}

	cleanClosed := decodeReply(t, dialClosedEventJSON(nil))
	if !sameReply(cleanClosed, map[string]any{"event": "closed"}) {
		t.Fatalf("clean closed event = %v, want {event:closed}", cleanClosed)
	}
	cancelClosed := decodeReply(t, dialClosedEventJSON(context.Canceled))
	if !sameReply(cancelClosed, map[string]any{"event": "closed"}) {
		t.Fatalf("canceled closed event = %v, want {event:closed}", cancelClosed)
	}
	errClosed := decodeReply(t, dialClosedEventJSON(errors.New("target offline")))
	if !sameReply(errClosed, map[string]any{"event": "closed", "error": "target offline"}) {
		t.Fatalf("error closed event = %v, want {event:closed,error:target offline}", errClosed)
	}
}

type fakeDialSess struct {
	mu       sync.Mutex
	written  [][]byte
	writeErr error
	probes   int
	closed   bool
	cfg      bridge.Config
}

func (f *fakeDialSess) Probe() {
	f.mu.Lock()
	f.probes++
	f.mu.Unlock()
}

func (f *fakeDialSess) Write(p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return io.ErrClosedPipe
	}
	if f.writeErr != nil {
		return f.writeErr
	}
	if len(p) > 0 {
		f.written = append(f.written, append([]byte(nil), p...))
	}
	return nil
}

func (f *fakeDialSess) Close() error {
	f.mu.Lock()
	wasClosed := f.closed
	f.closed = true
	f.mu.Unlock()
	if !wasClosed && f.cfg.OnClose != nil {
		f.cfg.OnClose(context.Canceled)
	}
	return nil
}

// decodeDialID extracts the positive numeric dial session handle from a
// decoded dialStart reply.
func decodeDialID(t *testing.T, reply map[string]any) uint64 {
	t.Helper()
	raw, ok := reply["id"].(float64)
	if !ok || raw < 1 || float64(uint64(raw)) != raw {
		t.Fatalf("dialStart reply = %v, want positive integer {\"id\":N}", reply)
	}
	return uint64(raw)
}

// TestDialStartWriteStopAndEvents verifies the full in-process dial C-API
// lifecycle: numeric handle assignment, non-blocking write error codes (0/-1/-2),
// byte push, combined status push (route + link cached across callbacks),
// remote close push, and idempotent dialStop.
func TestDialStartWriteStopAndEvents(t *testing.T) {
	key, _ := testKeyPEM(t)

	origStart := dialStartSession
	t.Cleanup(func() { dialStartSession = origStart })

	var sess *fakeDialSess
	dialStartSession = func(cfg bridge.Config) (dialSession, error) {
		sess = &fakeDialSess{cfg: cfg}
		return sess, nil
	}

	var (
		mu     sync.Mutex
		chunks [][]byte
		events []string
	)
	reply := decodeReply(t, dialStart(
		"127.0.0.1:2222", "gpu.tunn", "22", key, "", "room-42",
		func(b []byte) bool {
			mu.Lock()
			chunks = append(chunks, append([]byte(nil), b...))
			mu.Unlock()
			return true
		},
		func(msg string) bool {
			mu.Lock()
			events = append(events, msg)
			mu.Unlock()
			return true
		},
	))
	id := decodeDialID(t, reply)
	if sess.cfg.Room != "room-42" {
		t.Fatalf("bridge.Config.Room = %q, want %q", sess.cfg.Room, "room-42")
	}

	// Writes: normal -> 0, empty -> 0, buffer full -> -2, unknown/zero ID -> -1.
	if rc := dialWrite(id, []byte("hello")); rc != 0 {
		t.Fatalf("dialWrite(hello) = %d, want 0", rc)
	}
	if rc := dialWrite(id, nil); rc != 0 {
		t.Fatalf("dialWrite(empty) = %d, want 0", rc)
	}
	if rc := dialWrite(0, []byte("x")); rc != -1 {
		t.Fatalf("dialWrite(0) = %d, want -1", rc)
	}
	if rc := dialWrite(999999, []byte("x")); rc != -1 {
		t.Fatalf("dialWrite(unknown) = %d, want -1", rc)
	}
	sess.mu.Lock()
	sess.writeErr = bridge.ErrWriteBufferFull
	sess.mu.Unlock()
	if rc := dialWrite(id, []byte("overflow")); rc != -2 {
		t.Fatalf("dialWrite(buffer full) = %d, want -2", rc)
	}
	sess.mu.Lock()
	sess.writeErr = nil
	sess.mu.Unlock()

	// Incoming bytes delivered via postBytes.
	if !sess.cfg.OnData([]byte("SSH-2.0-test\r\n")) {
		t.Fatal("OnData returned false, want true")
	}

	// Combined status push: OnLink before route -> pending+link; OnRoute -> ready+link; OnLink(false) -> ready+cached route+down;
	// OnReconnect while down -> includes reconnect_* fields; OnLink(true) -> clears reconnect_* fields; OnReconnect while up -> suppressed.
	sess.cfg.OnLink(true)
	sess.cfg.OnRoute(link.Route{Kind: "direct", RTT: 9 * time.Millisecond})
	sess.cfg.OnReconnect(link.ReconnectStatus{Phase: "dial", Attempt: 1}) // suppressed while link is up
	sess.cfg.OnLink(false)
	sess.cfg.OnReconnect(link.ReconnectStatus{Phase: "backoff", Attempt: 2, LastErr: "no route"})
	sess.cfg.OnLink(true)

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	gotChunks := append([][]byte(nil), chunks...)
	mu.Unlock()

	if len(gotChunks) != 1 || string(gotChunks[0]) != "SSH-2.0-test\r\n" {
		t.Fatalf("pushed chunks = %q, want [SSH-2.0-test\\r\\n]", gotChunks)
	}
	wantEvents := []map[string]any{
		{"event": "status", "state": "pending", "link": "up"},
		{"event": "status", "state": "ready", "route": "direct", "rtt_ms": float64(9), "link": "up"},
		{"event": "status", "state": "ready", "route": "direct", "rtt_ms": float64(9), "link": "down", "reconnect_phase": "dial", "reconnect_attempt": float64(1)},
		{"event": "status", "state": "ready", "route": "direct", "rtt_ms": float64(9), "link": "down", "reconnect_phase": "backoff", "reconnect_attempt": float64(2), "reconnect_error": "no route"},
		{"event": "status", "state": "ready", "route": "direct", "rtt_ms": float64(9), "link": "up"},
	}
	if len(gotEvents) != len(wantEvents) {
		t.Fatalf("events count = %d (%v), want %d", len(gotEvents), gotEvents, len(wantEvents))
	}
	for i, want := range wantEvents {
		got := decodeReply(t, gotEvents[i])
		if !sameReply(got, want) {
			t.Fatalf("event[%d] = %v, want %v", i, got, want)
		}
	}

	// Remote close unregisters the session and emits {"event":"closed","error":...}.
	sess.cfg.OnClose(errors.New("node offline"))
	if rc := dialWrite(id, []byte("after-close")); rc != -1 {
		t.Fatalf("dialWrite after remote close = %d, want -1", rc)
	}
	mu.Lock()
	lastEvt := decodeReply(t, events[len(events)-1])
	mu.Unlock()
	if !sameReply(lastEvt, map[string]any{"event": "closed", "error": "node offline"}) {
		t.Fatalf("last event = %v, want {event:closed,error:node offline}", lastEvt)
	}

	// Explicit dialStop is idempotent and suppresses close event emission.
	mu.Lock()
	events = nil
	mu.Unlock()
	reply2 := decodeReply(t, dialStart(
		"127.0.0.1:2222", "gpu.tunn", "22", key, "", "",
		func([]byte) bool { return true },
		func(msg string) bool {
			mu.Lock()
			events = append(events, msg)
			mu.Unlock()
			return true
		},
	))
	id2 := decodeDialID(t, reply2)
	dialStop(id2)
	dialStop(id2)
	if rc := dialWrite(id2, []byte("after-stop")); rc != -1 {
		t.Fatalf("dialWrite after dialStop = %d, want -1", rc)
	}
	mu.Lock()
	stopEvents := append([]string(nil), events...)
	mu.Unlock()
	if len(stopEvents) != 0 {
		t.Fatalf("events emitted after explicit dialStop = %v, want none", stopEvents)
	}
}

// TestDialStatusOrderingAndNoPostAfterClose proves OnRoute, OnLink, and OnClose
// serialize posting under statusMu: a concurrent OnRoute formatting link=down
// cannot be posted AFTER OnLink(true) posts link=up, and late OnRoute/OnLink
// calls after OnClose never emit another status event.
func TestDialStatusOrderingAndNoPostAfterClose(t *testing.T) {
	key, _ := testKeyPEM(t)

	origStart := dialStartSession
	t.Cleanup(func() { dialStartSession = origStart })

	var sess *fakeDialSess
	dialStartSession = func(cfg bridge.Config) (dialSession, error) {
		sess = &fakeDialSess{cfg: cfg}
		return sess, nil
	}

	var (
		mu            sync.Mutex
		events        []string
		pauseNextPost bool
		inRoutePost   = make(chan struct{}, 1)
		releaseRoute  = make(chan struct{})
	)
	reply := decodeReply(t, dialStart(
		"127.0.0.1:2222", "gpu.tunn", "22", key, "", "",
		func([]byte) bool { return true },
		func(msg string) bool {
			mu.Lock()
			shouldPause := pauseNextPost
			if shouldPause {
				pauseNextPost = false
			}
			mu.Unlock()
			if shouldPause {
				inRoutePost <- struct{}{}
				<-releaseRoute
			}
			mu.Lock()
			events = append(events, msg)
			mu.Unlock()
			return true
		},
	))
	id := decodeDialID(t, reply)
	defer dialStop(id)

	// Start with link=down.
	sess.cfg.OnLink(false)

	// Pause inside the next postString (from OnRoute) while a concurrent
	// OnLink(true) arrives. Because statusMu serializes format+post, OnLink(true)
	// must wait and post AFTER OnRoute, so the final delivered link is "up".
	linkEntering := make(chan struct{})
	origHook := dialBeforeOnLinkLock
	t.Cleanup(func() { dialBeforeOnLinkLock = origHook })
	dialBeforeOnLinkLock = func() {
		close(linkEntering)
	}

	mu.Lock()
	pauseNextPost = true
	mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sess.cfg.OnRoute(link.Route{Kind: "direct", RTT: 5 * time.Millisecond})
	}()

	select {
	case <-inRoutePost:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnRoute to enter postString")
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		sess.cfg.OnLink(true)
	}()

	select {
	case <-linkEntering:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnLink(true) to reach statusMu")
	}
	dialBeforeOnLinkLock = nil
	// Yield so OnLink(true) either blocks on statusMu (correct) or runs past
	// into postString (broken serialization) before releasing OnRoute.
	for range 100 {
		runtime.Gosched()
	}
	close(releaseRoute)
	wg.Wait()

	mu.Lock()
	lastBeforeClose := decodeReply(t, events[len(events)-1])
	mu.Unlock()
	if lastBeforeClose["event"] != "status" || lastBeforeClose["link"] != "up" || lastBeforeClose["route"] != "direct" {
		t.Fatalf("final status event = %v, want {event:status,route:direct,link:up}", lastBeforeClose)
	}

	// OnClose must seal status posting: late OnRoute / OnLink calls must not
	// emit anything after {"event":"closed"}.
	sess.cfg.OnClose(nil)
	mu.Lock()
	countAtClose := len(events)
	closeEvt := decodeReply(t, events[countAtClose-1])
	mu.Unlock()
	if !sameReply(closeEvt, map[string]any{"event": "closed"}) {
		t.Fatalf("close event = %v, want {event:closed}", closeEvt)
	}

	sess.cfg.OnRoute(link.Route{Kind: "relay"})
	sess.cfg.OnLink(false)
	mu.Lock()
	countAfterLate := len(events)
	mu.Unlock()
	if countAfterLate != countAtClose {
		t.Fatalf("status event posted after OnClose: got %d events, want %d", countAfterLate, countAtClose)
	}
}

type blockingCloseSess struct {
	cfg          bridge.Config
	closeStarted chan struct{}
	releaseClose chan struct{}
	closeDone    chan struct{}
}

func (b *blockingCloseSess) Write([]byte) error { return nil }
func (b *blockingCloseSess) Probe()             {}
func (b *blockingCloseSess) Close() error {
	close(b.closeStarted)
	<-b.releaseClose
	close(b.closeDone)
	return nil
}

// TestDialStopIsNonBlockingAndAbortsData verifies that dialStop returns
// immediately even when Session.Close blocks, marks OnData to abort without
// invoking postBytes, and runs Close asynchronously in the background.
func TestDialStopIsNonBlockingAndAbortsData(t *testing.T) {
	key, _ := testKeyPEM(t)

	origStart := dialStartSession
	t.Cleanup(func() { dialStartSession = origStart })

	var sess *blockingCloseSess
	dialStartSession = func(cfg bridge.Config) (dialSession, error) {
		sess = &blockingCloseSess{
			cfg:          cfg,
			closeStarted: make(chan struct{}),
			releaseClose: make(chan struct{}),
			closeDone:    make(chan struct{}),
		}
		return sess, nil
	}

	var dataCalls int
	reply := decodeReply(t, dialStart(
		"127.0.0.1:2222", "gpu.tunn", "22", key, "", "",
		func([]byte) bool {
			dataCalls++
			return true
		},
		func(string) bool { return true },
	))
	id := decodeDialID(t, reply)

	stopped := make(chan struct{})
	go func() {
		dialStop(id)
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("dialStop blocked waiting on Session.Close")
	}

	// Session is immediately unregistered and OnData aborts without calling postBytes.
	if rc := dialWrite(id, []byte("x")); rc != -1 {
		t.Fatalf("dialWrite after dialStop = %d, want -1", rc)
	}
	if sess.cfg.OnData([]byte("late")) {
		t.Fatal("OnData after dialStop returned true, want false")
	}
	if dataCalls != 0 {
		t.Fatalf("postBytes called %d times after dialStop, want 0", dataCalls)
	}

	// Close runs asynchronously in the background.
	select {
	case <-sess.closeStarted:
	case <-time.After(time.Second):
		t.Fatal("async Session.Close never started")
	}
	close(sess.releaseClose)
	select {
	case <-sess.closeDone:
	case <-time.After(time.Second):
		t.Fatal("async Session.Close did not finish after release")
	}
}

type stubRelayTransport struct {
	link.RelayTransport
}

// TestDialStartRelayTransportPort verifies that dialStart forwards the raw
// port argument to dialRelayTransport and places the returned transport into
// bridge.Config.Transport.
func TestDialStartRelayTransportPort(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	key, _ := testKeyPEM(t)

	origStart := dialStartSession
	origTransport := dialRelayTransport
	t.Cleanup(func() {
		dialStartSession = origStart
		dialRelayTransport = origTransport
	})

	var (
		gotClient *tnet.Client
		gotTarget string
		gotPort   string
		sentinel  *stubRelayTransport
		sess      *fakeDialSess
	)
	dialRelayTransport = func(c *tnet.Client, target, port string) link.RelayTransport {
		gotClient = c
		gotTarget = target
		gotPort = port
		return sentinel
	}
	dialStartSession = func(cfg bridge.Config) (dialSession, error) {
		sess = &fakeDialSess{cfg: cfg}
		return sess, nil
	}

	for _, wantPort := range []string{"2222", ""} {
		gotClient, gotTarget, gotPort, sess = nil, "", "", nil
		sentinel = &stubRelayTransport{}

		reply := decodeReply(t, dialStart(
			"127.0.0.1:2222", "gpu.tunn", wantPort, key, "", "room-42",
			nil, nil,
		))
		id := decodeDialID(t, reply)
		dialStop(id)

		if gotClient == nil {
			t.Fatalf("port %q: dialRelayTransport received nil *tnet.Client", wantPort)
		}
		if gotTarget != "gpu.tunn" {
			t.Fatalf("port %q: dialRelayTransport target = %q, want %q", wantPort, gotTarget, "gpu.tunn")
		}
		if gotPort != wantPort {
			t.Fatalf("port %q: dialRelayTransport port = %q, want %q", wantPort, gotPort, wantPort)
		}
		if sess == nil {
			t.Fatalf("port %q: dialStartSession was not called", wantPort)
		}
		if sess.cfg.Port != wantPort {
			t.Fatalf("port %q: bridge.Config.Port = %q, want %q", wantPort, sess.cfg.Port, wantPort)
		}
		if sess.cfg.Transport != sentinel {
			t.Fatalf("port %q: bridge.Config.Transport = %#v, want sentinel %p", wantPort, sess.cfg.Transport, sentinel)
		}
	}
}

// TestDialProbeSingleAndAll verifies dialProbe(id) targets one live session,
// dialProbe(0) probes every live session, and unknown/closed/stopped sessions
// are ignored safely.
func TestDialProbeSingleAndAll(t *testing.T) {
	key, _ := testKeyPEM(t)

	origStart := dialStartSession
	t.Cleanup(func() { dialStartSession = origStart })

	var created []*fakeDialSess
	dialStartSession = func(cfg bridge.Config) (dialSession, error) {
		s := &fakeDialSess{cfg: cfg}
		created = append(created, s)
		return s, nil
	}

	r1 := decodeReply(t, dialStart("127.0.0.1:2222", "a.tunn", "22", key, "", "", nil, nil))
	r2 := decodeReply(t, dialStart("127.0.0.1:2222", "b.tunn", "22", key, "", "", nil, nil))
	id1 := decodeDialID(t, r1)
	id2 := decodeDialID(t, r2)
	defer dialStop(id1)
	defer dialStop(id2)

	if len(created) != 2 {
		t.Fatalf("created %d sessions, want 2", len(created))
	}
	s1, s2 := created[0], created[1]

	// Single-session probe only wakes id1.
	dialProbe(id1)
	if s1.probes != 1 || s2.probes != 0 {
		t.Fatalf("after dialProbe(id1): probes = (%d, %d), want (1, 0)", s1.probes, s2.probes)
	}

	// Handle 0 probes all active sessions.
	dialProbe(0)
	if s1.probes != 2 || s2.probes != 1 {
		t.Fatalf("after dialProbe(0): probes = (%d, %d), want (2, 1)", s1.probes, s2.probes)
	}

	// Unknown id is a safe no-op.
	dialProbe(999999)
	if s1.probes != 2 || s2.probes != 1 {
		t.Fatalf("after dialProbe(unknown): probes = (%d, %d), want (2, 1)", s1.probes, s2.probes)
	}

	// Stopped/closed sessions are skipped by both dialProbe(id) and dialProbe(0).
	dialStop(id1)
	s2.cfg.OnClose(nil)
	dialProbe(id1)
	dialProbe(id2)
	dialProbe(0)
	if s1.probes != 2 || s2.probes != 1 {
		t.Fatalf("probed stopped/closed session: probes = (%d, %d), want (2, 1)", s1.probes, s2.probes)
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

// startTestSSHExecServer starts a local SSH server on 127.0.0.1:0 that accepts
// any client auth and delegates "exec" requests on session channels to onExec.
// Returning true from onExec closes the session channel; false continues reading
// requests on it.
func startTestSSHExecServer(t *testing.T, hostSigner ssh.Signer, onExec func(cmd string, ch ssh.Channel, req *ssh.Request) bool) string {
	t.Helper()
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

	addr := startTestSSHExecServer(t, hostSigner, func(cmd string, ch ssh.Channel, r *ssh.Request) bool {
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

	addr := startTestSSHExecServer(t, hostSigner, func(cmd string, ch ssh.Channel, r *ssh.Request) bool {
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
