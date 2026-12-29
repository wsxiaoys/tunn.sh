package serversim

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/testing/natlab"
)

// ── Inner-SSH Client Session Harness ────────────────────────────────────────

// channelConn adapts a gossh.Channel to net.Conn so streamDriver can drive
// CRC32-verified frames directly over an authenticated inner SSH session.
type channelConn struct {
	gossh.Channel
	local  net.Addr
	remote net.Addr
}

func (c *channelConn) LocalAddr() net.Addr              { return c.local }
func (c *channelConn) RemoteAddr() net.Addr             { return c.remote }
func (c *channelConn) SetDeadline(time.Time) error      { return nil }
func (c *channelConn) SetReadDeadline(time.Time) error  { return nil }
func (c *channelConn) SetWriteDeadline(time.Time) error { return nil }

type innerSSHSession struct {
	rawConn   net.Conn
	sshClient *gossh.Client
	ch        gossh.Channel
	drv       *streamDriver
	routes    *simutil.RouteTracker
	done      chan struct{}
	closeOnce sync.Once
}

func dialInnerSSHSession(ctx context.Context, sim *serverSim, name string, signer gossh.Signer, pool *relayssh.RelayPool) (*innerSSHSession, error) {
	rt := simutil.NewRouteTracker()
	rawConn, err := sim.DialClientAs(ctx, name, signer, pool, rt.Record)
	if err != nil {
		return nil, fmt.Errorf("DialClientAs(%s): %w", name, err)
	}

	target := sim.nodes["target"]
	sshCfg := &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.FixedHostKey(target.hostSigner.PublicKey()),
		Timeout:         5 * time.Second,
	}
	cc, chans, reqs, err := gossh.NewClientConn(rawConn, "target.tunn", sshCfg)
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("inner ssh handshake(%s): %w", name, err)
	}
	cl := gossh.NewClient(cc, chans, reqs)

	ch, creqs, err := cl.OpenChannel("session", nil)
	if err != nil {
		_ = cl.Close()
		_ = rawConn.Close()
		return nil, fmt.Errorf("inner ssh open channel(%s): %w", name, err)
	}
	go gossh.DiscardRequests(creqs)

	cconn := &channelConn{
		Channel: ch,
		local:   rawConn.LocalAddr(),
		remote:  rawConn.RemoteAddr(),
	}
	drv := newStreamDriver(cconn)
	drv.StartReader()

	done := make(chan struct{})
	go func() {
		defer close(done)
		drv.WaitReader()
	}()

	return &innerSSHSession{
		rawConn:   rawConn,
		sshClient: cl,
		ch:        ch,
		drv:       drv,
		routes:    rt,
		done:      done,
	}, nil
}

