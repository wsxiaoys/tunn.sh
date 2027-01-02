package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
)

// sshTestEvent records one ordered push onto the simulated Dart SendPort.
type sshTestEvent struct {
	bytes []byte
	msg   string
}

type sshEventCollector struct {
	mu     sync.Mutex
	events []sshTestEvent
	notify chan struct{}
}

func newSSHEventCollector() *sshEventCollector {
	return &sshEventCollector{
		notify: make(chan struct{}, 64),
	}
}

func (c *sshEventCollector) postBytes(b []byte) bool {
	c.mu.Lock()
	c.events = append(c.events, sshTestEvent{bytes: append([]byte(nil), b...)})
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
	return true
}

func (c *sshEventCollector) postString(s string) bool {
	c.mu.Lock()
	c.events = append(c.events, sshTestEvent{msg: s})
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
	return true
}

func (c *sshEventCollector) snapshot() []sshTestEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]sshTestEvent, len(c.events))
	copy(out, c.events)
	return out
}

func (c *sshEventCollector) waitFor(t *testing.T, timeout time.Duration, pred func([]sshTestEvent) bool) []sshTestEvent {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		ev := c.snapshot()
		if pred(ev) {
			return ev
		}
		select {
		case <-c.notify:
		case <-deadline.C:
			t.Fatalf("timed out waiting for SSH event; saw %d events: %+v", len(ev), ev)
		}
	}
}

func (c *sshEventCollector) waitForEventName(t *testing.T, name string, timeout time.Duration) map[string]any {
	t.Helper()
	var found map[string]any
	c.waitFor(t, timeout, func(evs []sshTestEvent) bool {
		for _, e := range evs {
			if e.msg == "" {
				continue
			}
			var m map[string]any
			if json.Unmarshal([]byte(e.msg), &m) == nil && m["event"] == name {
				found = m
				return true
			}
		}
		return false
	})
	return found
}

func (c *sshEventCollector) allStdout() string {
	var b bytes.Buffer
	for _, e := range c.snapshot() {
		if len(e.bytes) > 0 {
			b.Write(e.bytes)
		}
	}
	return b.String()
}

type recordedWindowChange struct {
	cols int
	rows int
}

type recordedPTYRequest struct {
	name      string
	wantReply bool
	payload   []byte
}

type testSingleConnListener struct {
	conn   net.Conn
	closed <-chan struct{}
	once   sync.Once
}

func (l *testSingleConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { c = l.conn })
	if c != nil {
		return c, nil
	}
	<-l.closed
	return nil, net.ErrClosed
}

func (l *testSingleConnListener) Close() error   { return nil }
func (l *testSingleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

// fakeSSHServer is a deterministic in-process golang.org/x/crypto/ssh server
// supporting PTY + env policy + window-change recording, exec, and tunn.ctrl:0.
type fakeSSHServer struct {
	t           *testing.T
	hostSigner  ssh.Signer
	hostKeyLine string

	acceptInitialTab bool
	acceptKeepSize   bool
	rejectCtrl       bool
	blockResizeCh    chan struct{} // if non-nil, first window-change waits on this
	resizeEntered    chan struct{} // signaled when first window-change blocks on blockResizeCh
	blockExecCh      chan struct{} // if non-nil, exec "sleep" waits on this

	mu                  sync.Mutex
	allowedKeys         map[string]bool
	ptyTerm             string
	ptyCols             int
	ptyRows             int
	acceptedEnvs        map[string]string
	windowChanges       []recordedWindowChange
	resizeNotif         chan struct{}
	ctrlClosed          chan struct{}
	sessionClosed       chan struct{}
	streamLocalClosed   chan struct{}
	streamLocalOpens    atomic.Int64
	streamLocalHandler  http.Handler
	streamLocalOpenHook func(socketPath string) bool // optional: blocks before Accept; return false to reject
	sessionOpenHook     func() bool                  // optional: blocks before Accept; return false to reject
	ctrlOpenHook        func() bool                  // optional: blocks before Accept; return false to reject
	resizeHook          func(cols, rows int)         // optional: runs on each window-change
	ptyRequests         []recordedPTYRequest
	ptyWireEvents       []string
	ptyReqNotif         chan struct{}
	selectReplyFn       func(unit string) bool
	shellExitCh         chan int // send exit code to finish active PTY shell
	shellStarted        chan struct{}
	shellStderr         []byte
	shellBanner         []byte

	activeConns sync.WaitGroup
}

func newFakeSSHServer(t *testing.T, allowedPubKeys ...ssh.PublicKey) *fakeSSHServer {
	t.Helper()
	hostPEM, hostPubLine := testKeyPEM(t)
	hostSigner, err := ssh.ParsePrivateKey([]byte(hostPEM))
	if err != nil {
		t.Fatalf("parse host signer: %v", err)
	}
	allowed := make(map[string]bool, len(allowedPubKeys))
	for _, k := range allowedPubKeys {
		allowed[string(k.Marshal())] = true
	}
	return &fakeSSHServer{
		t:                 t,
		hostSigner:        hostSigner,
		hostKeyLine:       hostPubLine,
		acceptInitialTab:  true,
		acceptKeepSize:    true,
		allowedKeys:       allowed,
		acceptedEnvs:      map[string]string{},
		resizeNotif:       make(chan struct{}, 32),
		resizeEntered:     make(chan struct{}, 1),
		ctrlClosed:        make(chan struct{}, 32),
		sessionClosed:     make(chan struct{}, 32),
		streamLocalClosed: make(chan struct{}, 32),
		ptyReqNotif:       make(chan struct{}, 32),
		shellExitCh:       make(chan int, 1),
		shellStarted:      make(chan struct{}, 4),
	}
}

func (s *fakeSSHServer) dialPair() net.Conn {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.t.Fatalf("listen loopback: %v", err)
	}
	s.activeConns.Add(1)
	go func() {
		defer s.activeConns.Done()
		defer func() { _ = ln.Close() }()
		c2, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		s.serveConn(c2)
	}()
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		s.t.Fatalf("dial loopback: %v", err)
	}
	return c1
}

func (s *fakeSSHServer) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.Lock()
			ok := s.allowedKeys[string(key.Marshal())]
			s.mu.Unlock()
			if !ok {
				return nil, errors.New("unauthorized public key")
			}
			return &ssh.Permissions{}, nil
		},
	}
	cfg.AddHostKey(s.hostSigner)

	sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sc.Close() }()
	go ssh.DiscardRequests(reqs)

	for newCh := range chans {
		switch newCh.ChannelType() {
		case "session":
			s.mu.Lock()
			hook := s.sessionOpenHook
			s.mu.Unlock()
			if hook != nil && !hook() {
				_ = newCh.Reject(ssh.Prohibited, "session rejected")
				continue
			}
			ch, chReqs, err := newCh.Accept()
			if err != nil {
				continue
			}
			go s.handleSession(ch, chReqs)
		case "direct-tcpip":
			var d struct {
				Host       string
				Port       uint32
				OriginAddr string
				OriginPort uint32
			}
			if err := ssh.Unmarshal(newCh.ExtraData(), &d); err != nil {
				_ = newCh.Reject(ssh.Prohibited, "bad direct-tcpip")
				continue
			}
			if d.Host != "tunn.ctrl" || d.Port != 0 || s.rejectCtrl {
				_ = newCh.Reject(ssh.Prohibited, "ctrl rejected")
				continue
			}
			s.mu.Lock()
			hook := s.ctrlOpenHook
			s.mu.Unlock()
			if hook != nil && !hook() {
				_ = newCh.Reject(ssh.Prohibited, "ctrl rejected late")
				continue
			}
			ch, chReqs, err := newCh.Accept()
			if err != nil {
				continue
			}
			go ssh.DiscardRequests(chReqs)
			go s.handleCtrl(ch)
		case "direct-streamlocal@openssh.com":
			var d sshDirectStreamLocal
			if err := ssh.Unmarshal(newCh.ExtraData(), &d); err != nil {
				_ = newCh.Reject(ssh.ConnectionFailed, "bad direct-streamlocal")
				continue
			}
			s.mu.Lock()
			hook := s.streamLocalOpenHook
			handler := s.streamLocalHandler
			s.mu.Unlock()
			if hook != nil {
				if !hook(d.SocketPath) {
					_ = newCh.Reject(ssh.Prohibited, "direct-streamlocal rejected")
					continue
				}
			} else if d.SocketPath != sshDefaultUnixHTTPSocket {
				_ = newCh.Reject(ssh.Prohibited, "direct-streamlocal restricted to daemon.sock")
				continue
			}
			ch, chReqs, err := newCh.Accept()
			if err != nil {
				continue
			}
			s.streamLocalOpens.Add(1)
			go ssh.DiscardRequests(chReqs)
			go s.handleStreamLocal(ch, d.SocketPath, handler)
		default:
			_ = newCh.Reject(ssh.UnknownChannelType, "unsupported")
		}
	}
}

func (s *fakeSSHServer) handleStreamLocal(ch ssh.Channel, sock string, handler http.Handler) {
	cc := newSSHChannelConn(ch, sock)
	defer func() {
		_ = cc.Close()
		<-cc.readDone
		select {
		case s.streamLocalClosed <- struct{}{}:
		default:
		}
	}()
	if handler == nil {
		handler = http.NotFoundHandler()
	}
	srv := &http.Server{
		Handler:  handler,
		ErrorLog: log.New(io.Discard, "", 0),
	}
	_ = srv.Serve(&testSingleConnListener{conn: cc, closed: cc.closed})
}

func (s *fakeSSHServer) handleCtrl(ch ssh.Channel) {
	defer func() {
		_ = ch.Close()
		select {
		case s.ctrlClosed <- struct{}{}:
		default:
		}
	}()
	sc := bufio.NewScanner(ch)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		var req map[string]any
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_, _ = fmt.Fprintf(ch, "{\"error\":\"bad json\"}\n")
			continue
		}
		reply := map[string]any{"ok": true, "echo_op": req["op"]}
		b, _ := json.Marshal(reply)
		_, _ = fmt.Fprintf(ch, "%s\n", b)
	}
}

