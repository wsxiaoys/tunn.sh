package tnet

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
)

type memStateStore struct {
	mu        sync.Mutex
	data      []byte
	exists    bool
	saveCalls int
	delCalls  int
	saveErr   error
	delErr    error
	loadErr   error
}

func (m *memStateStore) Load(context.Context) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr != nil {
		return nil, m.loadErr
	}
	if !m.exists {
		return nil, os.ErrNotExist
	}
	out := make([]byte, len(m.data))
	copy(out, m.data)
	return out, nil
}

func (m *memStateStore) Save(_ context.Context, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saveCalls++
	if m.saveErr != nil {
		return m.saveErr
	}
	m.data = append([]byte(nil), data...)
	m.exists = true
	return nil
}

func (m *memStateStore) Delete(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.delCalls++
	if m.delErr != nil {
		return m.delErr
	}
	m.data = nil
	m.exists = false
	return nil
}

func newEd25519PEM(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	pemStr, err := encodeEd25519PrivateKeyPEM(priv)
	if err != nil {
		t.Fatalf("encode private key pem: %v", err)
	}
	return signer, pemStr
}

func TestDirStorePersistence(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "nested", "state")
	s := &dirStore{dir: dir}
	ctx := context.Background()

	if _, err := s.Load(ctx); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load missing = %v, want os.ErrNotExist", err)
	}
	if err := s.Delete(ctx); err != nil {
		t.Fatalf("Delete missing = %v, want nil", err)
	}

	payload1 := []byte(`{"room":"r1"}`)
	if err := s.Save(ctx, payload1); err != nil {
		t.Fatalf("Save 1: %v", err)
	}

	if runtime.GOOS != "windows" {
		if info, err := os.Stat(dir); err != nil {
			t.Fatalf("stat dir: %v", err)
		} else if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("dir perm = %o, want 0700", perm)
		}
		if info, err := os.Stat(filepath.Join(dir, stateFileName)); err != nil {
			t.Fatalf("stat state.json: %v", err)
		} else if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("state.json perm = %o, want 0600", perm)
		}
	}

	got, err := s.Load(ctx)
	if err != nil {
		t.Fatalf("Load 1: %v", err)
	}
	if string(got) != string(payload1) {
		t.Fatalf("Load 1 = %q, want %q", got, payload1)
	}

	// Overwrite atomically and verify no temp files remain.
	payload2 := []byte(`{"room":"r2"}`)
	if err := s.Save(ctx, payload2); err != nil {
		t.Fatalf("Save 2: %v", err)
	}
	got, err = s.Load(ctx)
	if err != nil {
		t.Fatalf("Load 2: %v", err)
	}
	if string(got) != string(payload2) {
		t.Fatalf("Load 2 = %q, want %q", got, payload2)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != stateFileName {
		t.Fatalf("unexpected files in state dir: %v", entries)
	}

	if err := s.Delete(ctx); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Load(ctx); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load after Delete = %v, want os.ErrNotExist", err)
	}
	if err := s.Delete(ctx); err != nil {
		t.Fatalf("second Delete = %v, want nil", err)
	}
}

func TestOpenUnpairedClient(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open unpaired: %v", err)
	}
	defer c.Close()

	if c.Paired() {
		t.Fatal("Paired() = true, want false")
	}
	if st := c.Status(); st.Relay != defaultRelay || st.Room != "" || st.Self != "" {
		t.Fatalf("unexpected unpaired status: %+v", st)
	}

	if _, err := c.DialContext(context.Background(), "tcp", "box.tunn:80"); !errors.Is(err, ErrNotPaired) {
		t.Fatalf("DialContext unpaired = %v, want ErrNotPaired", err)
	}
	if _, err := c.ExitClientConfig(nil, nil).Dial(context.Background(), exit.ExitNode{Name: "box"}); !errors.Is(err, ErrNotPaired) {
		t.Fatalf("DialExit unpaired = %v, want ErrNotPaired", err)
	}
	if _, err := c.Nodes(context.Background()); !errors.Is(err, ErrNotPaired) {
		t.Fatalf("Nodes unpaired = %v, want ErrNotPaired", err)
	}
	if err := c.WatchNodes(context.Background(), nil); !errors.Is(err, ErrNotPaired) {
		t.Fatalf("WatchNodes unpaired = %v, want ErrNotPaired", err)
	}
	if _, err := c.ListenProxy(context.Background(), ""); !errors.Is(err, ErrNotPaired) {
		t.Fatalf("ListenProxy unpaired = %v, want ErrNotPaired", err)
	}
	if rt := c.RelayTransport("box.tunn", "22"); rt == nil {
		t.Fatal("RelayTransport unpaired returned nil")
	}
}

