package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

func newTestSigner(t *testing.T) gossh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func dialSSH(t *testing.T, addr string, signer gossh.Signer) *gossh.Client {
	t.Helper()
	c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func runSSH(t *testing.T, c *gossh.Client, cmd string) (string, string, int) {
	t.Helper()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var out, errb bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errb
	err = sess.Run(cmd)
	code := 0
	if err != nil {
		var ee *gossh.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("%q: %v", cmd, err)
		}
		code = ee.ExitStatus()
	}
	return out.String(), errb.String(), code
}

func TestPushRegisterAndUnregister(t *testing.T) {
	mr := miniredis.RunT(t)
	s, err := New(Config{
		RedisURL:    "redis://" + mr.Addr(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.SSH.Serve(ln) }()
	t.Cleanup(func() { _ = s.SSH.Close() })
	addr := ln.Addr().String()

	adminSigner := newTestSigner(t)
	room, err := s.Mesh.Store.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}

	appSigner := newTestSigner(t)
	mem, err := s.Mesh.AddDevice(room.ID, string(gossh.MarshalAuthorizedKey(appSigner.PublicKey())), "app-ios")
	if err != nil {
		t.Fatal(err)
	}
	wantFP := mem.Fingerprint()
	if wantFP != gossh.FingerprintSHA256(appSigner.PublicKey()) {
		t.Fatalf("member fingerprint %q != signer fingerprint %q", wantFP, gossh.FingerprintSHA256(appSigner.PublicKey()))
	}

	appClient := dialSSH(t, addr, appSigner)
	adminClient := dialSSH(t, addr, adminSigner)

	// Valid registration with 64-char mixed-case hex token.
	upperToken := "0123456789ABCDEF0123456789abcdef0123456789ABCDEF0123456789abcdef"
	lowerToken := strings.ToLower(upperToken)
	out, stderr, code := runSSH(t, appClient, "push register --platform ios --env prod --token "+upperToken)
	if code != 0 || out != "" || stderr != "" {
		t.Fatalf("push register = code %d, stdout %q, stderr %q; want 0", code, out, stderr)
	}

	rawKey := "tunn:push:" + wantFP
	raw, err := mr.Get(rawKey)
	if err != nil {
		t.Fatalf("mr.Get(%q): %v", rawKey, err)
	}
	var ep store.PushEndpoint
	if err := json.Unmarshal([]byte(raw), &ep); err != nil {
		t.Fatalf("unmarshal %q: %v", raw, err)
	}
	if ep.FP != wantFP || ep.RoomID != room.ID || ep.Platform != "ios" || ep.Env != "prod" || ep.Token != lowerToken || ep.UpdatedAt.IsZero() {
		t.Fatalf("stored PushEndpoint = %+v; want fp=%q room=%q ios/prod token=%q", ep, wantFP, room.ID, lowerToken)
	}
	if ttl := mr.TTL(rawKey); ttl != 0 {
		t.Fatalf("TTL(%q) = %v; want 0", rawKey, ttl)
	}

	// Non-app key (KindSSH room admin) is refused with exit 1.
	_, stderr, code = runSSH(t, adminClient, "push register --platform ios --env prod --token "+lowerToken)
	if code != 1 || stderr == "" {
		t.Fatalf("admin push register = code %d, stderr %q; want exit 1", code, stderr)
	}

	// Validation errors exit 2 with a single-line usage on stderr.
	for _, cmd := range []string{
		"push",
		"push nope",
		"push register --platform android --env prod --token deadbeef",
		"push register --platform ios --env staging --token deadbeef",
		"push register --platform ios --env prod --token not-hex!",
		"push register --platform ios --env prod --token " + strings.Repeat("a", 65),
		"push register --platform ios --env prod --token ''",
		"push register --unknown foo",
		"push unregister extra",
	} {
		_, stderr, code := runSSH(t, appClient, cmd)
		if code != 2 {
			t.Errorf("%q = code %d (stderr %q); want exit 2", cmd, code, stderr)
		}
		if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "usage:") {
			t.Errorf("%q stderr = %q; want single-line usage", cmd, stderr)
		}
	}

	// Unregister removes the record and is idempotent (exits 0 twice).
	if _, stderr, code := runSSH(t, appClient, "push unregister"); code != 0 || stderr != "" {
		t.Fatalf("first push unregister = code %d, stderr %q; want 0", code, stderr)
	}
	if mr.Exists(rawKey) {
		t.Fatalf("key %q still exists after push unregister", rawKey)
	}
	if _, stderr, code := runSSH(t, appClient, "push unregister"); code != 0 || stderr != "" {
		t.Fatalf("second push unregister = code %d, stderr %q; want 0", code, stderr)
	}
}

func TestPushLocalStoreUnavailable(t *testing.T) {
	d := newDeviceServer(t)
	c := d.client(t)

	_, stderr, code := d.run(t, c, "push register --platform ios --env sandbox --token deadbeef")
	if code != 1 || stderr == "" {
		t.Fatalf("local push register = code %d, stderr %q; want exit 1", code, stderr)
	}
	_, stderr, code = d.run(t, c, "push unregister")
	if code != 1 || stderr == "" {
		t.Fatalf("local push unregister = code %d, stderr %q; want exit 1", code, stderr)
	}
}
