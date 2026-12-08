package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/dialbridge"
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
	if got := decodeReply(t, dialStart("127.0.0.1:2222", "workstation-a", "22", "dev", "not-a-key", "", nil, nil)); got["error"] == nil {
		t.Fatalf("dialStart(bad key) = %v, want an error", got)
	}
	if got := decodeReply(t, dialStart("127.0.0.1:2222", "workstation-a", "22", "dev", key, "not-a-host-key", nil, nil)); got["error"] == nil {
		t.Fatalf("dialStart(bad host key) = %v, want an error", got)
	}
}

// TestDialStatusEventJSON: pushed status events carry event:"status" alongside
// the route and resume link state, and closed events carry event:"closed" with
// an optional error.
func TestDialStatusEventJSON(t *testing.T) {
	rt := dial.Route{Kind: "direct", RTT: 12 * time.Millisecond}

	up := decodeReply(t, dialStatusEventJSON(rt, true, true, true, dial.ReconnectStatus{}))
	down := decodeReply(t, dialStatusEventJSON(rt, true, false, true, dial.ReconnectStatus{}))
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
	got := decodeReply(t, dialStatusEventJSON(dial.Route{}, false, true, true, dial.ReconnectStatus{}))
	if !sameReply(got, cases["pending with a live link"]) {
		t.Fatalf("pending reply = %v, want %v", got, cases["pending with a live link"])
	}
	got = decodeReply(t, dialStatusEventJSON(dial.Route{Kind: "relay"}, true, false, false, dial.ReconnectStatus{}))
	if !sameReply(got, cases["route known, link unknown"]) {
		t.Fatalf("unknown-link reply = %v, want %v", got, cases["route known, link unknown"])
	}

	// Reconnect diagnostics appear only when link is down and Phase is non-empty.
	reconn := dial.ReconnectStatus{Phase: "backoff", Attempt: 2, LastErr: "dial tcp: timeout"}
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
	gotDownNoErr := decodeReply(t, dialStatusEventJSON(rt, true, false, true, dial.ReconnectStatus{Phase: "dial", Attempt: 1}))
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
	cfg      dialbridge.Config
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

// TestDialStartWriteStopAndEvents verifies the full in-process dial C-API
// lifecycle: opaque ID assignment, non-blocking write error codes (0/-1/-2),
// byte push, combined status push (route + link cached across callbacks),
// remote close push, and idempotent dialStop.
func TestDialStartWriteStopAndEvents(t *testing.T) {
	key, _ := testKeyPEM(t)

	origStart := dialStartSession
	t.Cleanup(func() { dialStartSession = origStart })

	var sess *fakeDialSess
	dialStartSession = func(cfg dialbridge.Config) (dialSession, error) {
		sess = &fakeDialSess{cfg: cfg}
		return sess, nil
	}

	var (
		mu     sync.Mutex
		chunks [][]byte
		events []string
	)
	reply := decodeReply(t, dialStart(
		"127.0.0.1:2222", "gpu.tunn", "22", "tunn", key, "",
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
	id, _ := reply["id"].(string)
	if !strings.HasPrefix(id, "d") {
		t.Fatalf("dialStart reply = %v, want {\"id\":\"d...\"}", reply)
	}

	// Writes: normal -> 0, empty -> 0, buffer full -> -2, unknown ID -> -1.
	if rc := dialWrite(id, []byte("hello")); rc != 0 {
		t.Fatalf("dialWrite(hello) = %d, want 0", rc)
	}
	if rc := dialWrite(id, nil); rc != 0 {
		t.Fatalf("dialWrite(empty) = %d, want 0", rc)
	}
	if rc := dialWrite("d999999", []byte("x")); rc != -1 {
		t.Fatalf("dialWrite(unknown) = %d, want -1", rc)
	}
	sess.mu.Lock()
	sess.writeErr = dialbridge.ErrWriteBufferFull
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
	sess.cfg.OnRoute(dial.Route{Kind: "direct", RTT: 9 * time.Millisecond})
	sess.cfg.OnReconnect(dial.ReconnectStatus{Phase: "dial", Attempt: 1}) // suppressed while link is up
	sess.cfg.OnLink(false)
	sess.cfg.OnReconnect(dial.ReconnectStatus{Phase: "backoff", Attempt: 2, LastErr: "no route"})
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
		"127.0.0.1:2222", "gpu.tunn", "22", "tunn", key, "",
		func([]byte) bool { return true },
		func(msg string) bool {
			mu.Lock()
			events = append(events, msg)
			mu.Unlock()
			return true
		},
	))
	id2, _ := reply2["id"].(string)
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
	dialStartSession = func(cfg dialbridge.Config) (dialSession, error) {
		sess = &fakeDialSess{cfg: cfg}
		return sess, nil
	}

	var (
		mu              sync.Mutex
		events          []string
		pauseNextPost   bool
		inRoutePost     = make(chan struct{}, 1)
		releaseRoute    = make(chan struct{})
	)
	reply := decodeReply(t, dialStart(
		"127.0.0.1:2222", "gpu.tunn", "22", "tunn", key, "",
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
	id, _ := reply["id"].(string)
	defer dialStop(id)

	// Start with link=down.
	sess.cfg.OnLink(false)

	// Pause inside the next postString (from OnRoute) while a concurrent
	// OnLink(true) arrives. Because statusMu serializes format+post, OnLink(true)
	// must wait and post AFTER OnRoute, so the final delivered link is "up".
	mu.Lock()
	pauseNextPost = true
	mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sess.cfg.OnRoute(dial.Route{Kind: "direct", RTT: 5 * time.Millisecond})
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

	// Give OnLink(true) time to contend on statusMu before releasing OnRoute.
	time.Sleep(25 * time.Millisecond)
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

	sess.cfg.OnRoute(dial.Route{Kind: "relay"})
	sess.cfg.OnLink(false)
	mu.Lock()
	countAfterLate := len(events)
	mu.Unlock()
	if countAfterLate != countAtClose {
		t.Fatalf("status event posted after OnClose: got %d events, want %d", countAfterLate, countAtClose)
	}
}

type blockingCloseSess struct {
	cfg          dialbridge.Config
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
	dialStartSession = func(cfg dialbridge.Config) (dialSession, error) {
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
		"127.0.0.1:2222", "gpu.tunn", "22", "tunn", key, "",
		func([]byte) bool {
			dataCalls++
			return true
		},
		func(string) bool { return true },
	))
	id, _ := reply["id"].(string)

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

// TestDialProbeSingleAndAll verifies dialProbe(id) targets one live session,
// dialProbe("") probes every live session, and unknown/closed/stopped sessions
// are ignored safely.
func TestDialProbeSingleAndAll(t *testing.T) {
	key, _ := testKeyPEM(t)

	origStart := dialStartSession
	t.Cleanup(func() { dialStartSession = origStart })

	var created []*fakeDialSess
	dialStartSession = func(cfg dialbridge.Config) (dialSession, error) {
		s := &fakeDialSess{cfg: cfg}
		created = append(created, s)
		return s, nil
	}

	r1 := decodeReply(t, dialStart("127.0.0.1:2222", "a.tunn", "22", "tunn", key, "", nil, nil))
	r2 := decodeReply(t, dialStart("127.0.0.1:2222", "b.tunn", "22", "tunn", key, "", nil, nil))
	id1, _ := r1["id"].(string)
	id2, _ := r2["id"].(string)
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

	// Empty id probes all active sessions.
	dialProbe("")
	if s1.probes != 2 || s2.probes != 1 {
		t.Fatalf("after dialProbe(\"\"): probes = (%d, %d), want (2, 1)", s1.probes, s2.probes)
	}

	// Unknown id is a safe no-op.
	dialProbe("d-unknown")
	if s1.probes != 2 || s2.probes != 1 {
		t.Fatalf("after dialProbe(unknown): probes = (%d, %d), want (2, 1)", s1.probes, s2.probes)
	}

	// Stopped/closed sessions are skipped by both dialProbe(id) and dialProbe("").
	dialStop(id1)
	s2.cfg.OnClose(nil)
	dialProbe(id1)
	dialProbe(id2)
	dialProbe("")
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

// TestFFIExportsSSOT verifies that cmd/libtunn/export.go is the single source
// of truth for every exported tunn_* C symbol and that all derived iOS linker
// files, Xcode build wiring, and Dart FFI bindings match it strictly without
// drift. Runs under both CGO_ENABLED=0 and CGO_ENABLED=1.
func TestFFIExportsSSOT(t *testing.T) {
	goSyms := parseGoFFIExports(t, ".")
	repoRoot := filepath.Join("..", "..")

	t.Run("tunn-exports.txt", func(t *testing.T) {
		path := filepath.Join(repoRoot, "flutter", "ios", "Runner", "tunn-exports.txt")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var got []string
		seen := make(map[string]bool)
		for lineNo, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if !strings.HasPrefix(line, "_") {
				t.Errorf("%s:%d: expected leading underscore, got %q (run `make ffi-exports`)", path, lineNo+1, line)
				continue
			}
			sym := strings.TrimPrefix(line, "_")
			if seen[sym] {
				t.Errorf("%s:%d: duplicate symbol %q (run `make ffi-exports`)", path, lineNo+1, sym)
				continue
			}
			seen[sym] = true
			got = append(got, sym)
		}
		assertExactSortedSymbols(t, "flutter/ios/Runner/tunn-exports.txt", goSyms, got, "run `make ffi-exports`")
	})

	t.Run("TunnExports.xcconfig", func(t *testing.T) {
		path := filepath.Join(repoRoot, "flutter", "ios", "Flutter", "TunnExports.xcconfig")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v (run `make ffi-exports`)", path, err)
		}
		var ldflagsLine string
		for lineNo, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "//") {
				continue
			}
			if strings.Contains(line, "OTHER_LDFLAGS") {
				t.Fatalf("%s:%d: must not define OTHER_LDFLAGS directly (would leak into app extensions): %q", path, lineNo+1, line)
			}
			if strings.HasPrefix(line, "TUNN_EXPORT_LDFLAGS") {
				if ldflagsLine != "" {
					t.Fatalf("%s:%d: duplicate TUNN_EXPORT_LDFLAGS definition (run `make ffi-exports`)", path, lineNo+1)
				}
				ldflagsLine = line
				continue
			}
			t.Errorf("%s:%d: unexpected directive %q (run `make ffi-exports`)", path, lineNo+1, line)
		}
		if ldflagsLine == "" {
			t.Fatalf("%s: missing TUNN_EXPORT_LDFLAGS assignment (run `make ffi-exports`)", path)
		}
		key, val, ok := strings.Cut(ldflagsLine, "=")
		if !ok || strings.TrimSpace(key) != "TUNN_EXPORT_LDFLAGS" {
			t.Fatalf("%s: malformed assignment %q (run `make ffi-exports`)", path, ldflagsLine)
		}
		var got []string
		seen := make(map[string]bool)
		for _, tok := range strings.Fields(val) {
			if !strings.HasPrefix(tok, "-Wl,-u,_") {
				t.Errorf("%s: unexpected linker flag %q, want -Wl,-u,_<sym> (run `make ffi-exports`)", path, tok)
				continue
			}
			sym := strings.TrimPrefix(tok, "-Wl,-u,_")
			if seen[sym] {
				t.Errorf("%s: duplicate flag for symbol %q (run `make ffi-exports`)", path, sym)
				continue
			}
			seen[sym] = true
			got = append(got, sym)
		}
		assertExactSortedSymbols(t, "flutter/ios/Flutter/TunnExports.xcconfig", goSyms, got, "run `make ffi-exports`")
	})

	t.Run("DebugAndReleaseXcconfig", func(t *testing.T) {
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
		path := filepath.Join(repoRoot, "flutter", "ios", "Runner.xcodeproj", "project.pbxproj")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		src := string(data)
		if n := strings.Count(src, "-Wl,-u,_tunn_"); n != 0 {
			t.Errorf("%s: found %d hardcoded -Wl,-u,_tunn_ entries; use $(TUNN_EXPORT_LDFLAGS) from TunnExports.xcconfig instead", path, n)
		}
		if n := strings.Count(src, `"$(TUNN_EXPORT_LDFLAGS)"`); n != 6 {
			t.Errorf("%s: found %d \"$(TUNN_EXPORT_LDFLAGS)\" references, want 6 (Runner Debug/Release/Profile x iphoneos/iphonesimulator)", path, n)
		}
		if n := strings.Count(src, `exported_symbols_list,$(PROJECT_DIR)/Runner/tunn-exports.txt`); n != 6 {
			t.Errorf("%s: found %d exported_symbols_list references, want 6", path, n)
		}
	})

	t.Run("DartFFIBindings", func(t *testing.T) {
		nativeDir := filepath.Join(repoRoot, "flutter", "lib", "core", "native")
		knownBindings := map[string]bool{
			"tunn_dial_library.dart":  true,
			"tunn_socks_library.dart": true,
			"tunn_dylib_loader.dart":  true,
		}
		anyLookupRe := regexp.MustCompile(`\blookup(?:Function\b|\s*<)`)

		entries, err := os.ReadDir(nativeDir)
		if err != nil {
			t.Fatalf("read %s: %v", nativeDir, err)
		}
		seenFiles := make(map[string]bool)
		seenSyms := make(map[string]string)
		var dartSyms []string

		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".dart") {
				continue
			}
			name := entry.Name()
			path := filepath.Join(nativeDir, name)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			stripped := stripDartComments(string(data))
			if !knownBindings[name] {
				if anyLookupRe.MatchString(stripped) {
					t.Errorf("%s: unexpected FFI lookupFunction/lookup< outside known binding files; register it in TestFFIExportsSSOT", path)
				}
				continue
			}
			seenFiles[name] = true
			syms := extractDartFFILookups(stripped)
			if len(syms) == 0 {
				t.Errorf("%s: expected at least one FFI symbol lookup, found 0", path)
			}
			for _, sym := range syms {
				if prevFile, dup := seenSyms[sym]; dup {
					t.Errorf("duplicate Dart FFI lookup for %q in %s (already bound in %s)", sym, name, prevFile)
					continue
				}
				seenSyms[sym] = name
				dartSyms = append(dartSyms, sym)
			}
		}

		for name := range knownBindings {
			if !seenFiles[name] {
				t.Errorf("expected Dart FFI binding file %s is missing under %s", name, nativeDir)
			}
		}

		slices.Sort(dartSyms)
		assertExactSortedSymbols(
			t,
			"Dart FFI bindings (flutter/lib/core/native/)",
			goSyms,
			dartSyms,
			"keep Dart bindings and cmd/libtunn/export.go in sync (and run `make ffi-exports`)",
		)
	})
}