func (s *innerSSHSession) waitClosed(timeout time.Duration) bool {
	select {
	case <-s.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (s *innerSSHSession) Close() {
	s.closeOnce.Do(func() {
		s.drv.Close()
		_ = s.ch.Close()
		_ = s.sshClient.Close()
		_ = s.rawConn.Close()
		s.drv.WaitReader()
	})
}

func waitTargetAuthorizedKey(t *testing.T, target *simNode, pubStr string, want bool, timeout time.Duration) {
	t.Helper()
	simutil.WaitUntil(t, timeout, fmt.Sprintf("target authorized key=%v", want), func() bool {
		return target.hasAuthorizedKey(pubStr) == want
	})
}

func waitResumeSessionCount(t *testing.T, target *simNode, want int, timeout time.Duration) {
	t.Helper()
	simutil.WaitUntil(t, timeout, fmt.Sprintf("target ResumeSessionCount=%d", want), func() bool {
		return target.ln.ResumeSessionCount() == want
	})
}

// ── Test 1: Caller Revocation Across All Transport Paths ────────────────────

// TestServerSimCallerRevocationAcrossAllPaths enrolls a second device
// ("device-b") alongside "admin" and verifies that revoking "device-b" via
// Mesh.RemoveDevice pushes proto.TypeKeys to the target node, immediately
// terminates device-b's active session across central-relay, direct-wan, and
// peer-relay (as well as detached REATTACH), prevents re-dialing, and leaves
// admin's concurrent session completely intact with zero byte corruption.
func TestServerSimCallerRevocationAcrossAllPaths(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		seed      int64
		wantRoute string
		detached  bool
		configure func(*simOptions)
	}{
		{
			name:      "central-relay",
			seed:      4101,
			wantRoute: "relay",
			configure: func(o *simOptions) {
				o.directCandidates = false
				o.numPeerRelays = 0
			},
		},
		{
			name:      "direct-wan",
			seed:      4102,
			wantRoute: "direct-wan",
			configure: func(o *simOptions) {
				o.callerNAT = natlab.Cone
				o.targetNAT = natlab.Cone
				o.directCandidates = true
				o.disableRelayFirst = true
				o.wanWindow = 3 * time.Second
				o.numPeerRelays = 0
			},
		},
		{
			name:      "peer-relay",
			seed:      4103,
			wantRoute: "peer-relay",
			configure: func(o *simOptions) {
				o.callerNAT = natlab.Symmetric
				o.targetNAT = natlab.Symmetric
				o.directCandidates = false
				o.disableRelayFirst = true
				o.peerRelayLatency = 5 * time.Millisecond
				o.peerRelayWindow = 3 * time.Second
				o.numPeerRelays = 1
			},
		},
		{
			name:      "detached-reattach-revoked",
			seed:      4104,
			wantRoute: "relay",
			detached:  true,
			configure: func(o *simOptions) {
				o.directCandidates = false
				o.numPeerRelays = 0
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := defaultSimOptions(tc.seed)
			opts.innerSSHAuth = true
			tc.configure(&opts)
			sim := newServerSim(t, opts)
			target := sim.nodes["target"]

			// Enroll device-b via production Mesh.AddDevice so TypeKeys is pushed.
			devBSigner, devBPub := mintSSHSigner(t)
			if _, err := sim.srv.Mesh.AddDevice(sim.roomID, devBPub, "device-b"); err != nil {
				t.Fatalf("AddDevice(device-b): %v", err)
			}
			waitTargetAuthorizedKey(t, target, devBPub, true, 5*time.Second)

			adminPool := &relayssh.RelayPool{}
			devBPool := &relayssh.RelayPool{}
			t.Cleanup(func() {
				_ = adminPool.Close()
				_ = devBPool.Close()
			})

			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()

			adminSess, err := dialInnerSSHSession(ctx, sim, "admin", sim.adminSigner, adminPool)
			if err != nil {
				t.Fatalf("admin dial: %v", err)
			}
			defer adminSess.Close()

			devBSess, err := dialInnerSSHSession(ctx, sim, "device-b", devBSigner, devBPool)
			if err != nil {
				t.Fatalf("device-b dial: %v", err)
			}
			defer devBSess.Close()

			if _, ok := adminSess.routes.WaitFor(5*time.Second, 0, tc.wantRoute); !ok {
				t.Fatalf("admin expected route %q, got %v", tc.wantRoute, adminSess.routes.History())
			}
			if _, ok := devBSess.routes.WaitFor(5*time.Second, 0, tc.wantRoute); !ok {
				t.Fatalf("device-b expected route %q, got %v", tc.wantRoute, devBSess.routes.History())
			}

			// Verify bidirectional CRC32-framed data on both active sessions.
			if err := adminSess.drv.SendBurst(10, 256, 5*time.Second); err != nil {
				t.Fatalf("admin pre-revoke burst: %v", err)
			}
			if err := devBSess.drv.SendBurst(10, 256, 5*time.Second); err != nil {
				t.Fatalf("device-b pre-revoke burst: %v", err)
			}
			waitResumeSessionCount(t, target, 2, 3*time.Second)

			if tc.detached {
				// Detach both sessions by dropping target, revoke device-b while
				// detached, then reconnect target so TypeWelcome revokes the
				// detached session before device-b can REATTACH.
				sim.DropNode("target")
				if err := sim.srv.Mesh.RemoveDevice(sim.roomID, "device-b"); err != nil {
					t.Fatalf("RemoveDevice(device-b): %v", err)
				}
				sim.ReconnectNode("target")
			} else {
				// Live revocation via production Mesh.RemoveDevice (broadcasts TypeKeys).
				if err := sim.srv.Mesh.RemoveDevice(sim.roomID, "device-b"); err != nil {
					t.Fatalf("RemoveDevice(device-b): %v", err)
				}
			}

			revokeAt := time.Now()
			if !devBSess.waitClosed(3 * time.Second) {
				t.Fatalf("%s: device-b active session outlived 3s after revocation (routes=%v, sessions=%d)",
					tc.name, devBSess.routes.History(), target.ln.ResumeSessionCount())
			}
			t.Logf("%s: device-b session terminated in %v", tc.name, time.Since(revokeAt).Round(time.Millisecond))

			waitTargetAuthorizedKey(t, target, devBPub, false, 3*time.Second)
			waitResumeSessionCount(t, target, 1, 3*time.Second)

			// Verify device-b cannot re-establish a fresh session after revocation.
			reDialCtx, reDialCancel := context.WithTimeout(ctx, 3*time.Second)
			freshPool := &relayssh.RelayPool{}
			badSess, badErr := dialInnerSSHSession(reDialCtx, sim, "device-b-redial", devBSigner, freshPool)
			reDialCancel()
			_ = freshPool.Close()
			if badErr == nil {
				badSess.Close()
				t.Fatalf("%s: revoked device-b was able to establish a fresh session", tc.name)
			}

			// Verify admin's concurrent session remains alive with 0 byte corruption.
			if err := adminSess.drv.SendBurst(15, 384, 8*time.Second); err != nil {
				t.Fatalf("%s: admin post-revoke burst failed: %v (routes=%v)", tc.name, err, adminSess.routes.History())
			}
			if err := adminSess.drv.IntegrityErr(); err != nil {
				t.Fatalf("%s: admin integrity error: %v", tc.name, err)
			}
		})
	}
}

// ── Test 2: Resume Grace-TTL Boundary & Multi-Client Reconnect ──────────────

// TestServerSimResumeGraceTTLExpiryAndMultiClientReconnect configures target's
// listener.Listener with a short ResumeGraceTTL and exercises 4 concurrent
// clients across both sides of the grace-TTL boundary:
//  1. reconnect_within_grace_ttl: brief outage (< ResumeGraceTTL) -> all 4
//     clients seamlessly resume with zero byte corruption.
//  2. expire_past_grace_ttl: prolonged outage (> ResumeGraceTTL) -> all 4
//     clients terminate cleanly (no hang, no leaked resume sessions) and fresh
//     dials immediately succeed after recovery.
func TestServerSimResumeGraceTTLExpiryAndMultiClientReconnect(t *testing.T) {
	t.Parallel()

	const (
		numClients        = 4
		reconnectGraceTTL = 5 * time.Second
		expireGraceTTL    = 600 * time.Millisecond
	)

	t.Run("reconnect_within_grace_ttl", func(t *testing.T) {
		t.Parallel()
		opts := defaultSimOptions(4201)
		opts.directCandidates = false
		opts.resumeGraceTTL = reconnectGraceTTL
		sim := newServerSim(t, opts)
		target := sim.nodes["target"]

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		rawConns := make([]net.Conn, numClients)
		drivers := make([]*streamDriver, numClients)
		for i := 0; i < numClients; i++ {
			c, err := sim.DialClient(ctx, fmt.Sprintf("client-%d", i+1))
			if err != nil {
				t.Fatalf("client-%d dial: %v", i+1, err)
			}
			rawConns[i] = c
			drv := newStreamDriver(c)
			drv.StartReader()
			drivers[i] = drv
		}
		defer func() {
			for i := 0; i < numClients; i++ {
				if drivers[i] != nil {
					drivers[i].Close()
				}
				if rawConns[i] != nil {
					_ = rawConns[i].Close()
				}
				if drivers[i] != nil {
					drivers[i].WaitReader()
				}
			}
		}()

		diagSummary := func(outage time.Duration) string {
			logs := sim.logBuf.String()
			dropped := strings.Count(logs, "resume: transport dropped")
			fastRedialFailed := strings.Count(logs, "resume: fast redial relay failed")
			reattached := strings.Count(logs, "reattached over ")
			sessCount := target.ln.ResumeSessionCount()

			reaped := sessCount < numClients
			var clients []string
			for i, drv := range drivers {
				sent, acked, _, _ := drv.Stats()
				rerr := drv.ReadErr()
				if rerr != nil && strings.Contains(rerr.Error(), "invalid or expired session") {
					reaped = true
				}
				clients = append(clients, fmt.Sprintf("client-%d(sent=%d,acked=%d,readErr=%v)", i+1, sent, acked, rerr))
			}
			cause := "redial/ack stall with sessions alive"
			if reaped {
				cause = "session reaped (ErrInvalidSession / outage exceeded ResumeGraceTTL)"
			}
			return fmt.Sprintf("cause=%q outage=%s ttl=%s targetSessions=%d/%d logs(dropped=%d,fastRedialFailed=%d,reattached=%d) clients=[%s]",
				cause, outage.Round(time.Millisecond), reconnectGraceTTL, sessCount, numClients,
				dropped, fastRedialFailed, reattached, strings.Join(clients, " "))
		}

		runBursts := func(phase string, count int, outage time.Duration) {
			t.Helper()
			var wg sync.WaitGroup
			errs := make([]error, numClients)
			for i := 0; i < numClients; i++ {
				i := i
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := drivers[i].SendBurst(count, 256+i*32, 8*time.Second); err != nil {
						errs[i] = fmt.Errorf("%s client-%d: %w", phase, i+1, err)
					}
				}()
			}
			wg.Wait()
			for _, err := range errs {
				if err != nil {
					t.Fatalf("%v; %s", err, diagSummary(outage))
				}
			}
		}

		runBursts("pre-outage", 10, 0)
		waitResumeSessionCount(t, target, numClients, 3*time.Second)

		// Event-anchored outage: drop target, wait until all 4 clients observe
		// transport drop, reconnect target, and wait for all 4 clients to
		// reattach within ResumeGraceTTL.
		outageStart := time.Now()
		sim.DropNode("target")
		simutil.WaitUntil(t, 2*time.Second, fmt.Sprintf("all %d clients detach", numClients), func() bool {
			return strings.Count(sim.logBuf.String(), "resume: transport dropped") >= numClients
		})
		sim.ReconnectNode("target")

		simutil.WaitUntil(t, reconnectGraceTTL, fmt.Sprintf("all %d clients reattach", numClients), func() bool {
			for _, drv := range drivers {
				if rerr := drv.ReadErr(); rerr != nil {
					t.Fatalf("client terminated during reconnect (%v); %s", rerr, diagSummary(time.Since(outageStart)))
				}
			}
			return strings.Count(sim.logBuf.String(), "reattached over ") >= numClients &&
				target.ln.ResumeSessionCount() == numClients
		})
		outage := time.Since(outageStart)
		if outage >= reconnectGraceTTL {
			t.Fatalf("outage %s exceeded ResumeGraceTTL %s; %s", outage, reconnectGraceTTL, diagSummary(outage))
		}

		// All 4 clients must seamlessly resume with zero byte corruption.
		runBursts("post-outage", 15, outage)
		for i, drv := range drivers {
			if err := drv.IntegrityErr(); err != nil {
				t.Fatalf("client-%d integrity error: %v", i+1, err)
			}
		}
	})

	t.Run("expire_past_grace_ttl", func(t *testing.T) {
		t.Parallel()
		opts := defaultSimOptions(4202)
		opts.directCandidates = false
		opts.resumeGraceTTL = expireGraceTTL
		sim := newServerSim(t, opts)
		target := sim.nodes["target"]

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		rawConns := make([]net.Conn, numClients)
		drivers := make([]*streamDriver, numClients)
		readerDone := make([]chan struct{}, numClients)
		for i := 0; i < numClients; i++ {
			c, err := sim.DialClient(ctx, fmt.Sprintf("client-%d", i+1))
			if err != nil {
				t.Fatalf("client-%d dial: %v", i+1, err)
			}
			rawConns[i] = c
			drv := newStreamDriver(c)
			drv.StartReader()
			drivers[i] = drv
			done := make(chan struct{})
			go func(d *streamDriver, ch chan struct{}) {
				defer close(ch)
				d.WaitReader()
			}(drv, done)
			readerDone[i] = done
		}
		defer func() {
			for i := 0; i < numClients; i++ {
				if drivers[i] != nil {
					drivers[i].Close()
				}
				if rawConns[i] != nil {
					_ = rawConns[i].Close()
				}
				if drivers[i] != nil {
					drivers[i].WaitReader()
				}
			}
		}()

		// Baseline concurrent bursts across all 4 clients.
		var wg sync.WaitGroup
		errs := make([]error, numClients)
		for i := 0; i < numClients; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := drivers[i].SendBurst(10, 256, 8*time.Second); err != nil {
					errs[i] = fmt.Errorf("pre-expiry client-%d: %w", i+1, err)
				}
			}()
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		waitResumeSessionCount(t, target, numClients, 3*time.Second)

		// Outage longer than ResumeGraceTTL (600ms) + reap interval (150ms):
		// detached sessions must be reaped cleanly on target.
		sim.DropNode("target")
		waitResumeSessionCount(t, target, 0, 3*time.Second)

		// Reconnect target: all 4 clients' REATTACH attempts must receive
		// ErrInvalidSession and terminate cleanly without hanging.
		sim.ReconnectNode("target")

		terminateDeadline := time.After(5 * time.Second)
		for i, done := range readerDone {
			select {
			case <-done:
			case <-terminateDeadline:
				t.Fatalf("client-%d did not terminate cleanly after grace TTL expiry", i+1)
			}
			_ = rawConns[i].Close()
		}

		// Fresh dials must immediately succeed after recovery with zero corruption.
		var freshWG sync.WaitGroup
		freshErrs := make([]error, numClients)
		for i := 0; i < numClients; i++ {
			i := i
			freshWG.Add(1)
			go func() {
				defer freshWG.Done()
				c, err := sim.DialClient(ctx, fmt.Sprintf("fresh-client-%d", i+1))
				if err != nil {
					freshErrs[i] = fmt.Errorf("fresh client-%d dial: %w", i+1, err)
					return
				}
				drv := newStreamDriver(c)
				defer func() {
					drv.Close()
					_ = c.Close()
					drv.WaitReader()
				}()
				if err := drv.SendBurst(10, 256, 8*time.Second); err != nil {
					freshErrs[i] = fmt.Errorf("fresh client-%d burst: %w", i+1, err)
					return
				}
				if err := drv.IntegrityErr(); err != nil {
					freshErrs[i] = fmt.Errorf("fresh client-%d integrity: %w", i+1, err)
				}
			}()
		}
		freshWG.Wait()
		for _, err := range freshErrs {
			if err != nil {
				t.Fatal(err)
			}
		}
	})
}

