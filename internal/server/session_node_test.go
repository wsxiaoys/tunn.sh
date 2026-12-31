package server

import (
	"bytes"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

type countingNodeStore struct {
	store.Store
	lookups     atomic.Int64
	authLookups atomic.Int64
	mu          sync.Mutex
	lookupErr   error
}

func (s *countingNodeStore) setLookupErr(err error) {
	s.mu.Lock()
	s.lookupErr = err
	s.mu.Unlock()
}

func (s *countingNodeStore) reset() {
	s.lookups.Store(0)
	s.authLookups.Store(0)
}

func (s *countingNodeStore) Lookup(key string) (store.LookupResult, bool, error) {
	s.lookups.Add(1)
	s.mu.Lock()
	err := s.lookupErr
	s.mu.Unlock()
	if err != nil {
		return store.LookupResult{}, false, err
	}
	return s.Store.Lookup(key)
}

func (s *countingNodeStore) LookupAuthoritative(key string) (store.LookupResult, bool, error) {
	s.authLookups.Add(1)
	s.mu.Lock()
	err := s.lookupErr
	s.mu.Unlock()
	if err != nil {
		return store.LookupResult{}, false, err
	}
	return s.Store.Lookup(key)
}

func dialKeyedSSHNodeTest(t *testing.T, addr string, signer gossh.Signer) *gossh.Client {
	t.Helper()
	cl, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("gossh.Dial: %v", err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}

func openNodeSubsystemChannel(t *testing.T, cl *gossh.Client) (gossh.Channel, <-chan *gossh.Request) {
	t.Helper()
	ch, reqs, err := cl.OpenChannel("session", nil)
	if err != nil {
		t.Fatalf("OpenChannel(session): %v", err)
	}
	ok, err := ch.SendRequest("subsystem", true, gossh.Marshal(struct{ Name string }{proto.Subsystem}))
	if err != nil || !ok {
		_ = ch.Close()
		t.Fatalf("SendRequest(subsystem=%q) = (%v, %v), want (true, nil)", proto.Subsystem, ok, err)
	}
	return ch, reqs
}

func waitExitStatus(t *testing.T, ch gossh.Channel, reqs <-chan *gossh.Request) (int, string) {
	t.Helper()
	var stderrBuf bytes.Buffer
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(&stderrBuf, ch.Stderr())
	}()

	exitCh := make(chan int, 1)
	go func() {
		code := -1
		for req := range reqs {
			if req.Type == "exit-status" && len(req.Payload) >= 4 {
				var st struct{ Code uint32 }
				if gossh.Unmarshal(req.Payload, &st) == nil {
					code = int(st.Code)
				}
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
		exitCh <- code
	}()

	select {
	case code := <-exitCh:
		<-stderrDone
		return code, stderrBuf.String()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for subsystem exit-status")
		return -1, ""
	}
}

// Not t.Parallel(): asserts global activeNodeSubsystems drain and goroutine stability.
func TestHandleNodeConcurrentSubsystemCap(t *testing.T) {
	s, addr := startSSHTestServer(t)
	adminSigner, adminKey := mintSigner(t)
	_ = adminSigner
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "node-cap"); err != nil {
		t.Fatal(err)
	}

	settle := func() {
		for i := 0; i < 10; i++ {
			runtime.GC()
			time.Sleep(10 * time.Millisecond)
		}
	}
	settle()
	baseGoroutines := runtime.NumGoroutine()

	// Open 2 concurrent active `tunn.sh` subsystems on a single SSH connection
	// (using an authorized node key so they stay open cleanly without hitting
	// the 2s refusal timeout), then confirm the 3rd..8th are immediately
	// rejected with exit-status 1 and zero leaked goroutines.
	cl := dialKeyedSSHNodeTest(t, addr, nodeSigner)

	held := make([]gossh.Channel, 0, maxNodeSubsystemsPerConn)
	heldYamux := make([]*yamux.Session, 0, maxNodeSubsystemsPerConn)
	for i := 0; i < maxNodeSubsystemsPerConn; i++ {
		ch, reqs := openNodeSubsystemChannel(t, cl)
		go gossh.DiscardRequests(reqs)
		cfg := yamux.DefaultConfig()
		cfg.LogOutput = io.Discard
		ys, err := yamux.Client(ch, cfg)
		if err != nil {
			t.Fatalf("yamux.Client %d: %v", i, err)
		}
		// Open stream 1 and send partial hello so Serve stays blocked inside
		// handleNode without replacing the prior registered node.
		st, err := ys.OpenStream()
		if err != nil {
			t.Fatalf("OpenStream %d: %v", i, err)
		}
		if _, err := st.Write([]byte(`{"type":"hel`)); err != nil {
			t.Fatalf("Write partial hello %d: %v", i, err)
		}
		held = append(held, ch)
		heldYamux = append(heldYamux, ys)
	}

	waitForTimeout(t, "active node subsystems at cap", 2*time.Second, func() bool {
		return activeNodeSubsystems.total() == maxNodeSubsystemsPerConn
	})

	// Excess concurrent subsystems on the same SSH connection must be rejected
	// immediately with exit status 1 and stderr message.
	for i := 0; i < 6; i++ {
		ch, reqs := openNodeSubsystemChannel(t, cl)
		code, errOut := waitExitStatus(t, ch, reqs)
		_ = ch.Close()
		if code != 1 {
			t.Fatalf("excess subsystem %d: exit code = %d, want 1 (stderr=%q)", i, code, errOut)
		}
		if !strings.Contains(errOut, "too many concurrent node subsystems") {
			t.Fatalf("excess subsystem %d: stderr = %q, want concurrent cap error", i, errOut)
		}
	}

	// Closing one active subsystem releases its slot so a new subsystem on the
	// same connection succeeds again.
	_ = heldYamux[0].Close()
	_ = held[0].Close()
	waitForTimeout(t, "one node subsystem slot released", 2*time.Second, func() bool {
		return activeNodeSubsystems.total() == maxNodeSubsystemsPerConn-1
	})

	ys3, ctrl3 := connectSSHNodeTunnel(t, cl, proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
		HostKey:  fakeNodeHostKey,
		Streams:  []string{proto.StreamSSH},
	})
	_ = ctrl3
	_ = ys3.Close()

	// Tear down remaining channels and connection; confirm tracker drains to 0
	// and no goroutines leaked.
	for i := 1; i < len(held); i++ {
		_ = heldYamux[i].Close()
		_ = held[i].Close()
	}
	_ = cl.Close()

	waitForTimeout(t, "activeNodeSubsystems drained", 3*time.Second, func() bool {
		return activeNodeSubsystems.total() == 0
	})
	waitForTimeout(t, "sessionTracker drained", 3*time.Second, func() bool {
		return s.sessionTracker.total() == 0
	})
	waitForTimeout(t, "goroutines settled without leak", 3*time.Second, func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= baseGoroutines+4
	})
}