func parseGoFFIExports(t *testing.T, dir string) []string {
	t.Helper()
	exportPath := filepath.Join(dir, "export.go")
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, exportPath, nil, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", exportPath, err)
	}

	funcDocs := make(map[*ast.CommentGroup]*ast.FuncDecl)
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Doc != nil {
			funcDocs[fn.Doc] = fn
		}
	}

	seen := make(map[string]token.Pos)
	var syms []string
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			sym, isDir, err := parseTestExportComment(c.Text)
			if !isDir {
				continue
			}
			pos := fset.Position(c.Pos())
			if err != nil {
				t.Fatalf("%s: %v", pos, err)
			}
			fn, ok := funcDocs[cg]
			if !ok {
				t.Fatalf("%s: //export %s must be attached to a function declaration", pos, sym)
			}
			if fn.Recv != nil {
				t.Fatalf("%s: //export %s cannot be attached to a method", pos, sym)
			}
			if fn.Name.Name != sym {
				t.Fatalf("%s: //export %s does not match function name %s", pos, sym, fn.Name.Name)
			}
			if prev, dup := seen[sym]; dup {
				t.Fatalf("%s: duplicate //export %s (previous at %s)", pos, sym, fset.Position(prev))
			}
			seen[sym] = c.Pos()
			syms = append(syms, sym)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "export.go" || name == "gen_exports.go" {
			continue
		}
		otherFset := token.NewFileSet()
		otherPath := filepath.Join(dir, name)
		other, err := parser.ParseFile(otherFset, otherPath, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", otherPath, err)
		}
		for _, cg := range other.Comments {
			for _, c := range cg.List {
				if _, isDir, _ := parseTestExportComment(c.Text); isDir {
					t.Errorf("%s: unexpected //export directive outside export.go", otherFset.Position(c.Pos()))
				}
			}
		}
	}

	if len(syms) == 0 {
		t.Fatalf("no //export symbols found in %s", exportPath)
	}
	slices.Sort(syms)
	return syms
}