func (s *fakeSSHServer) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer func() {
		_ = ch.Close()
		select {
		case s.sessionClosed <- struct{}{}:
		default:
		}
	}()
	firstResize := true
	for req := range reqs {
		switch req.Type {
		case "env":
			var kv struct{ Name, Value string }
			if ssh.Unmarshal(req.Payload, &kv) != nil {
				_ = req.Reply(false, nil)
				continue
			}
			accept := false
			switch kv.Name {
			case "TUNN_INITIAL_TAB":
				accept = s.acceptInitialTab
			case "TUNN_KEEP_SIZE":
				accept = s.acceptKeepSize
			}
			if accept {
				s.mu.Lock()
				s.acceptedEnvs[kv.Name] = kv.Value
				s.mu.Unlock()
			}
			_ = req.Reply(accept, nil)

		case "pty-req":
			var pty struct {
				Term  string
				Cols  uint32
				Rows  uint32
				PxW   uint32
				PxH   uint32
				Modes string
			}
			if ssh.Unmarshal(req.Payload, &pty) != nil {
				_ = req.Reply(false, nil)
				continue
			}
			s.mu.Lock()
			s.ptyTerm = pty.Term
			s.ptyCols = int(pty.Cols)
			s.ptyRows = int(pty.Rows)
			s.mu.Unlock()
			_ = req.Reply(true, nil)

		case "window-change":
			var wc struct{ Cols, Rows, PxW, PxH uint32 }
			if ssh.Unmarshal(req.Payload, &wc) == nil {
				if firstResize && s.blockResizeCh != nil {
					firstResize = false
					select {
					case s.resizeEntered <- struct{}{}:
					default:
					}
					<-s.blockResizeCh
				}
				s.mu.Lock()
				rHook := s.resizeHook
				s.mu.Unlock()
				if rHook != nil {
					rHook(int(wc.Cols), int(wc.Rows))
				}
				s.mu.Lock()
				s.windowChanges = append(s.windowChanges, recordedWindowChange{
					cols: int(wc.Cols),
					rows: int(wc.Rows),
				})
				s.ptyWireEvents = append(s.ptyWireEvents, fmt.Sprintf("window-change:%dx%d", wc.Cols, wc.Rows))
				s.mu.Unlock()
				select {
				case s.resizeNotif <- struct{}{}:
				default:
				}
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}

		case "shell":
			_ = req.Reply(true, nil)
			go func() {
				if len(s.shellBanner) > 0 {
					_, _ = ch.Write(s.shellBanner)
				}
				if len(s.shellStderr) > 0 {
					_, _ = ch.Stderr().Write(s.shellStderr)
				}
				select {
				case s.shellStarted <- struct{}{}:
				default:
				}

				// Echo stdin back to stdout until shellExitCh fires or ch closes.
				readDone := make(chan struct{})
				go func() {
					defer close(readDone)
					buf := make([]byte, 4096)
					for {
						n, err := ch.Read(buf)
						if n > 0 {
							_, _ = ch.Write(buf[:n])
						}
						if err != nil {
							return
						}
					}
				}()

				select {
				case code := <-s.shellExitCh:
					var status [4]byte
					binary.BigEndian.PutUint32(status[:], uint32(code))
					_, _ = ch.SendRequest("exit-status", false, status[:])
					_ = ch.Close()
				case <-readDone:
				}
			}()

		case "exec":
			var payload struct{ Cmd string }
			if ssh.Unmarshal(req.Payload, &payload) != nil {
				_ = req.Reply(false, nil)
				return
			}
			_ = req.Reply(true, nil)
			s.handleExec(ch, payload.Cmd)
			return

		case sshPTYReqSelect, sshPTYReqFocus, sshPTYReqBlur, sshPTYReqReleaseSize:
			s.mu.Lock()
			s.ptyRequests = append(s.ptyRequests, recordedPTYRequest{
				name:      req.Type,
				wantReply: req.WantReply,
				payload:   append([]byte(nil), req.Payload...),
			})
			s.ptyWireEvents = append(s.ptyWireEvents, req.Type)
			selectFn := s.selectReplyFn
			s.mu.Unlock()
			select {
			case s.ptyReqNotif <- struct{}{}:
			default:
			}
			if req.WantReply {
				accept := true
				if req.Type == sshPTYReqSelect {
					var sel struct{ Unit string }
					if ssh.Unmarshal(req.Payload, &sel) != nil || strings.TrimSpace(sel.Unit) == "" {
						accept = false
					} else if selectFn != nil {
						accept = selectFn(sel.Unit)
					}
				}
				_ = req.Reply(accept, nil)
			}

		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func (s *fakeSSHServer) handleExec(ch ssh.Channel, cmd string) {
	defer func() { _ = ch.Close() }()
	var exitCode uint32
	switch cmd {
	case "split":
		_, _ = io.WriteString(ch, "hello stdout\n")
		_, _ = io.WriteString(ch.Stderr(), "hello stderr\n")
		exitCode = 0
	case "fail42":
		_, _ = io.WriteString(ch, "out")
		_, _ = io.WriteString(ch.Stderr(), "boom")
		exitCode = 42
	case "sleep":
		_, _ = io.WriteString(ch, "partial-before-timeout")
		if s.blockExecCh != nil {
			<-s.blockExecCh
		}
		exitCode = 0
	default:
		_, _ = io.WriteString(ch, "cmd:"+cmd)
		exitCode = 0
	}
	var status [4]byte
	binary.BigEndian.PutUint32(status[:], exitCode)
	_, _ = ch.SendRequest("exit-status", false, status[:])
}

func parsePublicKeyFromPEM(t *testing.T, keyPEM string) ssh.PublicKey {
	t.Helper()
	signer, err := ssh.ParsePrivateKey([]byte(keyPEM))
	if err != nil {
		t.Fatalf("parse key PEM: %v", err)
	}
	return signer.PublicKey()
}

func mustSSHConnectReq(t *testing.T, req sshConnectRequest) string {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal sshConnectRequest: %v", err)
	}
	return string(b)
}

func decodeSSHID(t *testing.T, reply map[string]any) uint64 {
	t.Helper()
	raw, ok := reply["id"].(float64)
	if !ok || raw < 1 || float64(uint64(raw)) != raw {
		t.Fatalf("sshConnect reply = %v, want positive {\"id\":N}", reply)
	}
	return uint64(raw)
}

// TestSSHTerminalEndToEndWriteResizeStderrAndClose verifies PTY connect,
// TERM=xterm-256color, stdout/stderr streaming, stdin write, coalesced resize
// bursts, and clean remote shell exit ordering (closed strictly after last
// stdout/stderr push).
func TestSSHTerminalEndToEndWriteResizeStderrAndClose(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSSHServer(t, parsePublicKeyFromPEM(t, keyPEM))
	srv.shellBanner = []byte("welcome ")
	srv.shellStderr = []byte("warn-err")
	srv.blockResizeCh = make(chan struct{})

	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })
	sshDialTransport = func(_ context.Context, cfg dial.Config) (net.Conn, error) {
		if cfg.OnRoute != nil {
			cfg.OnRoute(link.Route{Kind: "direct", RTT: 9 * time.Millisecond})
		}
		if cfg.OnLink != nil {
			cfg.OnLink(true)
		}
		return srv.dialPair(), nil
	}

	ev := newSSHEventCollector()
	reqJSON := mustSSHConnectReq(t, sshConnectRequest{
		Mode:       sshModeTerminal,
		Relay:      "127.0.0.1:2222",
		Target:     "gpu.tunn",
		Port:       "22",
		KeySpec:    keyPEM,
		HostKeys:   []string{srv.hostKeyLine},
		Room:       "room-test",
		TimeoutMs:  5000,
		Cols:       100,
		Rows:       30,
		InitialTab: "tab-alpha",
		KeepSize:   true,
	})
	id := decodeSSHID(t, decodeReply(t, sshConnect(reqJSON, ev.postBytes, ev.postString)))
	defer sshClose(id)

	ready := ev.waitForEventName(t, "ready", 3*time.Second)
	if ready["initial_tab_accepted"] != true {
		t.Fatalf("ready event = %v, want initial_tab_accepted=true", ready)
	}

	// Verify TERM and initial PTY dimensions.
	srv.mu.Lock()
	if srv.ptyTerm != "xterm-256color" || srv.ptyCols != 100 || srv.ptyRows != 30 {
		t.Fatalf("pty = (%q, %d, %d), want (xterm-256color, 100, 30)", srv.ptyTerm, srv.ptyCols, srv.ptyRows)
	}
	if srv.acceptedEnvs["TUNN_INITIAL_TAB"] != "tab-alpha" || srv.acceptedEnvs["TUNN_KEEP_SIZE"] != "1" {
		t.Fatalf("acceptedEnvs = %v", srv.acceptedEnvs)
	}
	srv.mu.Unlock()

	// Verify stderr base64 event arrived.
	stderrEv := ev.waitForEventName(t, "stderr", 3*time.Second)
	decodedStderr, err := base64.StdEncoding.DecodeString(stderrEv["data_b64"].(string))
	if err != nil || string(decodedStderr) != "warn-err" {
		t.Fatalf("stderr event = %v (decoded %q, err=%v), want warn-err", stderrEv, string(decodedStderr), err)
	}

	// Write PTY stdin and verify stdout echo.
	if rc := sshWrite(id, []byte("ping-pty")); rc != 0 {
		t.Fatalf("sshWrite = %d, want 0", rc)
	}
	ev.waitFor(t, 3*time.Second, func(_ []sshTestEvent) bool {
		return strings.Contains(ev.allStdout(), "welcome ping-pty")
	})

	// Coalesced resize burst: first resize blocks on srv.blockResizeCh; queue
	// many rapid resizes while blocked and verify latest (200, 60) wins and
	// far fewer than 20 WindowChange RPCs reach the server.
	if rc := sshResize(id, 101, 31, 0, 0); rc != 0 {
		t.Fatalf("sshResize(101,31) = %d, want 0", rc)
	}
	select {
	case <-srv.resizeEntered:
	case <-time.After(3 * time.Second):
		close(srv.blockResizeCh)
		t.Fatal("timed out waiting for first resize to reach server")
	}
	for i := 1; i <= 20; i++ {
		if rc := sshResize(id, 180+i, 40+i, 0, 0); rc != 0 {
			t.Fatalf("sshResize burst #%d = %d, want 0", i, rc)
		}
	}
	close(srv.blockResizeCh)

	deadline := time.After(3 * time.Second)
	for {
		srv.mu.Lock()
		wcs := append([]recordedWindowChange(nil), srv.windowChanges...)
		srv.mu.Unlock()
		if len(wcs) > 0 && wcs[len(wcs)-1] == (recordedWindowChange{cols: 200, rows: 60}) {
			if len(wcs) >= 15 {
				t.Fatalf("expected resize coalescing, got %d window changes: %+v", len(wcs), wcs)
			}
			break
		}
		select {
		case <-srv.resizeNotif:
		case <-deadline:
			t.Fatalf("timed out waiting for coalesced resize (200,60); got %+v", wcs)
		}
	}

	// Trigger clean remote shell exit and confirm `closed` arrives strictly last.
	srv.shellExitCh <- 0
	closedEv := ev.waitForEventName(t, "closed", 3*time.Second)
	if closedEv["error"] != nil || closedEv["code"] != nil {
		t.Fatalf("clean shell exit closed event = %v, want no error/code", closedEv)
	}
	all := ev.snapshot()
	if len(all) == 0 || !strings.Contains(all[len(all)-1].msg, `"event":"closed"`) {
		t.Fatalf("last event must be closed, got %+v", all[len(all)-1])
	}
	closedCount := 0
	for _, e := range all {
		if strings.Contains(e.msg, `"event":"closed"`) {
			closedCount++
		}
	}
	if closedCount != 1 {
		t.Fatalf("closed emitted %d times, want 1", closedCount)
	}
}

// TestSSHSetenvFallbackChain exercises all four TUNN_INITIAL_TAB /
// TUNN_KEEP_SIZE server acceptance combinations.
func TestSSHSetenvFallbackChain(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)
	pub := parsePublicKeyFromPEM(t, keyPEM)

	cases := []struct {
		name             string
		acceptTab        bool
		acceptKeepSize   bool
		initialTab       string
		keepSize         bool
		wantTabAccepted  bool
		wantAcceptedEnvs map[string]string
	}{
		{
			name:             "both_accepted",
			acceptTab:        true,
			acceptKeepSize:   true,
			initialTab:       "t1",
			keepSize:         true,
			wantTabAccepted:  true,
			wantAcceptedEnvs: map[string]string{"TUNN_INITIAL_TAB": "t1", "TUNN_KEEP_SIZE": "1"},
		},
		{
			name:             "tab_only_accepted_older_node",
			acceptTab:        true,
			acceptKeepSize:   false,
			initialTab:       "t2",
			keepSize:         true,
			wantTabAccepted:  true,
			wantAcceptedEnvs: map[string]string{"TUNN_INITIAL_TAB": "t2"},
		},
		{
			name:             "keep_size_only_accepted",
			acceptTab:        false,
			acceptKeepSize:   true,
			initialTab:       "t3",
			keepSize:         true,
			wantTabAccepted:  false,
			wantAcceptedEnvs: map[string]string{"TUNN_KEEP_SIZE": "1"},
		},
		{
			name:             "both_rejected",
			acceptTab:        false,
			acceptKeepSize:   false,
			initialTab:       "t4",
			keepSize:         true,
			wantTabAccepted:  false,
			wantAcceptedEnvs: map[string]string{},
		},
	}

	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeSSHServer(t, pub)
			srv.acceptInitialTab = tc.acceptTab
			srv.acceptKeepSize = tc.acceptKeepSize
			sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
				return srv.dialPair(), nil
			}
			ev := newSSHEventCollector()
			reqJSON := mustSSHConnectReq(t, sshConnectRequest{
				Mode:       sshModeTerminal,
				Relay:      "127.0.0.1:2222",
				Target:     "gpu.tunn",
				KeySpec:    keyPEM,
				HostKeys:   []string{srv.hostKeyLine},
				InitialTab: tc.initialTab,
				KeepSize:   tc.keepSize,
				TimeoutMs:  5000,
			})
			id := decodeSSHID(t, decodeReply(t, sshConnect(reqJSON, ev.postBytes, ev.postString)))
			defer sshClose(id)

			ready := ev.waitForEventName(t, "ready", 3*time.Second)
			if ready["initial_tab_accepted"] != tc.wantTabAccepted {
				t.Fatalf("initial_tab_accepted = %v, want %v", ready["initial_tab_accepted"], tc.wantTabAccepted)
			}
			srv.mu.Lock()
			gotEnvs := srv.acceptedEnvs
			srv.mu.Unlock()
			if len(gotEnvs) != len(tc.wantAcceptedEnvs) {
				t.Fatalf("acceptedEnvs = %v, want %v", gotEnvs, tc.wantAcceptedEnvs)
			}
			for k, v := range tc.wantAcceptedEnvs {
				if gotEnvs[k] != v {
					t.Fatalf("acceptedEnvs[%q] = %q, want %q", k, gotEnvs[k], v)
				}
			}
		})
	}
}

