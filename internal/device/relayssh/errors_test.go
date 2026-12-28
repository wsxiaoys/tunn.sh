package relayssh

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/x/link"
)

func TestRelayRefusedClassification(t *testing.T) {
	t.Parallel()

	orig := &ssh.OpenChannelError{
		Reason:  ssh.ConnectionFailed,
		Message: "node-3.tunn: node is offline for 3s",
	}
	wrapped := wrapRelayRefusal(orig)
	if wrapped.Error() != orig.Error() {
		t.Fatalf("wrapped.Error() = %q, want %q", wrapped.Error(), orig.Error())
	}
	if !errors.Is(wrapped, ErrRelayRefused) {
		t.Fatal("errors.Is(wrapped, ErrRelayRefused) = false, want true")
	}
	if !RelayRefused(wrapped) {
		t.Fatal("RelayRefused(wrapped) = false, want true")
	}
	if !RelayRefused(orig) {
		t.Fatal("RelayRefused(orig) = false, want true")
	}
	var oce *ssh.OpenChannelError
	if !errors.As(wrapped, &oce) || oce.Message != orig.Message {
		t.Fatalf("errors.As(*ssh.OpenChannelError) failed: %v", oce)
	}
	var rr interface{ RelayRefused() bool }
	if !errors.As(wrapped, &rr) || !rr.RelayRefused() {
		t.Fatal("errors.As(interface{ RelayRefused() bool }) failed")
	}
	if relayConnDead(wrapped) {
		t.Fatal("relayConnDead(wrapped) = true, want false")
	}
	var fe interface{ Fatal() bool }
	if errors.As(wrapped, &fe) && fe.Fatal() {
		t.Fatal("ConnectionFailed refusal reported Fatal()=true, want false")
	}

	prohibited := wrapRelayRefusal(&ssh.OpenChannelError{
		Reason:  ssh.Prohibited,
		Message: "permission denied",
	})
	if !errors.As(prohibited, &fe) || !fe.Fatal() {
		t.Fatal("Prohibited refusal did not report Fatal()=true")
	}

	// Unrelated errors must not be classified as refusals.
	unrelated := fmt.Errorf("unrelated: %w", context.DeadlineExceeded)
	if wrapRelayRefusal(unrelated) != unrelated {
		t.Fatal("wrapRelayRefusal wrapped an unrelated error")
	}
	if RelayRefused(unrelated) {
		t.Fatal("RelayRefused(unrelated) = true, want false")
	}
	if RelayRefused(nil) {
		t.Fatal("RelayRefused(nil) = true, want false")
	}
}

func TestDialRelayRefusalWrapsOpenChannelError(t *testing.T) {
	t.Parallel()

	fr := startFakeRelay(t, link.PunchResp{OK: true}, nil)
	fr.refuseDirect.Store(true)
	c := NewRelayClient(RelayClientConfig{
		Relay:   fr.addr,
		Target:  "gpu.tunn",
		Port:    "22",
		Signer:  testSigner(t),
		HostKey: ssh.FixedHostKey(fr.pub),
		Pool:    newTestPool(t),
	})
	defer c.Close()

	_, err := c.DialRelay(context.Background())
	if err == nil {
		t.Fatal("DialRelay unexpectedly succeeded when relay refused direct-tcpip")
	}
	if !errors.Is(err, ErrRelayRefused) {
		t.Fatalf("errors.Is(err, ErrRelayRefused) = false for err=%v", err)
	}
	if !RelayRefused(err) {
		t.Fatalf("RelayRefused(err) = false for err=%v", err)
	}
	var oce *ssh.OpenChannelError
	if !errors.As(err, &oce) {
		t.Fatalf("errors.As(err, &oce) = false for err=%v", err)
	}
	var rr interface{ RelayRefused() bool }
	if !errors.As(err, &rr) || !rr.RelayRefused() {
		t.Fatalf("errors.As(err, RelayRefused()) = false for err=%v", err)
	}
}