func TestOpenHydratesPersistedStateAndOverrides(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	signer, pemStr := newEd25519PEM(t)
	_, storedHostKeyLine := newEd25519Signer(t)
	_, overrideHostKeyLine := newEd25519Signer(t)

	storedPub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(storedHostKeyLine))
	if err != nil {
		t.Fatal(err)
	}
	overridePub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(overrideHostKeyLine))
	if err != nil {
		t.Fatal(err)
	}

	data, err := marshalPersistedState(persistedState{
		PrivateKeyPEM: pemStr,
		Relay:         "stored.relay.example",
		Room:          "stored-room",
		DeviceName:    "stored-dev",
		HostKeyPin:    storedHostKeyLine,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&dirStore{dir: dir}).Save(context.Background(), data); err != nil {
		t.Fatal(err)
	}

	// Reopen without overrides: hydrates everything from state.json.
	c, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open from dir: %v", err)
	}
	if !c.Paired() {
		t.Fatal("Paired() = false, want true")
	}
	if st := c.Status(); st.Relay != "stored.relay.example" || st.Room != "stored-room" || st.Self != "stored-dev" {
		t.Fatalf("hydrated status = %+v", st)
	}
	if got := ssh.FingerprintSHA256(c.signer.PublicKey()); got != ssh.FingerprintSHA256(signer.PublicKey()) {
		t.Fatalf("hydrated signer fp = %q, want %q", got, ssh.FingerprintSHA256(signer.PublicKey()))
	}
	if c.hostKey == nil || c.hostKeyPin != ssh.FingerprintSHA256(storedPub) {
		t.Fatalf("hydrated hostKeyPin = %q, want %q", c.hostKeyPin, ssh.FingerprintSHA256(storedPub))
	}
	_ = c.Close()

	// Explicit Config.Relay and Config.HostKeyPin override stored values.
	c2, err := Open(context.Background(), Config{
		Dir:        dir,
		Relay:      "override.relay.example",
		HostKeyPin: overrideHostKeyLine,
	})
	if err != nil {
		t.Fatalf("Open with overrides: %v", err)
	}
	defer c2.Close()
	if st := c2.Status(); st.Relay != "override.relay.example" || st.Room != "stored-room" {
		t.Fatalf("overridden status = %+v", st)
	}
	if c2.hostKeyPin != ssh.FingerprintSHA256(overridePub) {
		t.Fatalf("overridden hostKeyPin = %q, want %q", c2.hostKeyPin, ssh.FingerprintSHA256(overridePub))
	}

	// Explicit Config.Relay overriding stored relay without explicit HostKeyPin
	// must NOT carry over the previous relay's stored pin.
	c3, err := Open(context.Background(), Config{
		Dir:   dir,
		Relay: "other.relay.example",
	})
	if err != nil {
		t.Fatalf("Open with relay override only: %v", err)
	}
	defer c3.Close()
	if c3.hostKey != nil || c3.hostKeyPin != "" {
		t.Fatalf("expected unpinned client when Config.Relay overrides stored relay, got pin=%q", c3.hostKeyPin)
	}
}