// TestSSHHardwareSignerEndToEnd verifies that a NIST P-256 hardware-callback
// ssh.Signer (hwsigner.go) authenticates end-to-end through tunn_ssh_connect.
func TestSSHHardwareSignerEndToEnd(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-256 key: %v", err)
	}
	pub, err := ssh.NewPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))

	var signCalls atomic.Int32
	setHardwareSignerCallback(func(keyID string, payload []byte) ([]byte, error) {
		if keyID != "se-key-01" {
			return nil, fmt.Errorf("unexpected keyID %q", keyID)
		}
		signCalls.Add(1)
		digest := sha256.Sum256(payload)
		return ecdsa.SignASN1(rand.Reader, priv, digest[:])
	})
	t.Cleanup(func() { setHardwareSignerCallback(nil) })

	hwSpecBytes, err := json.Marshal(hardwareKeySpec{
		KeyID:            "se-key-01",
		PublicKeyOpenSSH: pubLine,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := newFakeSSHServer(t, pub)
	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		return srv.dialPair(), nil
	}

	ev := newSSHEventCollector()
	reqJSON := mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   string(hwSpecBytes),
		HostKeys:  []string{srv.hostKeyLine},
		TimeoutMs: 5000,
	})
	id := decodeSSHID(t, decodeReply(t, sshConnect(reqJSON, ev.postBytes, ev.postString)))
	defer sshClose(id)

	ev.waitForEventName(t, "ready", 3*time.Second)
	if signCalls.Load() < 1 {
		t.Fatalf("hardware signer callback calls = %d, want >= 1", signCalls.Load())
	}

	// Verify exec also works on the hardware-authenticated session.
	execRes := decodeReply(t, sshExec(id, "split", 3000))
	if execRes["stdout"] != "hello stdout\n" || execRes["stderr"] != "hello stderr\n" || execRes["exit_code"] != float64(0) {
		t.Fatalf("sshExec = %v", execRes)
	}
}

// TestSSHMultiHostKeyVerificationAndAuthFail verifies multi-key host pinning
// acceptance, mismatch rejection with code="host_key_mismatch", fail-closed
// empty/malformed host_keys, and auth_failed classification.
func TestSSHMultiHostKeyVerificationAndAuthFail(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)
	otherKeyPEM, otherHostPubLine := testKeyPEM(t)
	pub := parsePublicKeyFromPEM(t, keyPEM)

	// 1. Fail closed synchronously on empty or malformed host_keys.
	for name, hostKeys := range map[string][]string{
		"empty":     nil,
		"blank":     {"   "},
		"malformed": {"not-a-valid-key"},
		"options":   {`from="127.0.0.1" ` + otherHostPubLine},
		"multi_one": {otherHostPubLine + "\n" + otherHostPubLine},
	} {
		reqJSON := mustSSHConnectReq(t, sshConnectRequest{
			Mode:     sshModeTerminal,
			Relay:    "127.0.0.1:2222",
			Target:   "gpu.tunn",
			KeySpec:  keyPEM,
			HostKeys: hostKeys,
		})
		got := decodeReply(t, sshConnect(reqJSON, nil, nil))
		if got["code"] != sshErrInvalidRequest || got["error"] == nil {
			t.Fatalf("host_keys(%s) = %v, want invalid_request", name, got)
		}
	}

	srv := newFakeSSHServer(t, pub)
	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		return srv.dialPair(), nil
	}

	// 2. Multi-key list where second key matches server host key succeeds.
	evOK := newSSHEventCollector()
	idOK := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{otherHostPubLine, srv.hostKeyLine},
		TimeoutMs: 5000,
	}), evOK.postBytes, evOK.postString)))
	evOK.waitForEventName(t, "ready", 3*time.Second)
	sshClose(idOK)

	// 3. Mismatched host key emits closed with code="host_key_mismatch".
	evMismatch := newSSHEventCollector()
	idMismatch := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{otherHostPubLine},
		TimeoutMs: 5000,
	}), evMismatch.postBytes, evMismatch.postString)))
	defer sshClose(idMismatch)
	closedMismatch := evMismatch.waitForEventName(t, "closed", 3*time.Second)
	if closedMismatch["code"] != sshErrHostKeyMismatch {
		t.Fatalf("mismatch closed = %v, want code=%s", closedMismatch, sshErrHostKeyMismatch)
	}

	// 4. Unauthorized client key emits closed with code="auth_failed".
	evAuth := newSSHEventCollector()
	idAuth := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   otherKeyPEM,
		HostKeys:  []string{srv.hostKeyLine},
		TimeoutMs: 5000,
	}), evAuth.postBytes, evAuth.postString)))
	defer sshClose(idAuth)
	closedAuth := evAuth.waitForEventName(t, "closed", 3*time.Second)
	if closedAuth["code"] != sshErrAuthFailed {
		t.Fatalf("auth fail closed = %v, want code=%s", closedAuth, sshErrAuthFailed)
	}
}

// TestSSHMidDialCancelAndTimeout verifies non-blocking tunn_ssh_connect,
// prompt mid-dial cancellation via tunn_ssh_close without leaking goroutines,
// and timeout_ms emitting code="timeout".
func TestSSHMidDialCancelAndTimeout(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, hostPubLine := testKeyPEM(t)

	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })

	// 1. Mid-dial cancellation via sshClose aborts promptly without emitting closed.
	dialStarted := make(chan struct{}, 1)
	dialExited := make(chan error, 1)
	sshDialTransport = func(ctx context.Context, _ dial.Config) (net.Conn, error) {
		dialStarted <- struct{}{}
		<-ctx.Done()
		dialExited <- ctx.Err()
		return nil, ctx.Err()
	}

	evCancel := newSSHEventCollector()
	beforeGoroutines := runtime.NumGoroutine()
	start := time.Now()
	id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{hostPubLine},
		TimeoutMs: 25000,
	}), evCancel.postBytes, evCancel.postString)))
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("sshConnect blocked for %v, must be non-blocking", elapsed)
	}

	select {
	case <-dialStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("dial did not start")
	}

	sshClose(id)
	// Idempotent second close must be a safe no-op.
	sshClose(id)

	select {
	case derr := <-dialExited:
		if !errors.Is(derr, context.Canceled) {
			t.Fatalf("mid-dial cancel err = %v, want context.Canceled", derr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("mid-dial cancellation did not abort dial promptly")
	}

	// Give cleanup goroutine a brief moment and verify no closed event was pushed
	// after local sshClose and goroutine count stayed bounded.
	time.Sleep(50 * time.Millisecond)
	for _, e := range evCancel.snapshot() {
		if strings.Contains(e.msg, `"event":"closed"`) {
			t.Fatalf("local sshClose must suppress closed event, got %+v", e)
		}
	}
	if after := runtime.NumGoroutine(); after > beforeGoroutines+4 {
		t.Fatalf("goroutine count grew unexpectedly: before=%d after=%d", beforeGoroutines, after)
	}

	// 2. Connect timeout emits {"event":"closed","error":"...","code":"timeout"}.
	sshDialTransport = func(ctx context.Context, _ dial.Config) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	evTimeout := newSSHEventCollector()
	idTO := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{hostPubLine},
		TimeoutMs: 80,
	}), evTimeout.postBytes, evTimeout.postString)))
	defer sshClose(idTO)

	closedTO := evTimeout.waitForEventName(t, "closed", 2*time.Second)
	if closedTO["code"] != sshErrTimeout {
		t.Fatalf("timeout closed = %v, want code=%s", closedTO, sshErrTimeout)
	}
}

// TestSSHProbeAllAndTargeted verifies tunn_ssh_probe(0) probes all live
// sessions non-blockingly and tunn_ssh_probe(id) probes only the named session.
func TestSSHProbeAllAndTargeted(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)

	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })

	var (
		mu     sync.Mutex
		probes = map[string]<-chan struct{}{}
		conns  []net.Conn
	)
	sshDialTransport = func(_ context.Context, cfg dial.Config) (net.Conn, error) {
		c1, c2 := net.Pipe()
		mu.Lock()
		probes[cfg.Target] = cfg.Probe
		conns = append(conns, c2)
		mu.Unlock()
		return c1, nil
	}
	t.Cleanup(func() {
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})

	ev1 := newSSHEventCollector()
	ev2 := newSSHEventCollector()
	id1 := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:    sshModeProbe,
		Relay:   "127.0.0.1:2222",
		Target:  "alpha.tunn",
		KeySpec: keyPEM,
	}), ev1.postBytes, ev1.postString)))
	defer sshClose(id1)
	id2 := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:    sshModeProbe,
		Relay:   "127.0.0.1:2222",
		Target:  "beta.tunn",
		KeySpec: keyPEM,
	}), ev2.postBytes, ev2.postString)))
	defer sshClose(id2)

	ev1.waitForEventName(t, "ready", 2*time.Second)
	ev2.waitForEventName(t, "ready", 2*time.Second)

	mu.Lock()
	p1 := probes["alpha.tunn"]
	p2 := probes["beta.tunn"]
	mu.Unlock()

	// Targeted probe hits only id1.
	sshProbe(id1)
	select {
	case <-p1:
	case <-time.After(time.Second):
		t.Fatal("targeted probe did not trigger alpha.tunn")
	}
	select {
	case <-p2:
		t.Fatal("targeted probe unexpectedly triggered beta.tunn")
	default:
	}

	// Broadcast probe(0) hits both sessions and repeated calls never block.
	sshProbe(0)
	sshProbe(0)
	for name, ch := range map[string]<-chan struct{}{"alpha.tunn": p1, "beta.tunn": p2} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("broadcast sshProbe(0) did not trigger %s", name)
		}
	}
}