func parseTestExportComment(text string) (sym string, isDirective bool, err error) {
	if text == "//export" {
		return "", true, fmt.Errorf("empty //export directive")
	}
	if !strings.HasPrefix(text, "//export ") && !strings.HasPrefix(text, "//export\t") {
		return "", false, nil
	}
	rest := strings.TrimSpace(strings.TrimPrefix(text, "//export"))
	if rest == "" {
		return "", true, fmt.Errorf("empty //export directive")
	}
	fields := strings.Fields(rest)
	if len(fields) != 1 {
		return "", true, fmt.Errorf("malformed //export directive %q: expected a single symbol name", text)
	}
	sym = fields[0]
	if !strings.HasPrefix(sym, "tunn_") || len(sym) <= len("tunn_") {
		return "", true, fmt.Errorf("invalid //export symbol %q: must start with tunn_", sym)
	}
	for i := 0; i < len(sym); i++ {
		c := sym[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return "", true, fmt.Errorf("invalid //export symbol %q: non-identifier character %q", sym, c)
		}
	}
	return sym, true, nil
}

func assertExactSortedSymbols(t *testing.T, target string, want, got []string, hint string) {
	t.Helper()
	wantSet := make(map[string]bool, len(want))
	for _, s := range want {
		wantSet[s] = true
	}
	gotSet := make(map[string]bool, len(got))
	for _, s := range got {
		gotSet[s] = true
	}
	var missing, extra []string
	for _, s := range want {
		if !gotSet[s] {
			missing = append(missing, s)
		}
	}
	for _, s := range got {
		if !wantSet[s] {
			extra = append(extra, s)
		}
	}
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("%s drifted from cmd/libtunn/export.go: missing=%v extra=%v (%s)", target, missing, extra, hint)
	}
	if !slices.Equal(want, got) {
		t.Fatalf("%s symbols are not in sorted order:\n got: %v\nwant: %v\n(%s)", target, got, want, hint)
	}
}

