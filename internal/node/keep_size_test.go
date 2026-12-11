package node

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/muxer"
)

func TestParseKeepSize(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in     string
		want   bool
		wantOK bool
	}{
		{"1", true, true},
		{" 1 ", true, true},
		{"true", true, true},
		{"TRUE", true, true},
		{"0", false, true},
		{"false", false, true},
		{"", false, true},
		{"   ", false, true},
		{"yes", false, false},
		{"2", false, false},
		{"invalid", false, false},
	}
	for _, tc := range cases {
		got, ok := parseKeepSize(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("parseKeepSize(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestSessionKeepSizeEnvHandling(t *testing.T) {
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

		if err := sess.Setenv(keepSizeEnvName, "1"); err != nil {
			t.Fatalf("Setenv(%s=1) failed: %v", keepSizeEnvName, err)
		}
		out, err := sess.Output("printf '%s' \"${TUNN_KEEP_SIZE:-unset}\"")
		if err != nil {
			t.Fatalf("Output: %v", err)
		}
		if string(out) != "unset" {
			t.Fatalf("TUNN_KEEP_SIZE leaked to child env: got %q, want %q", string(out), "unset")
		}
	})

	t.Run("invalid_value_rejected_and_rejected_after_start", func(t *testing.T) {
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if err := sess.Setenv(keepSizeEnvName, "bogus"); err == nil {
			t.Fatal("expected invalid TUNN_KEEP_SIZE to be rejected")
		}
		if err := sess.Setenv(keepSizeEnvName, "1"); err != nil {
			t.Fatalf("Setenv(1): %v", err)
		}
		if err := sess.Setenv(keepSizeEnvName, "0"); err != nil {
			t.Fatalf("Setenv(0): %v", err)
		}
		if err := sess.Start("sleep 5"); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := sess.Setenv(keepSizeEnvName, "1"); err == nil {
			t.Fatal("expected TUNN_KEEP_SIZE after start to be rejected")
		}
	})
}

type keepSizeFakeStream struct {
	*fakeProtoStream
	sMu          sync.Mutex
	resizes      [][2]uint16
	releaseCount int
	curCols      uint16
	curRows      uint16
}

func (f *keepSizeFakeStream) Resize(cols, rows uint16) error {
	f.sMu.Lock()
	f.resizes = append(f.resizes, [2]uint16{cols, rows})
	f.curCols, f.curRows = cols, rows
	f.sMu.Unlock()
	return f.fakeProtoStream.Resize(cols, rows)
}

func (f *keepSizeFakeStream) ReleaseSize() error {
	f.sMu.Lock()
	f.releaseCount++
	f.sMu.Unlock()
	return nil
}

func (f *keepSizeFakeStream) CurrentSize() (uint16, uint16) {
	f.sMu.Lock()
	defer f.sMu.Unlock()
	return f.curCols, f.curRows
}

type keepSizeFakeSource struct {
	mu      sync.Mutex
	queries []muxer.Query
	stream  *keepSizeFakeStream
}

func (s *keepSizeFakeSource) Source(_ context.Context, q muxer.Query, _ string) (muxer.ProtoStream, error) {
	s.mu.Lock()
	s.queries = append(s.queries, q)
	st := s.stream
	s.mu.Unlock()
	return st, nil
}

func TestRunProtoKeepSizeSkipsInitialResizeAndResumesOnWindowChange(t *testing.T) {
	t.Parallel()
	st := &keepSizeFakeStream{
		fakeProtoStream: newFakeProtoStream("unit-1"),
		curCols:         180,
		curRows:         48,
	}
	src := &keepSizeFakeSource{stream: st}

	ch := newFakeSSHChannel()
	defer ch.Close()
	sess := &session{
		srv:      newInnerServer(hostKey(t), ""),
		ch:       ch,
		done:     make(chan struct{}),
		pty:      &ptyRequest{Term: "xterm-256color", Cols: 120, Rows: 24},
		keepSize: true,
	}
	go sess.runProto(src)

	// Wait for stream to be attached to session.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sess.mu.Lock()
		attached := sess.proto == st
		sess.mu.Unlock()
		if attached {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	src.mu.Lock()
	if len(src.queries) != 1 || !src.queries[0].KeepSize {
		src.mu.Unlock()
		t.Fatalf("Source queries = %+v, want KeepSize=true", src.queries)
	}
	src.mu.Unlock()

	// Initial attach must NOT have called Resize on the stream.
	st.sMu.Lock()
	if len(st.resizes) != 0 {
		st.sMu.Unlock()
		t.Fatalf("unexpected initial Resize in keepSize mode: %+v", st.resizes)
	}
	st.sMu.Unlock()

	// session.state() must report Cols/Rows from ProtoSizer.
	state := sess.state()
	if state.Cols != 180 || state.Rows != 48 {
		t.Fatalf("state geometry = %dx%d, want 180x48", state.Cols, state.Rows)
	}

	// Explicit window-change clears keepSize and forwards Resize.
	sess.resizePixels(90, 30, 0, 0)
	sess.mu.Lock()
	ks := sess.keepSize
	sess.mu.Unlock()
	if ks {
		t.Fatal("keepSize still true after explicit window-change")
	}
	st.sMu.Lock()
	if len(st.resizes) != 1 || st.resizes[0] != [2]uint16{90, 30} {
		st.sMu.Unlock()
		t.Fatalf("resizes after window-change = %+v, want [[90 30]]", st.resizes)
	}
	st.sMu.Unlock()

	// releaseSize re-enables keepSize and calls ProtoSizeReleaser.ReleaseSize.
	if err := sess.releaseSize(); err != nil {
		t.Fatalf("releaseSize: %v", err)
	}
	sess.mu.Lock()
	ks = sess.keepSize
	sess.mu.Unlock()
	if !ks {
		t.Fatal("keepSize false after releaseSize")
	}
	st.sMu.Lock()
	rc := st.releaseCount
	st.sMu.Unlock()
	if rc != 1 {
		t.Fatalf("releaseCount = %d, want 1", rc)
	}

	sess.hangup()
	<-sess.done
}