// TestSSHExecSplitOutputNonZeroAndTimeout verifies tunn_ssh_exec captures
// stdout, stderr, exit_code (0 and non-zero), enforces timeouts with
// exit_code=-1 without killing the parent session, and validates errors.
func TestSSHExecSplitOutputNonZeroAndTimeout(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSSHServer(t, parsePublicKeyFromPEM(t, keyPEM))

	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		return srv.dialPair(), nil
	}

	ev := newSSHEventCollector()
	id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{srv.hostKeyLine},
		TimeoutMs: 5000,
	}), ev.postBytes, ev.postString)))
	defer sshClose(id)
	ev.waitForEventName(t, "ready", 3*time.Second)

	// Split stdout/stderr with exit_code=0.
	r1 := decodeReply(t, sshExec(id, "split", 3000))
	if r1["stdout"] != "hello stdout\n" || r1["stderr"] != "hello stderr\n" || r1["exit_code"] != float64(0) {
		t.Fatalf("exec(split) = %v", r1)
	}

	// Non-zero exit_code=42.
	r2 := decodeReply(t, sshExec(id, "fail42", 3000))
	if r2["stdout"] != "out" || r2["stderr"] != "boom" || r2["exit_code"] != float64(42) {
		t.Fatalf("exec(fail42) = %v", r2)
	}

	// Timeout returns exit_code=-1 and leaves parent session alive.
	blockExecCh := make(chan struct{})
	var unblockExecOnce sync.Once
	unblockExec := func() { unblockExecOnce.Do(func() { close(blockExecCh) }) }
	t.Cleanup(unblockExec)
	srv.blockExecCh = blockExecCh
	start := time.Now()
	r3 := decodeReply(t, sshExec(id, "sleep", 120))
	unblockExec()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("exec(sleep) took %v, expected ~120ms timeout", elapsed)
	}
	if r3["exit_code"] != float64(-1) {
		t.Fatalf("exec(sleep) = %v, want exit_code=-1", r3)
	}

	// Parent session must still be healthy for subsequent exec calls.
	r4 := decodeReply(t, sshExec(id, "after-timeout", 3000))
	if r4["stdout"] != "cmd:after-timeout" || r4["exit_code"] != float64(0) {
		t.Fatalf("exec(after-timeout) = %v", r4)
	}

	// Empty command and unknown session return structured error codes.
	if rBad := decodeReply(t, sshExec(id, "   ", 1000)); rBad["code"] != sshErrInvalidRequest {
		t.Fatalf("exec(empty) = %v, want invalid_request", rBad)
	}
	if rClosed := decodeReply(t, sshExec(999999, "pwd", 1000)); rClosed["code"] != sshErrSessionClosed {
		t.Fatalf("exec(unknown) = %v, want session_closed", rClosed)
	}
}

// TestSSHCtrlOpenWriteCloseAndParentCleanup verifies newline-delimited JSON
// exchange over tunn.ctrl:0, explicit ctrl close, automatic cleanup + closed
// notification on parent session close, and channel_rejected classification.
func TestSSHCtrlOpenWriteCloseAndParentCleanup(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSSHServer(t, parsePublicKeyFromPEM(t, keyPEM))

	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		return srv.dialPair(), nil
	}

	ev := newSSHEventCollector()
	id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{srv.hostKeyLine},
		TimeoutMs: 5000,
	}), ev.postBytes, ev.postString)))
	defer sshClose(id)
	ev.waitForEventName(t, "ready", 3*time.Second)

	// Open ctrl channel #1 and exchange newline-delimited JSON.
	ctrlEv1 := newSSHEventCollector()
	openRes1 := decodeReply(t, sshCtrlOpen(id, ctrlEv1.postBytes, ctrlEv1.postString))
	ctrlID1 := uint64(openRes1["ctrl_id"].(float64))
	if ctrlID1 == 0 {
		t.Fatalf("ctrl_id = 0 in %v", openRes1)
	}
	if rc := sshCtrlWrite(ctrlID1, []byte("{\"op\":\"state\"}\n")); rc != 0 {
		t.Fatalf("sshCtrlWrite = %d, want 0", rc)
	}
	ctrlEv1.waitFor(t, 3*time.Second, func(_ []sshTestEvent) bool {
		return strings.Contains(ctrlEv1.allStdout(), `"echo_op":"state"`)
	})

	// Explicit ctrl close removes it and rejects further writes.
	sshCtrlClose(ctrlID1)
	sshCtrlClose(ctrlID1) // idempotent
	if rc := sshCtrlWrite(ctrlID1, []byte("{}\n")); rc != -1 {
		t.Fatalf("sshCtrlWrite after close = %d, want -1", rc)
	}

	// Open ctrl channel #2, then close parent session and verify ctrl #2 is
	// auto-closed and emits {"event":"closed"} on its port.
	ctrlEv2 := newSSHEventCollector()
	openRes2 := decodeReply(t, sshCtrlOpen(id, ctrlEv2.postBytes, ctrlEv2.postString))
	ctrlID2 := uint64(openRes2["ctrl_id"].(float64))
	sshClose(id)
	ctrlEv2.waitForEventName(t, "closed", 3*time.Second)
	if rc := sshCtrlWrite(ctrlID2, []byte("{}\n")); rc != -1 {
		t.Fatalf("sshCtrlWrite after parent close = %d, want -1", rc)
	}

	// Verify channel_rejected when server rejects direct-tcpip.
	srvReject := newFakeSSHServer(t, parsePublicKeyFromPEM(t, keyPEM))
	srvReject.rejectCtrl = true
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		return srvReject.dialPair(), nil
	}
	evRej := newSSHEventCollector()
	idRej := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{srvReject.hostKeyLine},
		TimeoutMs: 5000,
	}), evRej.postBytes, evRej.postString)))
	defer sshClose(idRej)
	evRej.waitForEventName(t, "ready", 3*time.Second)
	openRej := decodeReply(t, sshCtrlOpen(idRej, nil, nil))
	if openRej["code"] != sshErrChannelRejected {
		t.Fatalf("ctrl open rejected = %v, want code=%s", openRej, sshErrChannelRejected)
	}
}

// TestSSHProbeModeAndSFTPModeHook verifies mode="probe" emits status + ready
// without running an SSH handshake, and mode="sftp" invokes sshOnSftpModeReady
// to emit {"event":"ready","sftp_id":K} and cleans up attached handles on close.
func TestSSHProbeModeAndSFTPModeHook(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)

	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })

	// 1. mode="probe": no host_keys required, emits status + ready, never sends SSH banner.
	var peerConn net.Conn
	peerRead := make(chan []byte, 1)
	sshDialTransport = func(_ context.Context, cfg dial.Config) (net.Conn, error) {
		c1, c2 := net.Pipe()
		peerConn = c2
		if cfg.OnRoute != nil {
			cfg.OnRoute(link.Route{Kind: "peer-relay", RTT: 21 * time.Millisecond, Amp: true})
		}
		if cfg.OnLink != nil {
			cfg.OnLink(false)
		}
		if cfg.OnReconnect != nil {
			cfg.OnReconnect(link.ReconnectStatus{Phase: "dial", Attempt: 1})
		}
		if cfg.OnLink != nil {
			cfg.OnLink(true)
		}
		go func() {
			buf := make([]byte, 64)
			n, _ := c2.Read(buf)
			if n > 0 {
				peerRead <- append([]byte(nil), buf[:n]...)
			}
		}()
		return c1, nil
	}

	evProbe := newSSHEventCollector()
	idProbe := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:    sshModeProbe,
		Relay:   "127.0.0.1:2222",
		Target:  "gpu.tunn",
		KeySpec: keyPEM,
	}), evProbe.postBytes, evProbe.postString)))
	defer sshClose(idProbe)

	evProbe.waitForEventName(t, "status", 2*time.Second)
	readyProbe := evProbe.waitForEventName(t, "ready", 2*time.Second)
	if _, hasTab := readyProbe["initial_tab_accepted"]; hasTab {
		t.Fatalf("probe ready event should omit initial_tab_accepted: %v", readyProbe)
	}
	if rc := sshWrite(idProbe, []byte("x")); rc != -1 {
		t.Fatalf("sshWrite on probe = %d, want -1", rc)
	}
	if rc := sshResize(idProbe, 80, 24, 0, 0); rc != -1 {
		t.Fatalf("sshResize on probe = %d, want -1", rc)
	}
	select {
	case b := <-peerRead:
		t.Fatalf("probe mode must not write SSH bytes to transport, got %q", string(b))
	case <-time.After(50 * time.Millisecond):
	}
	_ = peerConn.Close()
	evProbe.waitForEventName(t, "closed", 2*time.Second)

	// 2. mode="sftp": invokes sshOnSftpModeReady and emits ready with sftp_id.
	srv := newFakeSSHServer(t, parsePublicKeyFromPEM(t, keyPEM))
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		return srv.dialPair(), nil
	}
	origHook := sshOnSftpModeReady
	t.Cleanup(func() { sshOnSftpModeReady = origHook })

	cleanedUp := make(chan struct{}, 1)
	sshOnSftpModeReady = func(sess *sshSession) (uint64, error) {
		if _, err := sess.liveClient(); err != nil {
			return 0, err
		}
		_, ok := sess.registerCleanup(func() {
			select {
			case cleanedUp <- struct{}{}:
			default:
			}
		})
		if !ok {
			return 0, errors.New("cleanup registration failed")
		}
		return 77, nil
	}

	evSFTP := newSSHEventCollector()
	idSFTP := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeSFTP,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{srv.hostKeyLine},
		TimeoutMs: 5000,
	}), evSFTP.postBytes, evSFTP.postString)))

	readySFTP := evSFTP.waitForEventName(t, "ready", 3*time.Second)
	if readySFTP["sftp_id"] != float64(77) {
		t.Fatalf("sftp ready event = %v, want sftp_id=77", readySFTP)
	}
	if rc := sshWrite(idSFTP, []byte("x")); rc != -1 {
		t.Fatalf("sshWrite on sftp = %d, want -1", rc)
	}
	sshClose(idSFTP)
	select {
	case <-cleanedUp:
	case <-time.After(2 * time.Second):
		t.Fatal("sftp cleanup hook was not called on sshClose")
	}
}

// TestSSHWriteBufferFull verifies the 4 MiB bounded non-blocking write queue
// returns -2 without blocking when full.
func TestSSHWriteBufferFull(t *testing.T) {
	t.Parallel()
	q := newSSHByteQueue(16)
	if err := q.Write([]byte("1234567890123456")); err != nil {
		t.Fatalf("Write(16) = %v, want nil", err)
	}
	if err := q.Write([]byte("x")); !errors.Is(err, errSSHWriteBufferFull) {
		t.Fatalf("Write(overflow) = %v, want errSSHWriteBufferFull", err)
	}
	buf := make([]byte, 8)
	n, err := q.Read(buf)
	if err != nil || n != 8 || string(buf) != "12345678" {
		t.Fatalf("Read(8) = (%d, %q, %v)", n, string(buf), err)
	}
	if err := q.Write([]byte("abcdefgh")); err != nil {
		t.Fatalf("Write(8 after drain) = %v, want nil", err)
	}
	_ = q.Close()
	if err := q.Write([]byte("z")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Write(after close) = %v, want io.ErrClosedPipe", err)
	}
}

