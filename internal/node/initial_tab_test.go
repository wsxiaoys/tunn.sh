package node

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/muxer"
)

func TestValidInitialTab(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{"normal", "tab-7", "tab-7", true},
		{"trimmed", "  block:42 \t ", "block:42", true},
		{"max_len", strings.Repeat("a", 256), strings.Repeat("a", 256), true},
		{"empty", "", "", false},
		{"spaces_only", "   ", "", false},
		{"too_long", strings.Repeat("a", 257), "", false},
		{"nul_char", "tab\x001", "", false},
		{"newline", "tab\n1", "", false},
		{"escape", "tab\x1b[31m", "", false},
		{"del_char", "tab\x7f1", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := validInitialTab(tc.in)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("validInitialTab(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestSessionInitialTabEnvHandling(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go srv.serveConn(c)
		}
	}()

	dialClient := func(t *testing.T) *ssh.Client {
		t.Helper()
		raw, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		cc, chans, reqs, err := ssh.NewClientConn(raw, l.Addr().String(), &ssh.ClientConfig{
			User:            "dev",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		})
		if err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
		client := ssh.NewClient(cc, chans, reqs)
		t.Cleanup(func() { _ = client.Close() })
		return client
	}

	t.Run("accepted_before_start_and_not_leaked_to_child_env", func(t *testing.T) {
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if err := sess.Setenv(initialTabEnvName, "  tab-42  "); err != nil {
			t.Fatalf("Setenv(%s) failed: %v", initialTabEnvName, err)
		}
		// Run a command that prints TUNN_INITIAL_TAB if present in child env.
		out, err := sess.Output("printf '%s' \"${TUNN_INITIAL_TAB:-unset}\"")
		if err != nil {
			t.Fatalf("Output: %v", err)
		}
		if string(out) != "unset" {
			t.Fatalf("TUNN_INITIAL_TAB leaked to child env: got %q, want %q", string(out), "unset")
		}
	})

	t.Run("empty_value_clears_earlier_initial_tab_and_rejects_after_start", func(t *testing.T) {
		// Verify empty TUNN_INITIAL_TAB directly clears an earlier selectedUnit
		// before start, and is rejected once started.
		s := &session{
			srv:  newInnerServer(hostKey(t), ""),
			ch:   discardSSHChannel{},
			done: make(chan struct{}),
		}
		reqs := make(chan *ssh.Request, 4)
		doneServe := make(chan struct{})
		go func() {
			defer close(doneServe)
			s.serve(reqs)
		}()

		envPayload := func(name, val string) []byte {
			return ssh.Marshal(struct{ Name, Value string }{name, val})
		}

		// Set initial tab -> accepted and stored.
		r1 := &ssh.Request{Type: "env", WantReply: false, Payload: envPayload(initialTabEnvName, "tab-1")}
		reqs <- r1
		// Empty value -> clears selectedUnit.
		r2 := &ssh.Request{Type: "env", WantReply: false, Payload: envPayload(initialTabEnvName, "   ")}
		reqs <- r2
		close(reqs)
		<-doneServe

		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "" {
			t.Fatalf("selectedUnit after empty TUNN_INITIAL_TAB = %q, want empty", selected)
		}

		// Over SSH client: empty value accepted before start and rejected after start.
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if err := sess.Setenv(initialTabEnvName, "tab-first"); err != nil {
			t.Fatalf("Setenv tab-first failed: %v", err)
		}
		if err := sess.Setenv(initialTabEnvName, "   "); err != nil {
			t.Fatalf("Setenv empty %s failed: %v", initialTabEnvName, err)
		}
		if err := sess.Start("sleep 5"); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := sess.Setenv(initialTabEnvName, "   "); err == nil {
			t.Fatal("expected empty TUNN_INITIAL_TAB after start to be rejected")
		}
	})

	t.Run("invalid_values_rejected", func(t *testing.T) {
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if err := sess.Setenv(initialTabEnvName, "bad\x1btab"); err == nil {
			t.Fatal("expected control-char TUNN_INITIAL_TAB to be rejected")
		}
		if err := sess.Setenv(initialTabEnvName, strings.Repeat("x", 257)); err == nil {
			t.Fatal("expected oversized TUNN_INITIAL_TAB to be rejected")
		}
	})

	t.Run("rejected_after_start", func(t *testing.T) {
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if err := sess.Start("sleep 5"); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := sess.Setenv(initialTabEnvName, "tab-late"); err == nil {
			t.Fatal("expected TUNN_INITIAL_TAB after start to be rejected")
		}
	})
}