func TestOpenRejectsCorruptPersistedState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
	}{
		{"invalid json", "{not-json"},
		{"missing key", `{"room":"r1"}`},
		{"bad pem", `{"private_key_pem":"not-a-key"}`},
		{"unsupported ecdsa-p384 pem", ""}, // filled below with valid P-384 OpenSSH PEM
		{"bad host key pin", ""},
	}

	p384Priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384Block, err := ssh.MarshalPrivateKey(p384Priv, "")
	if err != nil {
		t.Fatal(err)
	}
	p384Data, err := marshalPersistedState(persistedState{
		PrivateKeyPEM: string(pem.EncodeToMemory(p384Block)),
	})
	if err != nil {
		t.Fatal(err)
	}
	cases[3].raw = string(p384Data)

	_, validPEM := newEd25519PEM(t)
	badPinData, err := marshalPersistedState(persistedState{
		PrivateKeyPEM: validPEM,
		HostKeyPin:    "not-a-valid-host-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	cases[4].raw = string(badPinData)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &memStateStore{data: []byte(tc.raw), exists: true}
			if _, err := Open(context.Background(), Config{Store: store}); err == nil {
				t.Fatalf("Open(%s) = nil, want error", tc.name)
			}
		})
	}
}

func TestLogoutClosesActiveProxy(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	addr := p.Addr()

	// Verify listener is reachable before Logout.
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial proxy before Logout: %v", err)
	}
	_ = conn.Close()

	if err := c.Logout(context.Background()); err != nil {
		t.Fatalf("Logout: %v", err)
	}

	// Proxy listener must be closed immediately after Logout returns.
	if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatalf("proxy %s still accepting connections after Logout", addr)
	}

	// ListenProxy after Logout returns ErrNotPaired.
	if _, err := c.ListenProxy(context.Background(), ""); !errors.Is(err, ErrNotPaired) {
		t.Fatalf("ListenProxy after Logout = %v, want ErrNotPaired", err)
	}
}

func TestStaleNodesAfterLogoutDoesNotResurrectState(t *testing.T) {
	t.Parallel()
	_, pemStr := newEd25519PEM(t)
	_, relayKeyLine := newEd25519Signer(t)

	seed, err := marshalPersistedState(persistedState{
		PrivateKeyPEM: pemStr,
		Relay:         "relay.example",
		Room:          "race-room",
		DeviceName:    "laptop",
	})
	if err != nil {
		t.Fatal(err)
	}
	store := &memStateStore{data: seed, exists: true}
	c, err := Open(context.Background(), Config{Store: store})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	inRoomInfo := make(chan struct{})
	releaseRoomInfo := make(chan struct{})
	c.roomInfoFn = func(_ context.Context, _ relayssh.RelayClientConfig) ([]byte, string, error) {
		close(inRoomInfo)
		<-releaseRoomInfo
		return []byte(`{"room":"race-room","self":"laptop","nodes":[{"name":"box","status":"online","note":""}]}`), relayKeyLine, nil
	}

	nodesDone := make(chan error, 1)
	go func() {
		_, err := c.Nodes(context.Background())
		nodesDone <- err
	}()

	<-inRoomInfo
	if err := c.Logout(context.Background()); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	close(releaseRoomInfo)
	if err := <-nodesDone; err != nil {
		t.Fatalf("Nodes: %v", err)
	}

	// Store must remain deleted (TOFU must NOT resurrect it) and client must remain unpaired.
	store.mu.Lock()
	exists := store.exists
	saves := store.saveCalls
	store.mu.Unlock()
	if exists || saves != 0 {
		t.Fatalf("stale Nodes resurrected state: exists=%v saveCalls=%d, want false and 0", exists, saves)
	}
	if c.Paired() {
		t.Fatal("client became paired after stale Nodes")
	}
	if st := c.Status(); st.Room != "" || st.NodeCount != 0 {
		t.Fatalf("stale Nodes mutated logged-out status: %+v", st)
	}
}