// TestSSHAbandonedChannelOpenClosedOnTimeout verifies that when sshExec
// (client.NewSession) or sshCtrlOpen (client.Dial("tcp", "tunn.ctrl:0"))
// times out before the server accepts or rejects the SSH channel open, any
// late-opened channel is deterministically closed by the client (no leaked
// SSH channels from a buffered result channel) and late errors do not block
// or leak goroutines.
func TestSSHAbandonedChannelOpenClosedOnTimeout(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSSHServer(t, parsePublicKeyFromPEM(t, keyPEM))

	origDial := sshDialTransport
	origCtrlTimeout := sshCtrlOpenTimeout
	t.Cleanup(func() {
		sshDialTransport = origDial
		sshCtrlOpenTimeout = origCtrlTimeout
	})
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		return srv.dialPair(), nil
	}
	sshCtrlOpenTimeout = 30 * time.Millisecond

	ev := newSSHEventCollector()
	id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{srv.hostKeyLine},
		TimeoutMs: 5000,
	}), ev.postBytes, ev.postString)))
	defer sshClose(id)
	ev.waitForEventName(t, "ready", 3*time.Second)

	const iterations = 10

	// 1. sshExec: delay NewSession Accept past timeout; every late-opened
	// session must be deterministically closed by the client.
	for i := 0; i < iterations; i++ {
		seen := make(chan struct{}, 1)
		release := make(chan struct{})
		srv.mu.Lock()
		srv.sessionOpenHook = func() bool {
			select {
			case seen <- struct{}{}:
			default:
			}
			<-release
			return true
		}
		srv.mu.Unlock()

		res := decodeReply(t, sshExec(id, "split", 30))
		if res["exit_code"] != float64(-1) {
			close(release)
			t.Fatalf("iter %d: sshExec timeout = %v, want exit_code=-1", i, res)
		}
		select {
		case <-seen:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatalf("iter %d: server never observed session channel open", i)
		}
		close(release)
		select {
		case <-srv.sessionClosed:
		case <-time.After(2 * time.Second):
			t.Fatalf("iter %d: late-opened exec session was leaked (not closed after timeout)", i)
		}
	}

	// 2. sshExec late error (server rejects after timeout): goroutine must exit
	// cleanly without blocking on openCh, and parent session stays usable.
	{
		seen := make(chan struct{}, 1)
		release := make(chan struct{})
		srv.mu.Lock()
		srv.sessionOpenHook = func() bool {
			select {
			case seen <- struct{}{}:
			default:
			}
			<-release
			return false
		}
		srv.mu.Unlock()

		res := decodeReply(t, sshExec(id, "split", 30))
		if res["exit_code"] != float64(-1) {
			close(release)
			t.Fatalf("late-reject sshExec = %v, want exit_code=-1", res)
		}
		<-seen
		close(release)
	}

	// Clear hook and verify a normal sshExec still succeeds on the parent session.
	srv.mu.Lock()
	srv.sessionOpenHook = nil
	srv.mu.Unlock()
	okExec := decodeReply(t, sshExec(id, "split", 3000))
	if okExec["exit_code"] != float64(0) || okExec["stdout"] != "hello stdout\n" {
		t.Fatalf("post-timeout sshExec = %v, want exit_code=0", okExec)
	}
	select {
	case <-srv.sessionClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("post-timeout exec session did not close")
	}

	// 3. sshCtrlOpen: delay direct-tcpip Accept past timeout; every late-opened
	// ctrl channel must be deterministically closed by the client.
	for i := 0; i < iterations; i++ {
		seen := make(chan struct{}, 1)
		release := make(chan struct{})
		srv.mu.Lock()
		srv.ctrlOpenHook = func() bool {
			select {
			case seen <- struct{}{}:
			default:
			}
			<-release
			return true
		}
		srv.mu.Unlock()

		res := decodeReply(t, sshCtrlOpen(id, nil, nil))
		if res["code"] != sshErrTimeout {
			close(release)
			t.Fatalf("iter %d: sshCtrlOpen timeout = %v, want code=%s", i, res, sshErrTimeout)
		}
		select {
		case <-seen:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatalf("iter %d: server never observed tunn.ctrl:0 channel open", i)
		}
		close(release)
		select {
		case <-srv.ctrlClosed:
		case <-time.After(2 * time.Second):
			t.Fatalf("iter %d: late-opened ctrl channel was leaked (not closed after timeout)", i)
		}
	}

	// 4. sshCtrlOpen late error (server rejects after timeout): goroutine exits
	// cleanly and a subsequent normal sshCtrlOpen succeeds.
	{
		seen := make(chan struct{}, 1)
		release := make(chan struct{})
		srv.mu.Lock()
		srv.ctrlOpenHook = func() bool {
			select {
			case seen <- struct{}{}:
			default:
			}
			<-release
			return false
		}
		srv.mu.Unlock()

		res := decodeReply(t, sshCtrlOpen(id, nil, nil))
		if res["code"] != sshErrTimeout {
			close(release)
			t.Fatalf("late-reject sshCtrlOpen = %v, want code=%s", res, sshErrTimeout)
		}
		<-seen
		close(release)
	}

	srv.mu.Lock()
	srv.ctrlOpenHook = nil
	srv.mu.Unlock()
	sshCtrlOpenTimeout = 3 * time.Second
	ctrlEv := newSSHEventCollector()
	openOK := decodeReply(t, sshCtrlOpen(id, ctrlEv.postBytes, ctrlEv.postString))
	ctrlID, ok := openOK["ctrl_id"].(float64)
	if !ok || ctrlID == 0 {
		t.Fatalf("post-timeout sshCtrlOpen = %v, want valid ctrl_id", openOK)
	}
	sshCtrlClose(uint64(ctrlID))
	select {
	case <-srv.ctrlClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("post-timeout ctrl channel did not close")
	}
}

func waitSSHSessionRemoved(t *testing.T, id uint64, timeout time.Duration) {
	t.Helper()
	isRemoved := func() bool {
		sshMu.Lock()
		_, exists := sshSessions[id]
		sshMu.Unlock()
		return !exists
	}
	if isRemoved() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if isRemoved() {
				return
			}
		case <-deadline.C:
			if isRemoved() {
				return
			}
			t.Fatalf("session %d remained registered in sshSessions after %v", id, timeout)
		}
	}
}

// TestSSHProbeCanceledOnDeadPortStatusCallbacks verifies that when postString
// returns false during OnRoute, OnLink, or OnReconnect, a live mode="probe"
// session (and an in-flight dial) is canceled cleanly, unregisters itself, and
// does not emit a trailing "closed" event.
func TestSSHProbeCanceledOnDeadPortStatusCallbacks(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)

	assertNoClosedEvent := func(t *testing.T, posted []string) {
		t.Helper()
		for _, msg := range posted {
			var m map[string]any
			if json.Unmarshal([]byte(msg), &m) == nil && m["event"] == "closed" {
				t.Fatalf("unexpected trailing closed event after dead port: %s", msg)
			}
		}
	}

	liveCases := []struct {
		name    string
		prepare func(cfg dial.Config)
		trigger func(cfg dial.Config)
	}{
		{
			name: "OnRoute",
			trigger: func(cfg dial.Config) {
				cfg.OnRoute(link.Route{Kind: "direct", RTT: 12 * time.Millisecond})
			},
		},
		{
			name: "OnLink",
			trigger: func(cfg dial.Config) {
				cfg.OnLink(false)
			},
		},
		{
			name: "OnReconnect",
			prepare: func(cfg dial.Config) {
				// OnReconnect only posts status when hasLink && !curLink.
				cfg.OnLink(false)
			},
			trigger: func(cfg dial.Config) {
				cfg.OnReconnect(link.ReconnectStatus{Phase: "dial", Attempt: 2})
			},
		},
	}

	for _, tc := range liveCases {
		t.Run(tc.name, func(t *testing.T) {
			origDial := sshDialTransport
			t.Cleanup(func() { sshDialTransport = origDial })

			cfgCh := make(chan dial.Config, 1)
			peerClosed := make(chan struct{})
			var peerConn net.Conn
			sshDialTransport = func(_ context.Context, cfg dial.Config) (net.Conn, error) {
				c1, c2 := net.Pipe()
				peerConn = c2
				cfgCh <- cfg
				go func() {
					defer close(peerClosed)
					buf := make([]byte, 16)
					_, _ = c2.Read(buf)
				}()
				return c1, nil
			}
			t.Cleanup(func() {
				if peerConn != nil {
					_ = peerConn.Close()
				}
			})

			ev := newSSHEventCollector()
			var portDead atomic.Bool
			var postedMu sync.Mutex
			var allPosted []string
			postString := func(s string) bool {
				postedMu.Lock()
				allPosted = append(allPosted, s)
				postedMu.Unlock()
				if portDead.Load() {
					return false
				}
				return ev.postString(s)
			}

			id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
				Mode:    sshModeProbe,
				Relay:   "127.0.0.1:2222",
				Target:  "gpu.tunn",
				KeySpec: keyPEM,
			}), ev.postBytes, postString)))
			t.Cleanup(func() { sshClose(id) })

			ev.waitForEventName(t, "ready", 2*time.Second)

			var cfg dial.Config
			select {
			case cfg = <-cfgCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for dial.Config")
			}

			if tc.prepare != nil {
				tc.prepare(cfg)
			}
			portDead.Store(true)
			tc.trigger(cfg)

			select {
			case <-peerClosed:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: probe transport was not closed after dead-port status callback", tc.name)
			}
			waitSSHSessionRemoved(t, id, 2*time.Second)

			postedMu.Lock()
			posted := append([]string(nil), allPosted...)
			postedMu.Unlock()
			assertNoClosedEvent(t, posted)
		})
	}

	t.Run("OnRouteDuringDial", func(t *testing.T) {
		origDial := sshDialTransport
		t.Cleanup(func() { sshDialTransport = origDial })

		dialCanceled := make(chan error, 1)
		sshDialTransport = func(ctx context.Context, cfg dial.Config) (net.Conn, error) {
			cfg.OnRoute(link.Route{Kind: "relay", RTT: 40 * time.Millisecond})
			<-ctx.Done()
			dialCanceled <- ctx.Err()
			return nil, ctx.Err()
		}

		var postedMu sync.Mutex
		var allPosted []string
		postString := func(s string) bool {
			postedMu.Lock()
			allPosted = append(allPosted, s)
			postedMu.Unlock()
			return false
		}

		id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
			Mode:      sshModeProbe,
			Relay:     "127.0.0.1:2222",
			Target:    "gpu.tunn",
			KeySpec:   keyPEM,
			TimeoutMs: 5000,
		}), nil, postString)))
		t.Cleanup(func() { sshClose(id) })

		select {
		case err := <-dialCanceled:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("dial ctx err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("dial context was not canceled after dead-port OnRoute")
		}
		waitSSHSessionRemoved(t, id, 2*time.Second)

		postedMu.Lock()
		posted := append([]string(nil), allPosted...)
		postedMu.Unlock()
		assertNoClosedEvent(t, posted)
	})
}

// TestSSHByteQueueCoalesceRead verifies that sshByteQueue.Read coalesces
// multiple small queued writes into a single Read call, handles partial tail
// reads across chunk boundaries with accurate size accounting, and preserves
// queued data on len(p) == 0 without blocking.
func TestSSHByteQueueCoalesceRead(t *testing.T) {
	t.Parallel()

	// 1. Coalesce multiple small writes into a single Read call.
	q := newSSHByteQueue(32)
	for _, chunk := range []string{"a", "bc", "def", "ghij"} {
		if err := q.Write([]byte(chunk)); err != nil {
			t.Fatalf("Write(%q) = %v, want nil", chunk, err)
		}
	}
	buf := make([]byte, 32)
	n, err := q.Read(buf)
	if err != nil || n != 10 || string(buf[:n]) != "abcdefghij" {
		t.Fatalf("coalesced Read = (%d, %q, %v), want (10, %q, nil)", n, string(buf[:n]), err, "abcdefghij")
	}

	// 2. Partial tail reads across chunk boundaries and accurate capacity tracking.
	q2 := newSSHByteQueue(10)
	for _, chunk := range []string{"ab", "cde", "fghij"} {
		if err := q2.Write([]byte(chunk)); err != nil {
			t.Fatalf("Write(%q) = %v, want nil", chunk, err)
		}
	}
	if err := q2.Write([]byte("x")); !errors.Is(err, errSSHWriteBufferFull) {
		t.Fatalf("Write(overflow) = %v, want errSSHWriteBufferFull", err)
	}

	small := make([]byte, 4)
	n, err = q2.Read(small)
	if err != nil || n != 4 || string(small[:n]) != "abcd" {
		t.Fatalf("partial Read #1 = (%d, %q, %v), want (4, %q, nil)", n, string(small[:n]), err, "abcd")
	}
	if err := q2.Write([]byte("12345")); !errors.Is(err, errSSHWriteBufferFull) {
		t.Fatalf("Write(5 with 4 free) = %v, want errSSHWriteBufferFull", err)
	}
	if err := q2.Write([]byte("1234")); err != nil {
		t.Fatalf("Write(4 with 4 free) = %v, want nil", err)
	}

	n, err = q2.Read(small)
	if err != nil || n != 4 || string(small[:n]) != "efgh" {
		t.Fatalf("partial Read #2 = (%d, %q, %v), want (4, %q, nil)", n, string(small[:n]), err, "efgh")
	}
	rem := make([]byte, 16)
	n, err = q2.Read(rem)
	if err != nil || n != 6 || string(rem[:n]) != "ij1234" {
		t.Fatalf("partial Read #3 = (%d, %q, %v), want (6, %q, nil)", n, string(rem[:n]), err, "ij1234")
	}

	// 3. len(p) == 0 does not block on empty queue and does not drop queued data.
	q3 := newSSHByteQueue(16)
	if n, err := q3.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) on empty queue = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := q3.Read([]byte{}); n != 0 || err != nil {
		t.Fatalf("Read(empty) on empty queue = (%d, %v), want (0, nil)", n, err)
	}
	if err := q3.Write([]byte("hi")); err != nil {
		t.Fatalf("Write(hi) = %v", err)
	}
	if err := q3.Write([]byte("!")); err != nil {
		t.Fatalf("Write(!) = %v", err)
	}
	if n, err := q3.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) on non-empty queue = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := q3.Read([]byte{}); n != 0 || err != nil {
		t.Fatalf("Read(empty) on non-empty queue = (%d, %v), want (0, nil)", n, err)
	}
	out := make([]byte, 8)
	n, err = q3.Read(out)
	if err != nil || n != 3 || string(out[:n]) != "hi!" {
		t.Fatalf("Read after len(p)==0 = (%d, %q, %v), want (3, %q, nil)", n, string(out[:n]), err, "hi!")
	}
	_ = q3.Close()
	if n, err := q3.Read(nil); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("Read(nil) after Close = (%d, %v), want (0, io.EOF)", n, err)
	}
}

