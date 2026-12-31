package ssh443

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func testSSHConnSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sg, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return sg
}

func TestDialSSHConnSuccessAndClearsDeadline(t *testing.T) {
	t.Parallel()
	hostSigner := testSSHConnSigner(t)
	clientSigner := testSSHConnSigner(t)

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
		c2, err := ln.Accept()
		if err != nil {
			return
		}
		defer c2.Close()
		ssc, chans, reqs, err := ssh.NewServerConn(c2, srvCfg)
		if err != nil {
			return
		}
		defer ssc.Close()
		go func() {
			for r := range reqs {
				if r.WantReply {
					_ = r.Reply(true, []byte("pong"))
				}
			}
		}()
		for ch := range chans {
			_ = ch.Reject(ssh.Prohibited, "unused")
		}
	}()

	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	cfg := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(hostSigner.PublicKey()),
	}
	client, err := DialSSHConn(ctx, c1, ln.Addr().String(), cfg)
	if err != nil {
		t.Fatalf("DialSSHConn: %v", err)
	}
	defer client.Close()

	// Wait past the handshake context deadline to verify DialSSHConn cleared
	// the connection deadline and detached its AfterFunc on success.
	time.Sleep(450 * time.Millisecond)
	ok, payload, err := client.SendRequest("ping@test", true, nil)
	if err != nil || !ok || string(payload) != "pong" {
		t.Fatalf("SendRequest after handshake deadline = (%v, %q, %v), want (true, pong, nil)", ok, payload, err)
	}
}

func TestDialSSHConnDeadlineAndCancel(t *testing.T) {
	t.Parallel()
	clientSigner := testSSHConnSigner(t)
	cfg := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}

	t.Run("already_canceled", func(t *testing.T) {
		t.Parallel()
		local, remote := net.Pipe()
		t.Cleanup(func() { _ = local.Close(); _ = remote.Close() })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := DialSSHConn(ctx, remote, "tunn.sh:22", cfg)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		_ = local.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		if _, rerr := local.Read(make([]byte, 1)); !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrClosedPipe) {
			t.Fatalf("far end Read err = %v, want EOF/ErrClosedPipe", rerr)
		}
	})

	t.Run("deadline_exceeded", func(t *testing.T) {
		t.Parallel()
		local, remote := net.Pipe()
		t.Cleanup(func() { _ = local.Close(); _ = remote.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()

		_, err := DialSSHConn(ctx, remote, "tunn.sh:22", cfg)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		_ = local.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		if _, rerr := local.Read(make([]byte, 1)); !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrClosedPipe) {
			t.Fatalf("far end Read err = %v, want EOF/ErrClosedPipe", rerr)
		}
	})

	t.Run("mid_handshake_cancel", func(t *testing.T) {
		t.Parallel()
		local, remote := net.Pipe()
		t.Cleanup(func() { _ = local.Close(); _ = remote.Close() })
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)

		_, err := DialSSHConn(ctx, remote, "tunn.sh:22", cfg)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		_ = local.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		if _, rerr := local.Read(make([]byte, 1)); !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrClosedPipe) {
			t.Fatalf("far end Read err = %v, want EOF/ErrClosedPipe", rerr)
		}
	})
}
