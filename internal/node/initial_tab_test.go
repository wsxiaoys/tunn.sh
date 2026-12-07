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

	t.Run("empty_value_accepted_quietly", func(t *testing.T) {
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if err := sess.Setenv(initialTabEnvName, "   "); err != nil {
			t.Fatalf("Setenv empty %s failed: %v", initialTabEnvName, err)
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
	t.Run("attaches_directly_to_selectedUnit", func(t *testing.T) {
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
