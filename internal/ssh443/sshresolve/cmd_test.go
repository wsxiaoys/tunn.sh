package sshresolve

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func startCmdTestSSHServer(t *testing.T, handler func(cmd string, stdout, stderr io.Writer) int) (string, ssh.Signer) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{}, nil
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				ssc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer ssc.Close()
				go ssh.DiscardRequests(reqs)
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for req := range chReqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var p struct{ Command string }
							if err := ssh.Unmarshal(req.Payload, &p); err != nil {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								return
							}
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
							code := handler(p.Command, ch, ch.Stderr())
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&struct{ Status uint32 }{Status: uint32(code)}))
							return
						}
					}()
				}
			}(c)
		}
	}()
	return ln.Addr().String(), clientSigner
}

func testDialForServer(t *testing.T, signer ssh.Signer) RelayDialFunc {
	t.Helper()
	dataDir := t.TempDir()
	return func(ctx context.Context, opts RelayDialOptions) (*ssh.Client, bool, error) {
		opts.Signers = []ssh.Signer{signer}
		opts.Mode = "off"
		opts.DataDir = dataDir
		opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
		opts.UserHome = func() (string, error) { return dataDir, nil }
		return DialRelaySSH(ctx, opts)
	}
}

func TestRunRelayCommandWithDial(t *testing.T) {
	t.Parallel()

	t.Run("success_and_stderr_sink", func(t *testing.T) {
		t.Parallel()
		addr, signer := startCmdTestSSHServer(t, func(cmd string, stdout, stderr io.Writer) int {
			_, _ = io.WriteString(stderr, "progress line\n")
			_, _ = io.WriteString(stdout, "ran:"+cmd)
			return 0
		})
		var sink bytes.Buffer
		out, err := RunRelayCommandWithDial(context.Background(), RelayDialOptions{Relay: addr, User: "tunn"}, "sync linux/amd64", testDialForServer(t, signer), &sink)
		if err != nil {
			t.Fatalf("RunRelayCommandWithDial: %v", err)
		}
		if string(out) != "ran:sync linux/amd64" {
			t.Errorf("stdout = %q, want %q", string(out), "ran:sync linux/amd64")
		}
		if sink.String() != "progress line\n" {
			t.Errorf("stderrSink = %q, want %q", sink.String(), "progress line\n")
		}
	})

	t.Run("remote_failure_wraps_RelayCommandError", func(t *testing.T) {
		t.Parallel()
		addr, signer := startCmdTestSSHServer(t, func(_ string, _, stderr io.Writer) int {
			_, _ = io.WriteString(stderr, "tunn.sh: denied\n")
			return 1
		})
		_, err := RunRelayCommandWithDial(context.Background(), RelayDialOptions{Relay: addr, User: "tunn"}, "info --json", testDialForServer(t, signer), nil)
		if err == nil {
			t.Fatal("expected error")
		}
		var cmdErr *RelayCommandError
		if !errors.As(err, &cmdErr) || cmdErr.Stderr != "tunn.sh: denied" {
			t.Fatalf("err = %v, want *RelayCommandError with stderr %q", err, "tunn.sh: denied")
		}
	})

	t.Run("context_cancel_unblocks_running_command", func(t *testing.T) {
		t.Parallel()
		block := make(chan struct{})
		t.Cleanup(func() { close(block) })
		addr, signer := startCmdTestSSHServer(t, func(_ string, _, _ io.Writer) int {
			<-block
			return 0
		})
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		_, err := RunRelayCommandWithDial(ctx, RelayDialOptions{Relay: addr, User: "tunn"}, "slow", testDialForServer(t, signer), nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestOpenRelayCommandStreamWithDial(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		addr, signer := startCmdTestSSHServer(t, func(cmd string, stdout, _ io.Writer) int {
			_, _ = io.WriteString(stdout, "payload:"+cmd)
			return 0
		})
		rc, err := OpenRelayCommandStreamWithDial(context.Background(), RelayDialOptions{Relay: addr, User: "tunn"}, "download linux/amd64", testDialForServer(t, signer))
		if err != nil {
			t.Fatalf("OpenRelayCommandStreamWithDial: %v", err)
		}
		body, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if string(body) != "payload:download linux/amd64" {
			t.Errorf("body = %q, want %q", string(body), "payload:download linux/amd64")
		}
	})

	t.Run("remote_nonzero_surfaces_on_close", func(t *testing.T) {
		t.Parallel()
		addr, signer := startCmdTestSSHServer(t, func(_ string, stdout, stderr io.Writer) int {
			_, _ = io.WriteString(stdout, "partial-bytes")
			_, _ = io.WriteString(stderr, "tunn.sh: binary unavailable\n")
			return 1
		})
		rc, err := OpenRelayCommandStreamWithDial(context.Background(), RelayDialOptions{Relay: addr, User: "tunn"}, "download linux/amd64", testDialForServer(t, signer))
		if err != nil {
			t.Fatalf("OpenRelayCommandStreamWithDial: %v", err)
		}
		_, _ = io.ReadAll(rc)
		err = rc.Close()
		if err == nil || !strings.Contains(err.Error(), "binary unavailable") {
			t.Fatalf("Close err = %v, want remote stderr", err)
		}
	})

	t.Run("early_close_before_eof_does_not_hang", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		addr, signer := startCmdTestSSHServer(t, func(_ string, stdout, _ io.Writer) int {
			_, _ = io.WriteString(stdout, "first-chunk")
			<-release
			return 0
		})
		rc, err := OpenRelayCommandStreamWithDial(context.Background(), RelayDialOptions{Relay: addr, User: "tunn"}, "download linux/amd64", testDialForServer(t, signer))
		if err != nil {
			t.Fatalf("OpenRelayCommandStreamWithDial: %v", err)
		}
		buf := make([]byte, 5)
		if _, err := io.ReadFull(rc, buf); err != nil {
			t.Fatalf("ReadFull: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- rc.Close() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("early Close err = %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("early Close hung waiting for remote stream")
		}
	})
}