func TestTOFUHostKeyPinPersistence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, pemStr := newEd25519PEM(t)
	_, relayKeyLine1 := newEd25519Signer(t)
	_, relayKeyLine2 := newEd25519Signer(t)

	relayPub1, _, _, _, err := ssh.ParseAuthorizedKey([]byte(relayKeyLine1))
	if err != nil {
		t.Fatal(err)
	}
	wantFP1 := ssh.FingerprintSHA256(relayPub1)

	seed, err := marshalPersistedState(persistedState{
		PrivateKeyPEM: pemStr,
		Relay:         "relay.example",
		Room:          "tofu-room",
		DeviceName:    "laptop",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&dirStore{dir: dir}).Save(context.Background(), seed); err != nil {
		t.Fatal(err)
	}

	c, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if c.hostKey != nil || c.hostKeyPin != "" {
		t.Fatalf("expected unpinned client before Nodes, got pin=%q", c.hostKeyPin)
	}

	// First Nodes() observes relayKeyLine1 -> pins in memory and persists to state.json.
	c.roomInfoFn = func(_ context.Context, _ relayssh.RelayClientConfig) ([]byte, string, error) {
		return []byte(`{"room":"tofu-room","self":"laptop","nodes":[]}`), relayKeyLine1, nil
	}
	if _, err := c.Nodes(context.Background()); err != nil {
		t.Fatalf("Nodes 1: %v", err)
	}
	if c.hostKey == nil || c.hostKeyPin != wantFP1 {
		t.Fatalf("after TOFU: hostKey=%v hostKeyPin=%q, want non-nil and %q", c.hostKey, c.hostKeyPin, wantFP1)
	}

	// Subsequent Nodes() with a different observed key does NOT overwrite the TOFU pin.
	c.roomInfoFn = func(_ context.Context, cfg relayssh.RelayClientConfig) ([]byte, string, error) {
		if cfg.HostKeyPin != wantFP1 {
			return nil, "", fmt.Errorf("expected pinned HostKeyPin %q, got %q", wantFP1, cfg.HostKeyPin)
		}
		return []byte(`{"room":"tofu-room","self":"laptop","nodes":[]}`), relayKeyLine2, nil
	}
	if _, err := c.Nodes(context.Background()); err != nil {
		t.Fatalf("Nodes 2: %v", err)
	}
	if c.hostKeyPin != wantFP1 {
		t.Fatalf("pin changed to %q, want %q", c.hostKeyPin, wantFP1)
	}
	_ = c.Close()

	// Reopen from Dir: persisted TOFU pin is restored.
	c2, err := Open(context.Background(), Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer c2.Close()
	if c2.hostKey == nil || c2.hostKeyPin != wantFP1 {
		t.Fatalf("reopened hostKey=%v hostKeyPin=%q, want non-nil and %q", c2.hostKey, c2.hostKeyPin, wantFP1)
	}
	if !strings.HasPrefix(c2.hostKeyLine, "ssh-ed25519 ") {
		t.Fatalf("reopened hostKeyLine = %q, want ssh-ed25519 ...", c2.hostKeyLine)
	}
}

func TestOpenHydratesPersistedECDSAP256State(t *testing.T) {
	t.Parallel()
	p256Priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wantSigner, err := ssh.NewSignerFromKey(p256Priv)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(p256Priv, "")
	if err != nil {
		t.Fatal(err)
	}
	data, err := marshalPersistedState(persistedState{
		PrivateKeyPEM: string(pem.EncodeToMemory(block)),
		Relay:         "relay.example",
		Room:          "p256-room",
		DeviceName:    "iphone",
	})
	if err != nil {
		t.Fatal(err)
	}
	store := &memStateStore{data: data, exists: true}
	c, err := Open(context.Background(), Config{Store: store})
	if err != nil {
		t.Fatalf("Open(persisted P-256) failed: %v", err)
	}
	defer c.Close()
	if !c.Paired() {
		t.Fatal("Paired() = false, want true")
	}
	if got := ssh.FingerprintSHA256(c.signer.PublicKey()); got != ssh.FingerprintSHA256(wantSigner.PublicKey()) {
		t.Fatalf("hydrated P-256 fp = %q, want %q", got, ssh.FingerprintSHA256(wantSigner.PublicKey()))
	}
}