func TestHandleNodeSingleStoreLookupAndRevokedFatalError(t *testing.T) {
	s, addr := startSSHTestServer(t)
	cs := &countingNodeStore{Store: s.Mesh.Store}
	s.Mesh.Store = cs

	adminSigner, adminKey := mintSigner(t)
	room, err := cs.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	strangerSigner, _ := mintSigner(t)

	t.Run("unknown_key_single_lookup_and_TypeError", func(t *testing.T) {
		cl := dialKeyedSSHNodeTest(t, addr, strangerSigner)
		cs.reset()

		ch, reqs := openNodeSubsystemChannel(t, cl)
		go gossh.DiscardRequests(reqs)
		cfg := yamux.DefaultConfig()
		cfg.LogOutput = io.Discard
		ys, err := yamux.Client(ch, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer ys.Close()

		st, err := ys.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		ctrl := proto.NewConn(st)
		if err := ctrl.Send(proto.Msg{
			Type:     proto.TypeHello,
			Version:  proto.Version,
			Platform: "linux/amd64",
			Streams:  []string{proto.StreamSSH},
		}); err != nil {
			t.Fatal(err)
		}
		msg, err := ctrl.Recv()
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if msg.Type != proto.TypeError || msg.Error != mesh.ErrNotNodeKey.Error() {
			t.Fatalf("unknown key msg = %+v, want TypeError(%q)", msg, mesh.ErrNotNodeKey.Error())
		}
		_ = ys.Close()
		_ = ch.Close()

		if got := cs.lookups.Load(); got != 1 {
			t.Fatalf("Store.Lookup calls = %d, want 1", got)
		}
		if got := cs.authLookups.Load(); got != 0 {
			t.Fatalf("Store.LookupAuthoritative calls = %d, want 0", got)
		}
	})

	t.Run("device_only_key_single_lookup_and_TypeError", func(t *testing.T) {
		cl := dialKeyedSSHNodeTest(t, addr, adminSigner)
		cs.reset()

		ch, reqs := openNodeSubsystemChannel(t, cl)
		go gossh.DiscardRequests(reqs)
		cfg := yamux.DefaultConfig()
		cfg.LogOutput = io.Discard
		ys, err := yamux.Client(ch, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer ys.Close()

		st, err := ys.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		ctrl := proto.NewConn(st)
		if err := ctrl.Send(proto.Msg{
			Type:     proto.TypeHello,
			Version:  proto.Version,
			Platform: "linux/amd64",
			Streams:  []string{proto.StreamSSH},
		}); err != nil {
			t.Fatal(err)
		}
		msg, err := ctrl.Recv()
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if msg.Type != proto.TypeError || msg.Error != mesh.ErrNotNodeKey.Error() {
			t.Fatalf("device key msg = %+v, want TypeError(%q)", msg, mesh.ErrNotNodeKey.Error())
		}
		_ = ys.Close()
		_ = ch.Close()

		if got := cs.lookups.Load(); got != 1 {
			t.Fatalf("Store.Lookup calls = %d, want 1", got)
		}
		if got := cs.authLookups.Load(); got != 0 {
			t.Fatalf("Store.LookupAuthoritative calls = %d, want 0", got)
		}
	})

	t.Run("authorized_node_single_pre_yamux_lookup", func(t *testing.T) {
		cl := dialKeyedSSHNodeTest(t, addr, nodeSigner)
		cs.reset()

		ys, _ := connectSSHNodeTunnel(t, cl, proto.Msg{
			Type:     proto.TypeHello,
			Version:  proto.Version,
			Platform: "linux/amd64",
			HostKey:  fakeNodeHostKey,
			Streams:  []string{proto.StreamSSH},
		})
		if got := cs.lookups.Load(); got != 1 {
			t.Fatalf("Store.Lookup calls = %d, want 1 (no duplicate lookup between handleNode and Mesh.Serve)", got)
		}
		if got := cs.authLookups.Load(); got != 1 {
			t.Fatalf("Store.LookupAuthoritative calls = %d, want 1", got)
		}
		_ = ys.Close()
	})

	t.Run("transient_store_outage_no_TypeError_single_lookup", func(t *testing.T) {
		cl := dialKeyedSSHNodeTest(t, addr, nodeSigner)
		cs.reset()
		cs.setLookupErr(store.ErrUnavailable)
		defer cs.setLookupErr(nil)

		ch, reqs := openNodeSubsystemChannel(t, cl)
		code, errOut := waitExitStatus(t, ch, reqs)
		stdout, _ := io.ReadAll(ch)
		_ = ch.Close()

		if code != 1 {
			t.Fatalf("store outage exit code = %d, want 1", code)
		}
		if !strings.Contains(errOut, store.ErrUnavailable.Error()) {
			t.Fatalf("store outage stderr = %q, want %q", errOut, store.ErrUnavailable.Error())
		}
		if len(stdout) != 0 {
			t.Fatalf("store outage wrote %d stdout bytes (%q), want 0 (no yamux/TypeError)", len(stdout), stdout)
		}
		if got := cs.lookups.Load(); got != 1 {
			t.Fatalf("Store.Lookup calls = %d, want 1", got)
		}
		if got := cs.authLookups.Load(); got != 0 {
			t.Fatalf("Store.LookupAuthoritative calls = %d, want 0", got)
		}
	})

	t.Run("excess_concurrent_subsystem_zero_lookups", func(t *testing.T) {
		cl := dialKeyedSSHNodeTest(t, addr, nodeSigner)
		held := make([]gossh.Channel, 0, maxNodeSubsystemsPerConn)
		heldYamux := make([]*yamux.Session, 0, maxNodeSubsystemsPerConn)
		for i := 0; i < maxNodeSubsystemsPerConn; i++ {
			ch, reqs := openNodeSubsystemChannel(t, cl)
			go gossh.DiscardRequests(reqs)
			cfg := yamux.DefaultConfig()
			cfg.LogOutput = io.Discard
			ys, err := yamux.Client(ch, cfg)
			if err != nil {
				t.Fatal(err)
			}
			st, err := ys.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			_, _ = st.Write([]byte(`{"type":"hel`))
			held = append(held, ch)
			heldYamux = append(heldYamux, ys)
		}
		waitForTimeout(t, "two node subsystems active", 2*time.Second, func() bool {
			return activeNodeSubsystems.total() >= maxNodeSubsystemsPerConn
		})

		cs.reset()
		ch, reqs := openNodeSubsystemChannel(t, cl)
		code, errOut := waitExitStatus(t, ch, reqs)
		_ = ch.Close()

		for i := range held {
			_ = heldYamux[i].Close()
			_ = held[i].Close()
		}

		if code != 1 || !strings.Contains(errOut, "too many concurrent node subsystems") {
			t.Fatalf("3rd subsystem = (%d, %q), want (1, cap error)", code, errOut)
		}
		if got := cs.lookups.Load(); got != 0 {
			t.Fatalf("3rd subsystem triggered %d Store.Lookup calls, want 0", got)
		}
	})

	t.Run("revoked_node_receives_fatal_TypeError", func(t *testing.T) {
		if err := s.Mesh.RemoveNode(room.ID, "gpu"); err != nil {
			t.Fatal(err)
		}
		cl := dialKeyedSSHNodeTest(t, addr, nodeSigner)
		cs.reset()

		ch, reqs := openNodeSubsystemChannel(t, cl)
		go gossh.DiscardRequests(reqs)
		cfg := yamux.DefaultConfig()
		cfg.LogOutput = io.Discard
		ys, err := yamux.Client(ch, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer ys.Close()

		st, err := ys.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		ctrl := proto.NewConn(st)
		if err := ctrl.Send(proto.Msg{
			Type:     proto.TypeHello,
			Version:  proto.Version,
			Platform: "linux/amd64",
			Streams:  []string{proto.StreamSSH},
		}); err != nil {
			t.Fatal(err)
		}
		msg, err := ctrl.Recv()
		if err != nil {
			t.Fatalf("revoked node Recv: %v", err)
		}
		if msg.Type != proto.TypeError || msg.Error != mesh.ErrNotNodeKey.Error() {
			t.Fatalf("revoked node msg = %+v, want TypeError(%q)", msg, mesh.ErrNotNodeKey.Error())
		}
		if got := cs.lookups.Load(); got != 1 {
			t.Fatalf("Store.Lookup calls = %d, want 1", got)
		}
	})
}