type failingInitialTabProtoSource struct {
	mu          sync.Mutex
	failID      string
	openedOrder []string
	streams     map[string]*fakeProtoStream
}

func (s *failingInitialTabProtoSource) Source(_ context.Context, _ muxer.Query, id string) (muxer.ProtoStream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.openedOrder = append(s.openedOrder, id)
	if id != "" && id == s.failID {
		return nil, errors.New("unit not found: " + id)
	}
	resolved := id
	if resolved == "" {
		resolved = "block:default"
	}
	st := newFakeProtoStream(resolved)
	if s.streams == nil {
		s.streams = map[string]*fakeProtoStream{}
	}
	s.streams[resolved] = st
	return &unitProtoStream{
		replayingProtoStream: &replayingProtoStream{
			fakeProtoStream: st,
			replayFunc: func(context.Context) ([]byte, error) {
				return []byte("REPLAY[" + resolved + "]"), nil
			},
		},
	}, nil
}

func TestRunProtoInitialTabDirectAttachAndFallback(t *testing.T) {
	t.Parallel()
	t.Run("attaches_directly_to_selectedUnit", func(t *testing.T) {
		t.Parallel()
		src := &failingInitialTabProtoSource{}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:          srv,
			ch:           ch,
			pty:          &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			selectedUnit: "block:7",
			done:         make(chan struct{}),
		}

		go sess.runProto(src)
		waitOutput(t, ch, protoAttachReset+"REPLAY[block:7]")

		src.mu.Lock()
		order := append([]string(nil), src.openedOrder...)
		src.mu.Unlock()
		if len(order) != 1 || order[0] != "block:7" {
			t.Fatalf("openedOrder = %v, want [block:7]", order)
		}

		sess.hangup()
		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after hangup")
		}
	})

	t.Run("stale_initial_tab_falls_back_to_default_unit", func(t *testing.T) {
		t.Parallel()
		src := &failingInitialTabProtoSource{failID: "block:stale"}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:          srv,
			ch:           ch,
			pty:          &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			selectedUnit: "block:stale",
			done:         make(chan struct{}),
		}

		go sess.runProto(src)
		waitOutput(t, ch, protoAttachReset+"REPLAY[block:default]")

		src.mu.Lock()
		order := append([]string(nil), src.openedOrder...)
		src.mu.Unlock()
		if len(order) != 2 || order[0] != "block:stale" || order[1] != "" {
			t.Fatalf("openedOrder = %v, want [block:stale \"\"]", order)
		}

		sess.mu.Lock()
		selected := sess.selectedUnit
		sess.mu.Unlock()
		if selected != "block:default" {
			t.Fatalf("selectedUnit after fallback = %q, want %q", selected, "block:default")
		}

		// Session remains alive and interactive on the fallback unit.
		ch.feedInput("ok")
		waitOutput(t, ch, "[block:default]ok")

		sess.hangup()
		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after hangup")
		}
	})

	t.Run("does_not_fallback_after_explicit_switchCh_retarget_fails", func(t *testing.T) {
		t.Parallel()
		enteredInitial := make(chan struct{})
		releaseInitial := make(chan struct{})
		src := &retargetRaceProtoSource{
			enteredInitial: enteredInitial,
			releaseInitial: releaseInitial,
			failID:         "block:bad-retarget",
		}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:          srv,
			ch:           ch,
			pty:          &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			selectedUnit: "block:init",
			done:         make(chan struct{}),
		}

		go sess.runProto(src)

		select {
		case <-enteredInitial:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial src.Source")
		}

		// Queue an explicit retarget while initial Source is in flight, then let
		// initial Source fail. runProto must switch to block:bad-retarget and
		// MUST NOT fall back to "" when block:bad-retarget fails!
		if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:bad-retarget"}); err != nil {
			t.Fatalf("tabAction select: %v", err)
		}
		close(releaseInitial)

		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after explicit retarget failed")
		}

		src.mu.Lock()
		order := append([]string(nil), src.openedOrder...)
		src.mu.Unlock()
		if len(order) != 2 || order[0] != "block:init" || order[1] != "block:bad-retarget" {
			t.Fatalf("openedOrder = %v, want [block:init block:bad-retarget] (no default fallback)", order)
		}
	})

	t.Run("early_switchCh_before_first_stream_uses_protoAttachReset", func(t *testing.T) {
		t.Parallel()
		enteredInitial := make(chan struct{})
		releaseInitial := make(chan struct{})
		src := &retargetRaceProtoSource{
			enteredInitial: enteredInitial,
			releaseInitial: releaseInitial,
		}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:          srv,
			ch:           ch,
			pty:          &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			selectedUnit: "block:init",
			done:         make(chan struct{}),
		}

		go sess.runProto(src)

		select {
		case <-enteredInitial:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial src.Source")
		}

		if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:good-retarget"}); err != nil {
			t.Fatalf("tabAction select: %v", err)
		}
		close(releaseInitial)

		waitOutput(t, ch, protoAttachReset+"REPLAY[block:good-retarget]")
		if strings.Contains(ch.output(), "\x1b[3J") {
			t.Fatalf("first stream write after early retarget must use protoAttachReset, not protoSwitchReset: %q", ch.output())
		}

		sess.hangup()
		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after hangup")
		}
	})
}