type sshBlackholeConn struct {
	net.Conn
	armed        atomic.Bool
	writeBlocked chan struct{}
	blockedOnce  sync.Once
	closed       chan struct{}
	closeOnce    sync.Once
}

func newSSHBlackholeConn(c net.Conn) *sshBlackholeConn {
	return &sshBlackholeConn{
		Conn:         c,
		writeBlocked: make(chan struct{}),
		closed:       make(chan struct{}),
	}
}

func (c *sshBlackholeConn) Write(p []byte) (int, error) {
	if c.armed.Load() {
		c.blockedOnce.Do(func() { close(c.writeBlocked) })
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *sshBlackholeConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// TestSSHCloseUnblocksBlackholedTransport verifies that closing a terminal
// session (via sshClose or via stopLifetime on consumer-port cancellation)
// closes sshClient and rawConn BEFORE ptySess.Close() and sess.runCleanups(),
// preventing deadlock when a blocked transport write holds x/crypto/ssh's
// handshakeTransport.mu, while still unregistering child channels and emitting
// their closed events.
func TestSSHCloseUnblocksBlackholedTransport(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)
	pub := parsePublicKeyFromPEM(t, keyPEM)

	t.Run("sshClose", func(t *testing.T) {
		srv := newFakeSSHServer(t, pub)
		var bh *sshBlackholeConn
		origDial := sshDialTransport
		t.Cleanup(func() { sshDialTransport = origDial })
		sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
			bh = newSSHBlackholeConn(srv.dialPair())
			return bh, nil
		}

		ev := newSSHEventCollector()
		id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
			Mode:      sshModeTerminal,
			Relay:     "127.0.0.1:2222",
			Target:    "workstation-a.tunn",
			KeySpec:   keyPEM,
			HostKeys:  []string{srv.hostKeyLine},
			TimeoutMs: 5000,
		}), ev.postBytes, ev.postString)))
		t.Cleanup(func() { sshClose(id) })
		ev.waitForEventName(t, "ready", 3*time.Second)

		// Open a child ctrl channel to verify runCleanups() still runs after
		// cl.Close()/rawConn.Close() and never deadlocks before them.
		ctrlEv := newSSHEventCollector()
		openRes := decodeReply(t, sshCtrlOpen(id, ctrlEv.postBytes, ctrlEv.postString))
		ctrlID := uint64(openRes["ctrl_id"].(float64))
		if ctrlID == 0 {
			t.Fatalf("expected non-zero ctrl_id, got %v", openRes)
		}

		// Arm blackhole and enqueue PTY stdin so x/crypto/ssh acquires
		// handshakeTransport.mu and blocks inside bh.Write.
		bh.armed.Store(true)
		if rc := sshWrite(id, []byte("stall-handshake-transport-write\n")); rc != 0 {
			t.Fatalf("sshWrite = %d, want 0", rc)
		}
		select {
		case <-bh.writeBlocked:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SSH write to block on blackholed transport")
		}

		start := time.Now()
		sshClose(id)
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("sshClose blocked for %v, must be non-blocking", elapsed)
		}

		select {
		case <-bh.closed:
		case <-time.After(3 * time.Second):
			t.Fatal("blackholed transport was not closed promptly by sshClose (close-order deadlock)")
		}

		// Child ctrl channel must still unregister and emit closed promptly.
		ctrlEv.waitForEventName(t, "closed", 3*time.Second)
		if rc := sshCtrlWrite(ctrlID, []byte("{}\n")); rc != -1 {
			t.Fatalf("sshCtrlWrite after parent close = %d, want -1", rc)
		}
		waitSSHSessionRemoved(t, id, 3*time.Second)
	})

	t.Run("stopLifetime_consumer_closed", func(t *testing.T) {
		srv := newFakeSSHServer(t, pub)
		var bh *sshBlackholeConn
		cfgCh := make(chan dial.Config, 1)
		origDial := sshDialTransport
		t.Cleanup(func() { sshDialTransport = origDial })
		sshDialTransport = func(_ context.Context, cfg dial.Config) (net.Conn, error) {
			bh = newSSHBlackholeConn(srv.dialPair())
			cfgCh <- cfg
			return bh, nil
		}

		ev := newSSHEventCollector()
		var portDead atomic.Bool
		postString := func(s string) bool {
			if portDead.Load() {
				return false
			}
			return ev.postString(s)
		}

		id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
			Mode:      sshModeTerminal,
			Relay:     "127.0.0.1:2222",
			Target:    "workstation-a.tunn",
			KeySpec:   keyPEM,
			HostKeys:  []string{srv.hostKeyLine},
			TimeoutMs: 5000,
		}), ev.postBytes, postString)))
		t.Cleanup(func() { sshClose(id) })
		ev.waitForEventName(t, "ready", 3*time.Second)

		var dcfg dial.Config
		select {
		case dcfg = <-cfgCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for dial.Config")
		}

		ctrlEv := newSSHEventCollector()
		openRes := decodeReply(t, sshCtrlOpen(id, ctrlEv.postBytes, ctrlEv.postString))
		ctrlID := uint64(openRes["ctrl_id"].(float64))

		bh.armed.Store(true)
		if rc := sshWrite(id, []byte("stall-stop-lifetime-write\n")); rc != 0 {
			t.Fatalf("sshWrite = %d, want 0", rc)
		}
		select {
		case <-bh.writeBlocked:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SSH write to block on blackholed transport")
		}

		// Trigger s.cancel() via dead consumer port (drives runTerminal
		// stopLifetime + runTerminal teardown directly without sshClose).
		portDead.Store(true)
		dcfg.OnLink(false)

		select {
		case <-bh.closed:
		case <-time.After(3 * time.Second):
			t.Fatal("blackholed transport was not closed promptly by stopLifetime")
		}
		ctrlEv.waitForEventName(t, "closed", 3*time.Second)
		if rc := sshCtrlWrite(ctrlID, []byte("{}\n")); rc != -1 {
			t.Fatalf("sshCtrlWrite after stopLifetime teardown = %d, want -1", rc)
		}
		waitSSHSessionRemoved(t, id, 3*time.Second)
	})
}

func waitSingleAsyncReply(t *testing.T, ch <-chan string, timeout time.Duration) map[string]any {
	t.Helper()
	select {
	case raw := <-ch:
		return decodeReply(t, raw)
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for async Dart reply after %v", timeout)
		return nil
	}
}

func mustMarshalJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return string(b)
}

func callSSHUnixHTTPAsync(t *testing.T, id uint64, req sshUnixHTTPRequest) map[string]any {
	t.Helper()
	replyCh := make(chan string, 1)
	start := decodeReply(t, sshUnixHTTP(id, mustMarshalJSON(t, req), func(msg string) bool {
		replyCh <- msg
		return true
	}))
	if start["ok"] != true {
		t.Fatalf("sshUnixHTTP start = %v, want {\"ok\":true}", start)
	}
	return waitSingleAsyncReply(t, replyCh, 3*time.Second)
}

func callSSHPTYRequestAsync(t *testing.T, id uint64, req sshPTYRequestPayload) map[string]any {
	t.Helper()
	replyCh := make(chan string, 1)
	start := decodeReply(t, sshPTYRequest(id, mustMarshalJSON(t, req), func(msg string) bool {
		replyCh <- msg
		return true
	}))
	if start["ok"] != true {
		t.Fatalf("sshPTYRequest start = %v, want {\"ok\":true}", start)
	}
	return waitSingleAsyncReply(t, replyCh, 3*time.Second)
}

