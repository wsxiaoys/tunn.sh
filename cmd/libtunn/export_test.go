package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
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
	if got := decodeReply(t, socksReset(addr)); got["ok"] != true {
		t.Fatalf("reset = %v, want ok", got)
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
