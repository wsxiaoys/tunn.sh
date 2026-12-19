package ssh443

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestDialURLWithOptionsInvokesControlCallback(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Accept and close so the dial doesn't stall if ctrl succeeds.
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	t.Run("ws_control_invoked_and_error_propagated", func(t *testing.T) {
		var calls atomic.Int32
		sentinel := errors.New("protect rejected socket")
		ctrl := func(network, address string, c syscall.RawConn) error {
			calls.Add(1)
			return sentinel
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := DialURLWithOptions(ctx, "ws://"+ln.Addr().String(), signer, ctrl, nil)
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(err, sentinel) {
			t.Fatalf("DialURLWithOptions(ws) err = %v, want %v", err, sentinel)
		}
		if calls.Load() != 1 {
			t.Fatalf("ctrl called %d times, want 1", calls.Load())
		}
	})

	t.Run("wss_control_invoked", func(t *testing.T) {
		var calls atomic.Int32
		sentinel := errors.New("protect rejected wss socket")
		ctrl := func(network, address string, c syscall.RawConn) error {
			calls.Add(1)
			return sentinel
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := DialURLWithOptions(ctx, "wss://"+ln.Addr().String(), signer, ctrl, nil)
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(err, sentinel) {
			t.Fatalf("DialURLWithOptions(wss) err = %v, want %v", err, sentinel)
		}
		if calls.Load() != 1 {
			t.Fatalf("ctrl called %d times, want 1", calls.Load())
		}
	})
}