// TestSSHUnixHTTPKeepAliveBinaryCapRejectionTimeoutAndCleanup exercises
// tunn_ssh_unix_http across GET/POST/DELETE with HTTP/1.1 Keep-Alive channel
// reuse, binary-safe body_b64 round-trip, ssh.Prohibited -> channel_rejected,
// dial timeout with openWithAbandon channel closure (no leak), response body
// size cap, synchronous validation errors, and idle pool cleanup on sshClose.
func TestSSHUnixHTTPKeepAliveBinaryCapRejectionTimeoutAndCleanup(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSSHServer(t, parsePublicKeyFromPEM(t, keyPEM))

	binaryPayload := []byte{0x00, 0x01, 0x7f, 0x80, 0xfe, 0xff, 0x00, 't', 'u', 'n', 'n', 0xff}
	inflightEntered := make(chan struct{}, 1)
	inflightBlock := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/muxer/tabs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"muxer":"tmux","tabs":[{"id":"%1"}]}`))
		case http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":"%%2","ct":%q,"echo":%q}`, r.Header.Get("Content-Type"), string(body))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/v1/muxer/tabs/tab-1", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"fallback_id":""}`))
	})
	mux.HandleFunc("/v1/binary", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/v1/large", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(bytes.Repeat([]byte("A"), 2048))
	})
	mux.HandleFunc("/v1/block", func(w http.ResponseWriter, r *http.Request) {
		select {
		case inflightEntered <- struct{}{}:
		default:
		}
		select {
		case <-inflightBlock:
		case <-r.Context().Done():
		}
	})
	srv.streamLocalHandler = mux

	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		return srv.dialPair(), nil
	}

	// Synchronous validation checks before connecting.
	for _, tc := range []struct {
		name string
		id   uint64
		req  string
		code string
	}{
		{"zero_id", 0, `{"method":"GET","path":"/v1/status"}`, sshErrInvalidRequest},
		{"empty_req", 1, "", sshErrInvalidRequest},
		{"bad_json", 1, "{", sshErrInvalidRequest},
		{"missing_method", 1, `{"path":"/v1/status"}`, sshErrInvalidRequest},
		{"bad_path", 1, `{"method":"GET","path":"v1/status"}`, sshErrInvalidRequest},
		{"bad_b64", 1, `{"method":"POST","path":"/v1/muxer/tabs","body_b64":"!!!"}`, sshErrInvalidRequest},
		{"neg_timeout", 1, `{"method":"GET","path":"/v1/status","timeout_ms":-1}`, sshErrInvalidRequest},
		{"neg_max_bytes", 1, `{"method":"GET","path":"/v1/status","max_response_bytes":-1}`, sshErrInvalidRequest},
		{"unknown_session", 999999, `{"method":"GET","path":"/v1/status"}`, sshErrSessionClosed},
	} {
		res := decodeReply(t, sshUnixHTTP(tc.id, tc.req, nil))
		if res["code"] != tc.code {
			t.Fatalf("validation %s: got %v, want code=%s", tc.name, res, tc.code)
		}
	}

	// Connect terminal session.
	ev := newSSHEventCollector()
	id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "workstation-a.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{srv.hostKeyLine},
		TimeoutMs: 5000,
	}), ev.postBytes, ev.postString)))
	defer sshClose(id)
	ev.waitForEventName(t, "ready", 3*time.Second)

	// 1. GET, POST, DELETE + binary round-trip must all reuse 1 Keep-Alive channel.
	getReply := callSSHUnixHTTPAsync(t, id, sshUnixHTTPRequest{
		Method: "GET",
		Path:   "/v1/muxer/tabs",
	})
	if getReply["status"] != float64(http.StatusOK) {
		t.Fatalf("GET reply = %v, want status 200", getReply)
	}
	if getReply["content_type"] != "application/json" {
		t.Fatalf("GET content_type = %v, want application/json", getReply["content_type"])
	}
	getBody, err := base64.StdEncoding.DecodeString(getReply["body_b64"].(string))
	if err != nil || !strings.Contains(string(getBody), `"muxer":"tmux"`) {
		t.Fatalf("GET body = %q (err=%v)", string(getBody), err)
	}

	postReply := callSSHUnixHTTPAsync(t, id, sshUnixHTTPRequest{
		Socket:      "daemon.sock",
		Method:      "POST",
		Path:        "/v1/muxer/tabs",
		BodyB64:     base64.StdEncoding.EncodeToString([]byte(`{"workspace":"/repo"}`)),
		ContentType: "application/json",
	})
	if postReply["status"] != float64(http.StatusCreated) {
		t.Fatalf("POST reply = %v, want status 201", postReply)
	}
	postBody, err := base64.StdEncoding.DecodeString(postReply["body_b64"].(string))
	if err != nil {
		t.Fatalf("decode POST body_b64: %v", err)
	}
	var postJSON map[string]any
	if err := json.Unmarshal(postBody, &postJSON); err != nil {
		t.Fatalf("unmarshal POST body %q: %v", string(postBody), err)
	}
	if postJSON["ct"] != "application/json" || postJSON["echo"] != `{"workspace":"/repo"}` {
		t.Fatalf("POST body json = %v", postJSON)
	}

	delReply := callSSHUnixHTTPAsync(t, id, sshUnixHTTPRequest{
		Method: "DELETE",
		Path:   "/v1/muxer/tabs/tab-1",
	})
	if delReply["status"] != float64(http.StatusOK) {
		t.Fatalf("DELETE reply = %v, want status 200", delReply)
	}

	binReply := callSSHUnixHTTPAsync(t, id, sshUnixHTTPRequest{
		Method:      "POST",
		Path:        "/v1/binary",
		BodyB64:     base64.StdEncoding.EncodeToString(binaryPayload),
		ContentType: "application/octet-stream",
	})
	if binReply["status"] != float64(http.StatusOK) {
		t.Fatalf("binary reply = %v, want status 200", binReply)
	}
	binGot, err := base64.StdEncoding.DecodeString(binReply["body_b64"].(string))
	if err != nil || !bytes.Equal(binGot, binaryPayload) {
		t.Fatalf("binary round-trip mismatch: got %x (err=%v), want %x", binGot, err, binaryPayload)
	}

	if opens := srv.streamLocalOpens.Load(); opens != 1 {
		t.Fatalf("direct-streamlocal channel opens after 4 sequential requests = %d, want 1 (Keep-Alive reuse)", opens)
	}

	// 2. Disallowed socket must NOT reuse daemon.sock pool and must map ssh.Prohibited -> channel_rejected.
	rejReply := callSSHUnixHTTPAsync(t, id, sshUnixHTTPRequest{
		Socket: "/var/run/docker.sock",
		Method: "GET",
		Path:   "/v1/status",
	})
	if rejReply["code"] != sshErrChannelRejected {
		t.Fatalf("prohibited socket reply = %v, want code=%s", rejReply, sshErrChannelRejected)
	}

	// 3. Response body exceeding max_response_bytes returns structured too_large error.
	capReply := callSSHUnixHTTPAsync(t, id, sshUnixHTTPRequest{
		Method:           "GET",
		Path:             "/v1/large",
		MaxResponseBytes: 512,
	})
	if capReply["code"] != sshErrTooLarge {
		t.Fatalf("oversized response reply = %v, want code=%s", capReply, sshErrTooLarge)
	}

	// Subsequent healthy GET still succeeds after oversized response closed its conn.
	afterCap := callSSHUnixHTTPAsync(t, id, sshUnixHTTPRequest{
		Method: "GET",
		Path:   "/v1/muxer/tabs",
	})
	if afterCap["status"] != float64(http.StatusOK) {
		t.Fatalf("GET after cap error = %v, want status 200", afterCap)
	}

	// 4. Dial timeout with openWithAbandon: use a separate socket key so Transport
	// dials a fresh direct-streamlocal channel, delay server Accept past timeout_ms,
	// and verify the late-accepted channel is deterministically closed by client.
	for i := 0; i < 5; i++ {
		seen := make(chan struct{}, 1)
		release := make(chan struct{})
		srv.mu.Lock()
		srv.streamLocalOpenHook = func(sock string) bool {
			select {
			case seen <- struct{}{}:
			default:
			}
			<-release
			return true
		}
		srv.mu.Unlock()

		// Drain any prior streamLocalClosed notifications.
		for {
			select {
			case <-srv.streamLocalClosed:
			default:
				goto drained
			}
		}
	drained:

		toutReply := callSSHUnixHTTPAsync(t, id, sshUnixHTTPRequest{
			Socket:    fmt.Sprintf("timeout-test-%d.sock", i),
			Method:    "GET",
			Path:      "/v1/muxer/tabs",
			TimeoutMs: 30,
		})
		if toutReply["code"] != sshErrTimeout {
			close(release)
			t.Fatalf("iter %d: dial timeout reply = %v, want code=%s", i, toutReply, sshErrTimeout)
		}
		select {
		case <-seen:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatalf("iter %d: server never observed direct-streamlocal open", i)
		}
		close(release)
		select {
		case <-srv.streamLocalClosed:
		case <-time.After(2 * time.Second):
			t.Fatalf("iter %d: late-accepted direct-streamlocal channel was leaked (not closed after timeout)", i)
		}
	}
	srv.mu.Lock()
	srv.streamLocalOpenHook = nil
	srv.mu.Unlock()

	// 5. In-flight request + idle pooled channel cleanup on sshClose(id).
	// First ensure an idle daemon.sock channel exists, then start a blocked request
	// on a second connection and close the parent session.
	inflightReplyCh := make(chan string, 1)
	startBlock := decodeReply(t, sshUnixHTTP(id, mustMarshalJSON(t, sshUnixHTTPRequest{
		Method:    "GET",
		Path:      "/v1/block",
		TimeoutMs: 5000,
	}), func(msg string) bool {
		inflightReplyCh <- msg
		return true
	}))
	if startBlock["ok"] != true {
		t.Fatalf("blocked GET start = %v", startBlock)
	}
	select {
	case <-inflightEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for /v1/block handler")
	}

	sshClose(id)
	close(inflightBlock)

	closedReply := waitSingleAsyncReply(t, inflightReplyCh, 3*time.Second)
	if closedReply["code"] != sshErrSessionClosed {
		t.Fatalf("in-flight request on sshClose = %v, want code=%s", closedReply, sshErrSessionClosed)
	}
	select {
	case <-srv.streamLocalClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("pooled direct-streamlocal channel was not closed on sshClose")
	}
	waitSSHSessionRemoved(t, id, 3*time.Second)
}