// ── Test 3: Mesh.Serve Lookup -> register TOCTOU Chaos ──────────────────────

type simLookupHookStore struct {
	store.Store
	mu    sync.Mutex
	hooks map[string]func()
}

func (s *simLookupHookStore) armOnce(key string, fn func()) {
	s.mu.Lock()
	if s.hooks == nil {
		s.hooks = map[string]func(){}
	}
	s.hooks[key] = fn
	s.mu.Unlock()
}

func (s *simLookupHookStore) Lookup(key string) (store.LookupResult, bool, error) {
	res, ok, err := s.Store.Lookup(key)
	s.mu.Lock()
	fn := s.hooks[key]
	delete(s.hooks, key)
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
	return res, ok, err
}

// TestServerSimLookupToRegisterRevocationAndDeleteTOCTOU deterministically
// injects a caller revocation and a node deletion in the narrow window between
// Store.Lookup and Mesh.register during real SSH node reconnect.
func TestServerSimLookupToRegisterRevocationAndDeleteTOCTOU(t *testing.T) {
	t.Parallel()

	t.Run("device_revoked_during_target_reconnect", func(t *testing.T) {
		t.Parallel()
		opts := defaultSimOptions(4301)
		opts.innerSSHAuth = true
		opts.directCandidates = false
		opts.numPeerRelays = 0
		var hook *simLookupHookStore
		opts.wrapStore = func(st store.Store) store.Store {
			hook = &simLookupHookStore{Store: st}
			return hook
		}
		sim := newServerSim(t, opts)
		target := sim.nodes["target"]

		devBSigner, devBPub := mintSSHSigner(t)
		if _, err := sim.srv.Mesh.AddDevice(sim.roomID, devBPub, "device-b"); err != nil {
			t.Fatalf("AddDevice(device-b): %v", err)
		}
		waitTargetAuthorizedKey(t, target, devBPub, true, 5*time.Second)

		adminPool := &relayssh.RelayPool{}
		devBPool := &relayssh.RelayPool{}
		t.Cleanup(func() {
			_ = adminPool.Close()
			_ = devBPool.Close()
		})

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		adminSess, err := dialInnerSSHSession(ctx, sim, "admin", sim.adminSigner, adminPool)
		if err != nil {
			t.Fatalf("admin dial: %v", err)
		}
		defer adminSess.Close()

		devBSess, err := dialInnerSSHSession(ctx, sim, "device-b", devBSigner, devBPool)
		if err != nil {
			t.Fatalf("device-b dial: %v", err)
		}
		defer devBSess.Close()

		if err := adminSess.drv.SendBurst(6, 192, 5*time.Second); err != nil {
			t.Fatalf("admin pre-burst: %v", err)
		}
		if err := devBSess.drv.SendBurst(6, 192, 5*time.Second); err != nil {
			t.Fatalf("device-b pre-burst: %v", err)
		}

		// Drop target and arm the Store lookup hook so RemoveDevice fires right
		// between Lookup and register without mutating srv.Mesh.Store concurrently.
		sim.DropNode("target")
		hook.armOnce(target.sshPubStr, func() {
			if err := sim.srv.Mesh.RemoveDevice(sim.roomID, "device-b"); err != nil {
				t.Errorf("RemoveDevice(device-b) in Lookup->register window: %v", err)
			}
		})

		sim.ReconnectNode("target")

		// Target must NOT retain device-b in its authorized keys, device-b must
		// be terminated and refused on redial, and admin must stay healthy.
		waitTargetAuthorizedKey(t, target, devBPub, false, 3*time.Second)
		if !devBSess.waitClosed(3 * time.Second) {
			t.Fatalf("revoked device-b session survived Lookup->register TOCTOU reconnect")
		}
		reDialCtx, reDialCancel := context.WithTimeout(ctx, 3*time.Second)
		freshPool := &relayssh.RelayPool{}
		badSess, badErr := dialInnerSSHSession(reDialCtx, sim, "device-b-redial", devBSigner, freshPool)
		reDialCancel()
		_ = freshPool.Close()
		if badErr == nil {
			badSess.Close()
			t.Fatal("revoked device-b established a fresh session after TOCTOU reconnect")
		}
		if err := adminSess.drv.SendBurst(10, 256, 8*time.Second); err != nil {
			t.Fatalf("admin post-reconnect burst failed: %v", err)
		}
		if err := adminSess.drv.IntegrityErr(); err != nil {
			t.Fatalf("admin integrity error: %v", err)
		}
	})

	t.Run("node_deleted_during_target_reconnect", func(t *testing.T) {
		t.Parallel()
		opts := defaultSimOptions(4302)
		opts.directCandidates = false
		opts.numPeerRelays = 0
		var hook *simLookupHookStore
		opts.wrapStore = func(st store.Store) store.Store {
			hook = &simLookupHookStore{Store: st}
			return hook
		}
		sim := newServerSim(t, opts)
		target := sim.nodes["target"]

		sim.DropNode("target")
		hook.armOnce(target.sshPubStr, func() {
			if err := sim.srv.Mesh.RemoveNode(sim.roomID, "target"); err != nil {
				t.Errorf("RemoveNode(target) in Lookup->register window: %v", err)
			}
		})

		if err := target.connect("", sim.addr); err == nil {
			t.Fatal("deleted target node unexpectedly completed connect (zombie tunnel)")
		}
		simutil.WaitUntil(t, 2*time.Second, "deleted target not held in mesh", func() bool {
			return !sim.srv.Mesh.HoldsNode(sim.roomID, target.sshPubStr)
		})
	})
}