type retargetRaceProtoSource struct {
	mu             sync.Mutex
	enteredInitial chan struct{}
	releaseInitial chan struct{}
	failID         string
	openedOrder    []string
}

func (s *retargetRaceProtoSource) Source(_ context.Context, _ muxer.Query, id string) (muxer.ProtoStream, error) {
	s.mu.Lock()
	s.openedOrder = append(s.openedOrder, id)
	s.mu.Unlock()
	if id == "block:init" {
		close(s.enteredInitial)
		<-s.releaseInitial
		return nil, errors.New("stale initial")
	}
	if s.failID != "" && id == s.failID {
		return nil, errors.New("retarget failed: " + id)
	}
	st := newFakeProtoStream(id)
	return &unitProtoStream{
		replayingProtoStream: &replayingProtoStream{
			fakeProtoStream: st,
			replayFunc: func(context.Context) ([]byte, error) {
				return []byte("REPLAY[" + id + "]"), nil
			},
		},
	}, nil
}

func TestShellAttachInitialTabAndFallback(t *testing.T) {
	t.Run("selects_initial_tab_and_retargets_attach_retargeter", func(t *testing.T) {
		var focusedCalls [][]string
		focusedWin := "win-1"
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "focus-window" {
				focusedCalls = append(focusedCalls, append([]string{name}, args...))
				focusedWin = args[len(args)-1]
				return nil, nil
			}
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"` + focusedWin + `","focused":true}]}`), nil
			}
			return nil, nil
		})

		s := &session{
			srv:          &innerServer{shell: "tuios attach work"},
			ch:           discardSSHChannel{},
			selectedUnit: "win-2",
			done:         make(chan struct{}),
		}
		m, cmd := s.shellAttach()
		if m == nil || m.Name() != "tuios" {
			t.Fatalf("muxer = %v, want tuios", m)
		}
		if want := "tuios -s work pane-view -w win-2"; cmd != want {
			t.Fatalf("shellAttach cmd = %q, want %q", cmd, want)
		}
		if len(focusedCalls) != 1 || focusedCalls[0][len(focusedCalls[0])-1] != "win-2" {
			t.Fatalf("expected focus-window call for win-2, got %v", focusedCalls)
		}
		// tuios uses native focus: shellAttach must clear s.selectedUnit back to ""
		// instead of pinning the initial tab forever.
		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "" {
			t.Fatalf("tuios selectedUnit after shellAttach = %q, want empty", selected)
		}
	})

	t.Run("zellij_selects_initial_tab_and_leaves_selectedUnit_empty", func(t *testing.T) {
		var cliCalls [][]string
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			cliCalls = append(cliCalls, append([]string{name}, args...))
			return nil, nil
		})

		s := &session{
			srv:          &innerServer{shell: "zellij attach work"},
			ch:           discardSSHChannel{},
			selectedUnit: "2",
			done:         make(chan struct{}),
		}
		m, cmd := s.shellAttach()
		if m == nil || m.Name() != "zellij" {
			t.Fatalf("muxer = %v, want zellij", m)
		}
		if want := "zellij attach work"; cmd != want {
			t.Fatalf("shellAttach cmd = %q, want %q", cmd, want)
		}
		if len(cliCalls) == 0 {
			t.Fatal("expected zellij SelectTab CLI call")
		}
		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "" {
			t.Fatalf("zellij selectedUnit after shellAttach = %q, want empty", selected)
		}
	})

	t.Run("concurrent_tabAction_modifying_selectedUnit_is_not_clobbered", func(t *testing.T) {
		enteredSelect := make(chan struct{})
		releaseSelect := make(chan struct{})
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "focus-window" {
				close(enteredSelect)
				<-releaseSelect
				return nil, nil
			}
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"win-2","focused":true}]}`), nil
			}
			return nil, nil
		})

		s := &session{
			srv:          &innerServer{shell: "tuios attach work"},
			ch:           discardSSHChannel{},
			selectedUnit: "win-2",
			done:         make(chan struct{}),
		}
		doneAttach := make(chan struct{})
		go func() {
			defer close(doneAttach)
			_, _ = s.shellAttach()
		}()

		select {
		case <-enteredSelect:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for SelectTab during shellAttach")
		}

		// Simulate a concurrent tabAction updating s.selectedUnit while
		// shellAttach is inside m.SelectTab.
		s.mu.Lock()
		s.selectedUnit = "win-concurrent"
		s.mu.Unlock()
		close(releaseSelect)

		select {
		case <-doneAttach:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for shellAttach to return")
		}

		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "win-concurrent" {
			t.Fatalf("shellAttach clobbered concurrent selectedUnit: got %q, want %q", selected, "win-concurrent")
		}
	})

	t.Run("no_active_muxer_clears_selectedUnit", func(t *testing.T) {
		s := &session{
			srv:          &innerServer{shell: "/bin/sh"},
			ch:           discardSSHChannel{},
			selectedUnit: "orphan-tab",
			done:         make(chan struct{}),
		}
		m, cmd := s.shellAttach()
		if m != nil {
			t.Fatalf("muxer = %v, want nil", m)
		}
		if cmd != "/bin/sh" {
			t.Fatalf("cmd = %q, want /bin/sh", cmd)
		}
		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "" {
			t.Fatalf("selectedUnit when m == nil = %q, want empty", selected)
		}
	})

	t.Run("stale_initial_tab_clears_selectedUnit_and_falls_back_to_default_attach", func(t *testing.T) {
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "focus-window" {
				return nil, errors.New("window not found")
			}
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"win-1","focused":true}]}`), nil
			}
			return nil, nil
		})

		s := &session{
			srv:          &innerServer{shell: "tuios attach work"},
			ch:           discardSSHChannel{},
			selectedUnit: "win-stale",
			done:         make(chan struct{}),
		}
		m, cmd := s.shellAttach()
		if m == nil || m.Name() != "tuios" {
			t.Fatalf("muxer = %v, want tuios", m)
		}
		if want := "tuios attach work"; cmd != want {
			t.Fatalf("shellAttach fallback cmd = %q, want %q", cmd, want)
		}
		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "" {
			t.Fatalf("selectedUnit after stale fallback = %q, want empty", selected)
		}
	})
}