// TestSSHPTYRequestSelectFocusBlurAndResizeReleaseOrdering verifies
// tunn_ssh_pty_request for select@tunn.sh (accept, reject, timeout),
// focus@tunn.sh / blur@tunn.sh (wantReply=false FIFO ordering), and strict
// ordering of sshResize + release-size@tunn.sh through runResizeLoop (clearing
// hasPendingResize on release-size and preserving wire call order).
func TestSSHPTYRequestSelectFocusBlurAndResizeReleaseOrdering(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSSHServer(t, parsePublicKeyFromPEM(t, keyPEM))

	selectBlock := make(chan struct{})
	srv.selectReplyFn = func(unit string) bool {
		switch unit {
		case "tab-ok":
			return true
		case "tab-reject":
			return false
		case "tab-slow":
			<-selectBlock
			return true
		default:
			return false
		}
	}

	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		return srv.dialPair(), nil
	}

	// Synchronous validation checks.
	for _, tc := range []struct {
		name string
		id   uint64
		req  string
		code string
	}{
		{"zero_id", 0, `{"name":"focus@tunn.sh"}`, sshErrInvalidRequest},
		{"empty_req", 1, "", sshErrInvalidRequest},
		{"bad_json", 1, "{", sshErrInvalidRequest},
		{"empty_name", 1, `{"name":""}`, sshErrInvalidRequest},
		{"disallowed_name", 1, `{"name":"exec"}`, sshErrInvalidRequest},
		{"want_reply_focus", 1, `{"name":"focus@tunn.sh","want_reply":true}`, sshErrInvalidRequest},
		{"want_reply_blur", 1, `{"name":"blur@tunn.sh","want_reply":true}`, sshErrInvalidRequest},
		{"want_reply_release", 1, `{"name":"release-size@tunn.sh","want_reply":true}`, sshErrInvalidRequest},
		{"bad_b64", 1, `{"name":"select@tunn.sh","payload_b64":"!!!","want_reply":true}`, sshErrInvalidRequest},
		{"neg_timeout", 1, `{"name":"select@tunn.sh","timeout_ms":-5}`, sshErrInvalidRequest},
		{"unknown_session", 999999, `{"name":"focus@tunn.sh"}`, sshErrSessionClosed},
	} {
		res := decodeReply(t, sshPTYRequest(tc.id, tc.req, nil))
		if res["code"] != tc.code {
			t.Fatalf("validation %s: got %v, want code=%s", tc.name, res, tc.code)
		}
	}

	// Non-terminal session (probe mode) rejects sshPTYRequest synchronously.
	probeEv := newSSHEventCollector()
	probeID := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeProbe,
		Relay:     "127.0.0.1:2222",
		Target:    "workstation-a.tunn",
		KeySpec:   keyPEM,
		TimeoutMs: 5000,
	}), probeEv.postBytes, probeEv.postString)))
	defer sshClose(probeID)
	probeEv.waitForEventName(t, "ready", 3*time.Second)
	if res := decodeReply(t, sshPTYRequest(probeID, `{"name":"focus@tunn.sh"}`, nil)); res["code"] != sshErrInvalidRequest {
		t.Fatalf("probe sshPTYRequest = %v, want invalid_request", res)
	}
	if res := decodeReply(t, sshUnixHTTP(probeID, `{"method":"GET","path":"/v1/status"}`, nil)); res["code"] != sshErrInvalidRequest {
		t.Fatalf("probe sshUnixHTTP = %v, want invalid_request", res)
	}

	// Connect terminal session.
	ev := newSSHEventCollector()
	id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      sshModeTerminal,
		Relay:     "127.0.0.1:2222",
		Target:    "workstation-a.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{srv.hostKeyLine},
		TimeoutMs: 5000,
	}), ev.postBytes, ev.postString)))
	defer sshClose(id)
	ev.waitForEventName(t, "ready", 3*time.Second)

	// 1. select@tunn.sh (wantReply=true): accept and reject.
	selOKPayload := base64.StdEncoding.EncodeToString(ssh.Marshal(struct{ Unit string }{Unit: "tab-ok"}))
	selOK := callSSHPTYRequestAsync(t, id, sshPTYRequestPayload{
		Name:       sshPTYReqSelect,
		PayloadB64: selOKPayload,
		WantReply:  true,
		TimeoutMs:  3000,
	})
	if selOK["ok"] != true || selOK["accepted"] != true {
		t.Fatalf("select(tab-ok) = %v, want ok=true accepted=true", selOK)
	}

	selRejPayload := base64.StdEncoding.EncodeToString(ssh.Marshal(struct{ Unit string }{Unit: "tab-reject"}))
	selRej := callSSHPTYRequestAsync(t, id, sshPTYRequestPayload{
		Name:       sshPTYReqSelect,
		PayloadB64: selRejPayload,
		WantReply:  true,
		TimeoutMs:  3000,
	})
	if selRej["ok"] != true || selRej["accepted"] != false {
		t.Fatalf("select(tab-reject) = %v, want ok=true accepted=false", selRej)
	}

	// 2. focus@tunn.sh and blur@tunn.sh (wantReply=false) stay ordered and never carry accepted.
	focusCh := make(chan string, 1)
	blurCh := make(chan string, 1)
	if r := decodeReply(t, sshPTYRequest(id, `{"name":"focus@tunn.sh"}`, func(m string) bool { focusCh <- m; return true })); r["ok"] != true {
		t.Fatalf("focus start = %v", r)
	}
	if r := decodeReply(t, sshPTYRequest(id, `{"name":"blur@tunn.sh"}`, func(m string) bool { blurCh <- m; return true })); r["ok"] != true {
		t.Fatalf("blur start = %v", r)
	}
	focusRes := waitSingleAsyncReply(t, focusCh, 3*time.Second)
	blurRes := waitSingleAsyncReply(t, blurCh, 3*time.Second)
	if focusRes["ok"] != true || focusRes["accepted"] != nil {
		t.Fatalf("focus reply = %v, want {\"ok\":true}", focusRes)
	}
	if blurRes["ok"] != true || blurRes["accepted"] != nil {
		t.Fatalf("blur reply = %v, want {\"ok\":true}", blurRes)
	}

	// Wait for server to observe both focus and blur and verify wantReply=false + order.
	waitWireEvents := func(wantCount int) []string {
		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		for {
			srv.mu.Lock()
			got := append([]string(nil), srv.ptyWireEvents...)
			srv.mu.Unlock()
			if len(got) >= wantCount {
				return got
			}
			select {
			case <-srv.ptyReqNotif:
			case <-srv.resizeNotif:
			case <-deadline.C:
				t.Fatalf("timed out waiting for %d wire events, got %v", wantCount, got)
			}
		}
	}

	eventsBefore := waitWireEvents(4)
	if eventsBefore[2] != sshPTYReqFocus || eventsBefore[3] != sshPTYReqBlur {
		t.Fatalf("focus/blur order = %v, want [select, select, focus, blur]", eventsBefore)
	}
	srv.mu.Lock()
	if srv.ptyRequests[2].wantReply || srv.ptyRequests[3].wantReply {
		srv.mu.Unlock()
		t.Fatalf("focus/blur sent with wantReply=true; want false")
	}
	srv.ptyWireEvents = nil
	srv.mu.Unlock()

	// 3. Strict ordering of sshResize + release-size@tunn.sh via runResizeLoop:
	// Grab live sshSession to inspect hasPendingResize deterministically.
	sshMu.Lock()
	sess := sshSessions[id]
	sshMu.Unlock()
	if sess == nil {
		t.Fatal("session missing from registry")
	}

	// Pause the resize loop by blocking the server's window-change handler on the
	// first resize (90x25); wait until the client has entered WindowChange.
	// Wait: x/crypto/ssh WindowChange uses wantReply=false so it doesn't wait for
	// the server handler; instead, directly serialize on sess.resizeMu to stage
	// queued ops deterministically before runResizeLoop drains them!
	//
	// Stage A: queue sshResize(100, 30) -> sshResize(120, 40) (coalesced) ->
	// release-size@tunn.sh, verify hasPendingResize was cleared and ONLY
	// release-size@tunn.sh hits the wire (dropped obsolete resize), followed by
	// sshResize(140, 50) hitting the wire strictly AFTER release-size@tunn.sh.
	//
	// Hold resizeMu briefly via a deterministic gate: we lock resizeMu only while
	// checking hasPendingResize, or better yet, run a direct ordering test on
	// runResizeLoop's queue AND verify wire arrival order end-to-end.
	{
		// Verify staging atomically: lock nothing outside normal APIs? Wait — if
		// runResizeLoop is idle, it could pop sshResize(100,30) before release-size.
		// To test both cases deterministically with zero sleeps:
		// (a) Enqueue a pending resize directly under resizeMu without signaling
		//     resizeCh yet, verify hasPendingResize == true, then call sshPTYRequest
		//     for release-size@tunn.sh (which must clear hasPendingResize and drop
		//     the unsent resize), then call sshResize(140, 50) after release-size
		//     completes — verifying wire order!
		sess.resizeMu.Lock()
		sess.resizeOps = append(sess.resizeOps, sshResizeOp{
			kind: sshResizeOpWindowChange,
			cols: 100,
			rows: 30,
		})
		sess.hasPendingResize = true
		sess.resizeMu.Unlock()

		// Coalesce another resize on top of the unsent 100x30.
		// Note: sshResize signals resizeCh; to inspect hasPendingResize right after
		// release-size drops it, hold resizeMu? No, sshPTYRequest locks resizeMu!
		// Instead verify release-size clears the staged 100x30 immediately when called:
		relCh := make(chan string, 1)
		if r := decodeReply(t, sshPTYRequest(id, `{"name":"release-size@tunn.sh"}`, func(m string) bool { relCh <- m; return true })); r["ok"] != true {
			t.Fatalf("release-size start = %v", r)
		}
		relRes := waitSingleAsyncReply(t, relCh, 3*time.Second)
		if relRes["ok"] != true {
			t.Fatalf("release-size reply = %v, want {\"ok\":true}", relRes)
		}
		// Now send a subsequent resize 140x50 after release-size.
		if rc := sshResize(id, 140, 50, 0, 0); rc != 0 {
			t.Fatalf("sshResize(140, 50) = %d, want 0", rc)
		}

		gotWire := waitWireEvents(2)
		wantWire := []string{sshPTYReqReleaseSize, "window-change:140x50"}
		if len(gotWire) != len(wantWire) || gotWire[0] != wantWire[0] || gotWire[1] != wantWire[1] {
			t.Fatalf("wire order after release-size cleared pending resize = %v, want %v", gotWire, wantWire)
		}

		sess.resizeMu.Lock()
		hasPend := sess.hasPendingResize
		sess.resizeMu.Unlock()
		if hasPend {
			t.Fatal("hasPendingResize = true after drain, want false")
		}
	}

	// Stage B: verify [WindowChange, Focus, ReleaseSize, WindowChange] queue
	// semantics directly: staging WC(111,22) -> Focus -> ReleaseSize drops the
	// unsent WC(111,22) while preserving Focus -> ReleaseSize -> WC(160,48)!
	{
		srv.mu.Lock()
		srv.ptyWireEvents = nil
		srv.mu.Unlock()

		focusDone := make(chan string, 1)
		relDone := make(chan string, 1)
		sess.resizeMu.Lock()
		sess.resizeOps = append(sess.resizeOps,
			sshResizeOp{kind: sshResizeOpWindowChange, cols: 111, rows: 22},
			sshResizeOp{kind: sshResizeOpPTYRequest, name: sshPTYReqFocus, postString: func(m string) bool { focusDone <- m; return true }},
		)
		sess.hasPendingResize = false
		sess.resizeMu.Unlock()

		if r := decodeReply(t, sshPTYRequest(id, `{"name":"release-size@tunn.sh"}`, func(m string) bool { relDone <- m; return true })); r["ok"] != true {
			t.Fatalf("release-size stage B start = %v", r)
		}
		waitSingleAsyncReply(t, focusDone, 3*time.Second)
		waitSingleAsyncReply(t, relDone, 3*time.Second)
		if rc := sshResize(id, 160, 48, 0, 0); rc != 0 {
			t.Fatalf("sshResize(160, 48) = %d, want 0", rc)
		}

		gotWire := waitWireEvents(3)
		wantWire := []string{sshPTYReqFocus, sshPTYReqReleaseSize, "window-change:160x48"}
		if len(gotWire) != len(wantWire) || gotWire[0] != wantWire[0] || gotWire[1] != wantWire[1] || gotWire[2] != wantWire[2] {
			t.Fatalf("stage B wire order = %v, want %v", gotWire, wantWire)
		}
	}

	// 4. select@tunn.sh timeout when server delays reply past timeout_ms.
	selSlowPayload := base64.StdEncoding.EncodeToString(ssh.Marshal(struct{ Unit string }{Unit: "tab-slow"}))
	selSlow := callSSHPTYRequestAsync(t, id, sshPTYRequestPayload{
		Name:       sshPTYReqSelect,
		PayloadB64: selSlowPayload,
		WantReply:  true,
		TimeoutMs:  30,
	})
	if selSlow["code"] != sshErrTimeout {
		close(selectBlock)
		t.Fatalf("select(tab-slow) = %v, want code=%s", selSlow, sshErrTimeout)
	}
	close(selectBlock)

	// 5. In-flight select@tunn.sh when sshClose(id) runs returns session_closed.
	selectBlock2 := make(chan struct{})
	selectEntered2 := make(chan struct{}, 1)
	srv.mu.Lock()
	srv.selectReplyFn = func(unit string) bool {
		if unit == "tab-close" {
			select {
			case selectEntered2 <- struct{}{}:
			default:
			}
			<-selectBlock2
		}
		return true
	}
	srv.mu.Unlock()
	closeCh := make(chan string, 1)
	selClosePayload := base64.StdEncoding.EncodeToString(ssh.Marshal(struct{ Unit string }{Unit: "tab-close"}))
	if r := decodeReply(t, sshPTYRequest(id, mustMarshalJSON(t, sshPTYRequestPayload{
		Name:       sshPTYReqSelect,
		PayloadB64: selClosePayload,
		WantReply:  true,
		TimeoutMs:  5000,
	}), func(m string) bool { closeCh <- m; return true })); r["ok"] != true {
		close(selectBlock2)
		t.Fatalf("select(tab-close) start = %v", r)
	}
	select {
	case <-selectEntered2:
	case <-time.After(2 * time.Second):
		close(selectBlock2)
		t.Fatal("timed out waiting for select(tab-close) on server")
	}

	sshClose(id)
	close(selectBlock2)
	selCloseRes := waitSingleAsyncReply(t, closeCh, 3*time.Second)
	if selCloseRes["code"] != sshErrSessionClosed {
		t.Fatalf("select(tab-close) on sshClose = %v, want code=%s", selCloseRes, sshErrSessionClosed)
	}
	waitSSHSessionRemoved(t, id, 3*time.Second)
}

// TestSSHChannelConnReadDeadlineAndClose verifies that sshChannelConn respects
// SetReadDeadline/SetDeadline (returning os.ErrDeadlineExceeded), resumes
// reading cleanly when the deadline is cleared, and exits its readLoop with no
// leaked goroutine on Close.
func TestSSHChannelConnReadDeadlineAndClose(t *testing.T) {
	clientPipe, serverPipe := net.Pipe()
	defer func() {
		_ = clientPipe.Close()
		_ = serverPipe.Close()
	}()

	// Wrap net.Conn in a minimal ssh.Channel stub.
	ch := &pipeSSHChannel{Conn: clientPipe}
	cc := newSSHChannelConn(ch, "daemon.sock")

	// Past deadline immediately returns os.ErrDeadlineExceeded.
	if err := cc.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetReadDeadline(past): %v", err)
	}
	buf := make([]byte, 16)
	if _, err := cc.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read with past deadline = %v, want os.ErrDeadlineExceeded", err)
	}

	// Future short deadline expires cleanly while blocked.
	if err := cc.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline(future): %v", err)
	}
	if _, err := cc.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read with expired deadline = %v, want os.ErrDeadlineExceeded", err)
	}

	// Clearing deadline allows reading bytes written by the peer.
	if err := cc.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("SetReadDeadline(zero): %v", err)
	}
	go func() {
		_, _ = serverPipe.Write([]byte("hello-unix-http"))
	}()
	n, err := cc.Read(buf[:5])
	if err != nil || string(buf[:n]) != "hello" {
		t.Fatalf("first Read = %q, %v; want hello", string(buf[:n]), err)
	}
	n, err = cc.Read(buf)
	if err != nil || string(buf[:n]) != "-unix-http" {
		t.Fatalf("second Read = %q, %v; want -unix-http", string(buf[:n]), err)
	}

	// Close unblocks readLoop promptly.
	if err := cc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-cc.readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("sshChannelConn readLoop did not exit on Close")
	}
}

type pipeSSHChannel struct {
	net.Conn
}

func (p *pipeSSHChannel) CloseWrite() error { return nil }
func (p *pipeSSHChannel) SendRequest(string, bool, []byte) (bool, error) {
	return false, errors.New("unsupported")
}
func (p *pipeSSHChannel) Stderr() io.ReadWriter { return p.Conn }