// stripDartComments removes Dart // line comments and /* ... */ (including
// nested) block comments while preserving string literals.
func stripDartComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	n := len(src)
	for i := 0; i < n; {
		// Raw string literal: r'...', r"...", r'''...''', r"""..."""
		// Ensure 'r' is not the tail of an identifier (e.g. foo_r).
		if src[i] == 'r' && (i == 0 || !isDartIdentChar(src[i-1])) && i+1 < n && (src[i+1] == '\'' || src[i+1] == '"') {
			q := src[i+1]
			triple := i+3 < n && src[i+2] == q && src[i+3] == q
			b.WriteByte(src[i])
			i++
			i = copyDartString(&b, src, i, q, triple, true)
			continue
		}
		// Regular string literal: '...', "...", '''...''', """..."""
		if src[i] == '\'' || src[i] == '"' {
			q := src[i]
			triple := i+2 < n && src[i+1] == q && src[i+2] == q
			i = copyDartString(&b, src, i, q, triple, false)
			continue
		}
		// Line comment: // ... \n
		if src[i] == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment (Dart allows nesting): /* ... */
		if src[i] == '/' && i+1 < n && src[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if src[i] == '/' && i+1 < n && src[i+1] == '*' {
					depth++
					i += 2
				} else if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(src[i])
		i++
	}
	return b.String()
}

func isDartIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$'
}

// extractDartFFILookups scans comment-stripped Dart source for
// `lookup<...>('sym')` and `lookupFunction<...>('sym')` calls, supporting
// nested generic type arguments (e.g. NativeFunction<Void Function(...)>).
func extractDartFFILookups(src string) []string {
	startRe := regexp.MustCompile(`\blookup(?:Function)?\s*<`)
	symRe := regexp.MustCompile(`^\s*\(\s*(['"])([A-Za-z_][A-Za-z0-9_]*)(['"])`)
	var syms []string
	for _, loc := range startRe.FindAllStringIndex(src, -1) {
		i := loc[1] // byte right after '<'
		depth := 1
		for i < len(src) && depth > 0 {
			switch src[i] {
			case '<':
				depth++
			case '>':
				depth--
			}
			i++
		}
		if depth != 0 {
			continue
		}
		if m := symRe.FindStringSubmatch(src[i:]); m != nil && m[1] == m[3] {
			syms = append(syms, m[2])
		}
	}
	return syms
}

func copyDartString(b *strings.Builder, src string, i int, quote byte, triple, raw bool) int {
	n := len(src)
	delimLen := 1
	if triple {
		delimLen = 3
	}
	b.WriteString(src[i : i+delimLen])
	i += delimLen
	for i < n {
		if !raw && src[i] == '\\' && i+1 < n {
			b.WriteString(src[i : i+2])
			i += 2
			continue
		}
		if triple {
			if i+2 < n && src[i] == quote && src[i+1] == quote && src[i+2] == quote {
				b.WriteString(src[i : i+3])
				return i + 3
			}
		} else if src[i] == quote {
			b.WriteByte(src[i])
			return i + 1
		}
		b.WriteByte(src[i])
		i++
	}
	return n
}

// TestExportUsesCGoString ensures export.go routes C string conversions
// through cGoString rather than calling C.GoString directly at export sites.
func TestExportUsesCGoString(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("export.go")
	if err != nil {
		t.Fatalf("read export.go: %v", err)
	}
	if n := strings.Count(string(src), "C.GoString("); n != 1 {
		t.Fatalf("export.go has %d C.GoString( calls, want 1 (inside cGoString)", n)
	}
}
