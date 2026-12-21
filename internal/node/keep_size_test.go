package node

import (
	"net"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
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
		checkCmd := "printf '%s' \"${TUNN_KEEP_SIZE:-unset}\""
		if runtime.GOOS == "windows" {
			checkCmd = `if ($env:TUNN_KEEP_SIZE) { Write-Output $env:TUNN_KEEP_SIZE } else { Write-Output unset }`
		}
		out, err := sess.Output(checkCmd)
		if err != nil {
			t.Fatalf("Output: %v", err)
		}
		if strings.TrimSpace(string(out)) != "unset" {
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
		sleepCmd := "sleep 5"
		if runtime.GOOS == "windows" {
			sleepCmd = "Start-Sleep -Seconds 5"
		}
		if err := sess.Start(sleepCmd); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := sess.Setenv(keepSizeEnvName, "1"); err == nil {
			t.Fatal("expected TUNN_KEEP_SIZE after start to be rejected")
		}
	})
}

func TestRunProtoKeepSizeSkipsInitialResizeAndResumesOnWindowChange(t *testing.T) {
	t.Parallel()
	st := newFakeProtoStream("unit-1")
	st.curCols, st.curRows = 180, 48
	src := &fakeProtoSource{fixedStream: st}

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

	eventually(t, 2*time.Second, "stream to be attached to session", func() bool {
		sess.mu.Lock()
		attached := sess.proto == st
		sess.mu.Unlock()
		return attached
	})

	src.mu.Lock()
	if len(src.queries) != 1 || !src.queries[0].KeepSize {
		src.mu.Unlock()
		t.Fatalf("Source queries = %+v, want KeepSize=true", src.queries)
	}
	src.mu.Unlock()

	// Initial attach must NOT have called Resize on the stream.
	st.mu.Lock()
	if len(st.sizes) != 0 {
		st.mu.Unlock()
		t.Fatalf("unexpected initial Resize in keepSize mode: %+v", st.sizes)
	}
	st.mu.Unlock()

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
	st.mu.Lock()
	if len(st.sizes) != 1 || st.sizes[0] != [2]uint16{90, 30} {
		st.mu.Unlock()
		t.Fatalf("resizes after window-change = %+v, want [[90 30]]", st.sizes)
	}
	st.mu.Unlock()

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
	st.mu.Lock()
	rc := st.releaseCount
	st.mu.Unlock()
	if rc != 1 {
		t.Fatalf("releaseCount = %d, want 1", rc)
	}

	sess.hangup()
	<-sess.done
}
