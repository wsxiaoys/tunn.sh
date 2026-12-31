package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/prefs"
)

type fakeExposeProc struct {
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter
	waitCh  chan error
	done    chan struct{}
	once    sync.Once
}

func newFakeExposeProc() *fakeExposeProc {
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	return &fakeExposeProc{
		stdoutR: outR,
		stdoutW: outW,
		stderrR: errR,
		stderrW: errW,
		waitCh:  make(chan error, 1),
		done:    make(chan struct{}),
	}
}

func (p *fakeExposeProc) Stdout() io.Reader { return p.stdoutR }
func (p *fakeExposeProc) Stderr() io.Reader { return p.stderrR }

func (p *fakeExposeProc) Wait() error {
	err := <-p.waitCh
	return err
}

func (p *fakeExposeProc) writeStdout(s string) {
	_, _ = io.WriteString(p.stdoutW, s)
}

func (p *fakeExposeProc) writeStderr(s string) {
	_, _ = io.WriteString(p.stderrW, s)
}

func (p *fakeExposeProc) finish(err error) {
	p.once.Do(func() {
		_ = p.stdoutW.Close()
		_ = p.stderrW.Close()
		p.waitCh <- err
		close(p.done)
	})
}

func TestBuildExposeSSHSpecAndRedaction(t *testing.T) {
	t.Parallel()

	rule := prefs.ExposeRule{
		Name:         "api",
		Target:       "127.0.0.1:8080",
		PreserveHost: true,
		Auth:         "alice:super-secret-pass",
	}

	// Direct :22 spec with custom TUNN_SSH prefix and custom port.
	spec := buildExposeSSHSpec(
		rule,
		"relay.example.com:2222",
		[]string{"ssh", "-i", "/tmp/id_ed25519"},
		false,
		nil,
		nil,
	)
	if spec.SSHBin != "ssh" {
		t.Fatalf("SSHBin = %q, want ssh", spec.SSHBin)
	}
	joined := strings.Join(spec.Args, " ")
	for _, want := range []string{
		"-i /tmp/id_ed25519",
		"-T",
		"-o BatchMode=yes",
		"-o ServerAliveInterval=15",
		"-o ServerAliveCountMax=3",
		"-o ProxyCommand=none",
		"-p 2222",
		"-R api:80:127.0.0.1:8080",
		"expose@relay.example.com",
		"-- --preserve-host --auth alice:super-secret-pass",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("direct spec missing %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "ExitOnForwardFailure") {
		t.Errorf("direct spec must not pass ExitOnForwardFailure so server diagnostics reach stderr:\n%s", joined)
	}

	// Password redaction in args and free text.
	redactedArgs := strings.Join(redactExposeArgs(spec.Args), " ")
	if strings.Contains(redactedArgs, "super-secret-pass") {
		t.Fatalf("redactExposeArgs leaked password: %s", redactedArgs)
	}
	if !strings.Contains(redactedArgs, "--auth alice:<redacted>") {
		t.Fatalf("redactExposeArgs = %s, want alice:<redacted>", redactedArgs)
	}
	redactedLine := redactExposeText("cmd --auth alice:super-secret-pass err=super-secret-pass", rule.Auth)
	if strings.Contains(redactedLine, "super-secret-pass") {
		t.Fatalf("redactExposeText leaked password: %s", redactedLine)
	}

	// Named rule with :443 fallback ProxyCommand and no optional flags.
	defSpec := buildExposeSSHSpec(
		prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"},
		"tunn.sh",
		[]string{"ssh", "-i", "/tmp/key"},
		true,
		func(string) (string, bool) { return "wss://tunn.sh:443", true },
		func() (string, error) { return "/usr/local/bin/tunn", nil },
	)
	defJoined := strings.Join(defSpec.Args, " ")
	if !strings.Contains(defJoined, "-R web:80:127.0.0.1:3000") {
		t.Errorf("named rule forward missing in %s", defJoined)
	}
	// On Windows, ssh443.ProxyCommand double-quotes the executable path via
	// winQuoteExe (internal/ssh443/proxycommand.go:106), whereas POSIX leaves
	// unproblematic paths unquoted.
	hasExpose443ProxyCommand := func(joined string) bool {
		hasProxy := strings.Contains(joined, "ProxyCommand=/usr/local/bin/tunn _ssh443") ||
			strings.Contains(joined, `ProxyCommand="/usr/local/bin/tunn" _ssh443`)
		return hasProxy && strings.Contains(joined, "wss://tunn.sh:443")
	}
	for _, tc := range []struct {
		name string
		spec string
		want bool
	}{
		{
			name: "posix",
			spec: "-o ProxyCommand=/usr/local/bin/tunn _ssh443 wss://tunn.sh:443",
			want: true,
		},
		{
			name: "windows",
			spec: `-o ProxyCommand="/usr/local/bin/tunn" _ssh443 wss://tunn.sh:443`,
			want: true,
		},
		{
			name: "missing_proxy_command",
			spec: "-o ProxyCommand=none wss://tunn.sh:443",
			want: false,
		},
		{
			name: "missing_relay_url",
			spec: "-o ProxyCommand=/usr/local/bin/tunn _ssh443",
			want: false,
		},
	} {
		if got := hasExpose443ProxyCommand(tc.spec); got != tc.want {
			t.Errorf("hasExpose443ProxyCommand(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !hasExpose443ProxyCommand(defJoined) {
		t.Errorf(":443 ProxyCommand missing in %s", defJoined)
	}
	if !strings.Contains(defJoined, "--relay tunn.sh") {
		t.Errorf(":443 ProxyCommand missing --relay tunn.sh in %s", defJoined)
	}
	noIDSpec := buildExposeSSHSpec(
		prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"},
		"tunn.sh",
		[]string{"ssh"},
		true,
		func(string) (string, bool) { return "wss://tunn.sh:443", true },
		func() (string, error) { return "/usr/local/bin/tunn", nil },
	)
	noIDJoined := strings.Join(noIDSpec.Args, " ")
	if !strings.Contains(noIDJoined, "--relay tunn.sh") || strings.Contains(noIDJoined, " -i ") {
		t.Errorf("expose :443 without explicit -i = %s; want --relay tunn.sh and no injected -i", noIDJoined)
	}
	if strings.Contains(defJoined, " -- ") {
		t.Errorf("default rule without flags should not include remote '--' args: %s", defJoined)
	}

	// Auth with space is POSIX-quoted and still redacted properly.
	spaceRule := prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000", Auth: "alice:pass word"}
	spaceSpec := buildExposeSSHSpec(spaceRule, "tunn.sh", nil, false, nil, nil)
	if !strings.Contains(strings.Join(spaceSpec.Args, " "), "'alice:pass word'") {
		t.Fatalf("expected quoted auth arg, got %v", spaceSpec.Args)
	}
	if strings.Contains(strings.Join(redactExposeArgs(spaceSpec.Args), " "), "pass word") {
		t.Fatalf("redactExposeArgs leaked quoted auth password")
	}
}

func TestExposeSupervisorLifecycleAndRedaction(t *testing.T) {
	t.Parallel()

	var logBuf syncBuffer
	var starts atomic.Int32
	procReady := make(chan *fakeExposeProc, 4)

	sup := newTestExposeSupervisor(t, exposeSupervisorConfig{
		Log:            &logBuf,
		InitialBackoff: 15 * time.Millisecond,
		MaxBackoff:     60 * time.Millisecond,
		HealthyReset:   50 * time.Millisecond,
		StopWait:       2 * time.Second,
		Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
			starts.Add(1)
			p := newFakeExposeProc()
			go func() {
				<-ctx.Done()
				p.finish(ctx.Err())
			}()
			procReady <- p
			return p, nil
		},
	})

	sup.Upsert(prefs.ExposeRule{
		Name:   "web",
		Target: "127.0.0.1:3000",
		Auth:   "dev:top-secret-password",
	})

	p1 := <-procReady
	p1.writeStdout("tunn.sh expose active:\n  https://web-amber-otter.expose.example.com\nPress Ctrl-C to stop.\n")

	st, ok := sup.WaitInitial(context.Background(), "web", 2*time.Second)
	if !ok {
		t.Fatal("WaitInitial returned ok=false")
	}
	if st.State != exposeStateConnected {
		t.Fatalf("state = %q, want %q", st.State, exposeStateConnected)
	}
	if st.URL != "https://web-amber-otter.expose.example.com" {
		t.Fatalf("url = %q, want https://web-amber-otter.expose.example.com", st.URL)
	}
	if !st.HasAuth || st.Since == nil {
		t.Fatalf("expected HasAuth=true and non-nil Since, got %+v", st)
	}

	// Emit stderr with password to verify redaction in logs and errors.
	p1.writeStderr("debug: auth failed for dev:top-secret-password\n")
	p1.finish(errors.New("exit status 255"))

	// Supervisor should reconnect automatically.
	p2 := <-procReady
	p2.writeStdout("  https://web-amber-otter.expose.example.com\n")

	waitForCond(t, 2*time.Second, "web reconnected with restarts >= 1", func() bool {
		cur, _ := sup.Get("web")
		return cur.State == exposeStateConnected && cur.Restarts >= 1
	})
	cur, _ := sup.Get("web")
	if cur.State != exposeStateConnected || cur.Restarts < 1 {
		t.Fatalf("after reconnect: %+v, want connected with restarts >= 1", cur)
	}

	// Clean remove cancels child process cleanly.
	if !sup.Remove("web") {
		t.Fatal("Remove(web) = false, want true")
	}
	select {
	case <-p2.done:
	case <-time.After(time.Second):
		t.Fatal("child process did not exit on Remove")
	}
	if sup.Count() != 0 {
		t.Fatalf("Count() = %d after Remove, want 0", sup.Count())
	}

	if strings.Contains(logBuf.String(), "top-secret-password") {
		t.Fatalf("supervisor logs leaked plaintext password:\n%s", logBuf.String())
	}
}

func TestExposeSupervisor443FallbackAndErrorClassification(t *testing.T) {
	t.Parallel()

	t.Run("auto 443 fallback on direct :22 failure", func(t *testing.T) {
		t.Parallel()
		var specs []exposeRunSpec
		var mu sync.Mutex

		sup := newTestExposeSupervisor(t, exposeSupervisorConfig{
			SSH443Policy:   func(string) string { return "auto" },
			SSH443URL:      func(string) (string, bool) { return "wss://tunn.sh:443", true },
			InitialBackoff: 5 * time.Second, // long backoff proves :443 retry is immediate
			Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
				mu.Lock()
				specs = append(specs, spec)
				attempt := len(specs)
				mu.Unlock()

				p := newFakeExposeProc()
				go func() {
					if attempt == 1 {
						p.writeStderr("ssh: connect to host tunn.sh port 22: Connection refused\n")
						p.finish(errors.New("exit status 255"))
						return
					}
					p.writeStdout("  https://amber-otter.expose.example.com\n")
					<-ctx.Done()
					p.finish(ctx.Err())
				}()
				return p, nil
			},
		})

		sup.Upsert(prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"})
		st, ok := sup.WaitInitial(context.Background(), "web", 2*time.Second)
		if !ok || st.State != exposeStateConnected || st.URL != "https://amber-otter.expose.example.com" {
			t.Fatalf("WaitInitial = (%+v, %v), want connected over :443", st, ok)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(specs) < 2 || specs[0].Fallback || !specs[1].Fallback {
			t.Fatalf("expected attempt 1 direct (false) then attempt 2 fallback (true), got %d specs", len(specs))
		}
	})

	t.Run("non-retryable server error surfaces immediately without 443 fallback", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32

		sup := newTestExposeSupervisor(t, exposeSupervisorConfig{
			SSH443Policy:   func(string) string { return "auto" },
			SSH443URL:      func(string) (string, bool) { return "wss://tunn.sh:443", true },
			InitialBackoff: 5 * time.Second,
			Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
				attempts.Add(1)
				p := newFakeExposeProc()
				go func() {
					p.writeStderr("tunn.sh: permission denied (restricted nodes cannot expose public routes)\n")
					p.finish(errors.New("exit status 1"))
				}()
				return p, nil
			},
		})

		sup.Upsert(prefs.ExposeRule{Name: "app", Target: "127.0.0.1:3000"})
		st, ok := sup.WaitInitial(context.Background(), "app", 2*time.Second)
		if !ok || st.State != exposeStateError {
			t.Fatalf("WaitInitial = (%+v, %v), want state=error", st, ok)
		}
		if !strings.Contains(st.LastError, "restricted") {
			t.Fatalf("LastError = %q, want restricted message", st.LastError)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1 (must not trigger :443 fallback on server refusal)", attempts.Load())
		}
	})
}

func newTestExposeSupervisor(t *testing.T, cfg exposeSupervisorConfig) *exposeSupervisor {
	t.Helper()
	if cfg.Relay == nil {
		cfg.Relay = func() string { return "tunn.sh" }
	}
	if cfg.DataDir == nil {
		cfg.DataDir = func() string { return "" }
	}
	if cfg.SSH == nil {
		cfg.SSH = func() []string { return []string{"ssh"} }
	}
	if cfg.SSH443Policy == nil {
		cfg.SSH443Policy = func(string) string { return "off" }
	}
	if cfg.Netmon == nil {
		cfg.Netmon = func(context.Context) (<-chan netmon.Change, func()) { return nil, nil }
	}
	ctx, cancel := context.WithCancel(context.Background())
	sup := newExposeSupervisor(ctx, cfg)
	t.Cleanup(func() { sup.StopAll(); cancel() })
	return sup
}

func waitForCond(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-deadline.C:
			if !cond() {
				t.Fatalf("timed out waiting for %s", desc)
			}
			return
		}
	}
}

func TestExposeSupervisorNetmonFastReconnect(t *testing.T) {
	t.Parallel()

	netCh := make(chan netmon.Change, 4)
	procCh := make(chan *fakeExposeProc, 8)
	var attempt atomic.Int32

	sup := newTestExposeSupervisor(t, exposeSupervisorConfig{
		InitialBackoff: 10 * time.Second, // huge backoff to prove netmon wakes immediately
		MaxBackoff:     30 * time.Second,
		Netmon: func(context.Context) (<-chan netmon.Change, func()) {
			return netCh, func() {}
		},
		Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
			n := attempt.Add(1)
			p := newFakeExposeProc()
			go func() {
				if n == 1 {
					// Attempt 1 fails -> worker enters 10s backoff sleep.
					p.writeStderr("network unreachable\n")
					p.finish(errors.New("exit status 255"))
					return
				}
				// Attempt 2 and 3 connect and stay open until cancelled.
				p.writeStdout(fmt.Sprintf("  https://r%d.expose.example.com\n", n))
				<-ctx.Done()
				p.finish(ctx.Err())
			}()
			procCh <- p
			return p, nil
		},
	})

	sup.Upsert(prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"})
	<-procCh // attempt 1 fails

	// Wait until worker enters reconnecting state.
	waitForCond(t, 2*time.Second, "web enters reconnecting", func() bool {
		st, ok := sup.Get("web")
		return ok && st.State == exposeStateReconnecting
	})

	// 1. netmon wake during 10s backoff triggers immediate attempt 2.
	netCh <- netmon.Change{Reason: netmon.ReasonIface}
	var p2 *fakeExposeProc
	select {
	case p2 = <-procCh:
	case <-time.After(2 * time.Second):
		t.Fatal("netmon did not wake worker from backoff sleep")
	}

	// Wait for attempt 2 to report connected.
	waitForCond(t, 2*time.Second, "attempt 2 connected to r2", func() bool {
		st, ok := sup.Get("web")
		return ok && st.State == exposeStateConnected && st.URL == "https://r2.expose.example.com"
	})

	// 2. netmon sleep-wake while connected tears down p2 and immediately starts attempt 3.
	netCh <- netmon.Change{Reason: netmon.ReasonWake}
	select {
	case <-p2.done:
	case <-time.After(2 * time.Second):
		t.Fatal("netmon wake did not tear down active subprocess")
	}
	select {
	case <-procCh:
	case <-time.After(2 * time.Second):
		t.Fatal("netmon wake did not trigger immediate reconnect attempt 3")
	}

	waitForCond(t, 2*time.Second, "attempt 3 connected to r3", func() bool {
		st, ok := sup.Get("web")
		return ok && st.State == exposeStateConnected && st.URL == "https://r3.expose.example.com"
	})
}

func TestExposeSupervisorSiblingIsolation(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	startsByName := map[string]int{}
	activeProcs := map[string]*fakeExposeProc{}

	sup := newTestExposeSupervisor(t, exposeSupervisorConfig{
		Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
			p := newFakeExposeProc()
			mu.Lock()
			startsByName[spec.Rule.Name]++
			activeProcs[spec.Rule.Name] = p
			mu.Unlock()
			go func() {
				p.writeStdout(fmt.Sprintf("  https://%s.expose.example.com\n", spec.Rule.Name))
				<-ctx.Done()
				p.finish(ctx.Err())
			}()
			return p, nil
		},
	})

	sup.Upsert(prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"})
	sup.Upsert(prefs.ExposeRule{Name: "api", Target: "127.0.0.1:8080"})
	if st, ok := sup.WaitInitial(context.Background(), "web", 2*time.Second); !ok || st.State != exposeStateConnected {
		t.Fatalf("web failed to connect: %+v", st)
	}
	if st, ok := sup.WaitInitial(context.Background(), "api", 2*time.Second); !ok || st.State != exposeStateConnected {
		t.Fatalf("api failed to connect: %+v", st)
	}

	mu.Lock()
	webProc := activeProcs["web"]
	mu.Unlock()

	// Add docs, update api's target, remove docs -> web MUST NOT be restarted.
	sup.Upsert(prefs.ExposeRule{Name: "docs", Target: "127.0.0.1:4000"})
	_, _ = sup.WaitInitial(context.Background(), "docs", 2*time.Second)

	sup.Upsert(prefs.ExposeRule{Name: "api", Target: "127.0.0.1:9090"})
	_, _ = sup.WaitInitial(context.Background(), "api", 2*time.Second)

	sup.Remove("docs")

	select {
	case <-webProc.done:
		t.Fatal("sibling rule 'web' was disturbed when mutating 'api'/'docs'")
	default:
	}

	mu.Lock()
	defer mu.Unlock()
	if startsByName["web"] != 1 {
		t.Fatalf("web starts = %d, want 1", startsByName["web"])
	}
	if startsByName["api"] != 2 {
		t.Fatalf("api starts = %d, want 2 after target update", startsByName["api"])
	}
	if startsByName["docs"] != 1 {
		t.Fatalf("docs starts = %d, want 1", startsByName["docs"])
	}
}

func TestExposeSupervisorUpsertRestartsOnRelayChange(t *testing.T) {
	t.Parallel()

	var relayMu sync.Mutex
	currentRelay := "relay-a.example.test"

	var startsMu sync.Mutex
	var seenRelays []string
	var procs []*fakeExposeProc

	sup := newExposeSupervisor(context.Background(), exposeSupervisorConfig{
		Relay: func() string {
			relayMu.Lock()
			defer relayMu.Unlock()
			return currentRelay
		},
		DataDir:      func() string { return t.TempDir() },
		SSH:          func() []string { return []string{"ssh"} },
		SSH443Policy: func(string) string { return "never" },
		Netmon: func(ctx context.Context) (<-chan netmon.Change, func()) {
			return make(chan netmon.Change), func() {}
		},
		Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
			p := newFakeExposeProc()
			startsMu.Lock()
			seenRelays = append(seenRelays, spec.Relay)
			procs = append(procs, p)
			startsMu.Unlock()
			go func() {
				p.writeStdout("  https://room." + spec.Relay + "\n")
				<-ctx.Done()
				p.finish(ctx.Err())
			}()
			return p, nil
		},
		StopWait: time.Second,
	})
	defer sup.StopAll()

	rule := prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"}
	sup.Upsert(rule)
	st, ok := sup.WaitInitial(context.Background(), "web", 2*time.Second)
	if !ok || st.State != exposeStateConnected || st.URL != "https://room.relay-a.example.test" {
		t.Fatalf("initial status = (%+v, %v), want connected on relay-a", st, ok)
	}

	// Re-upserting identical rule on the same relay reuses the active worker.
	sup.Upsert(rule)
	startsMu.Lock()
	if len(seenRelays) != 1 {
		startsMu.Unlock()
		t.Fatalf("same-relay upsert started %d workers, want 1", len(seenRelays))
	}
	firstProc := procs[0]
	startsMu.Unlock()

	// Switching relay and re-upserting the same rule restarts on the new relay.
	relayMu.Lock()
	currentRelay = "relay-b.example.test:2222"
	relayMu.Unlock()

	sup.Upsert(rule)
	st, ok = sup.WaitInitial(context.Background(), "web", 2*time.Second)
	if !ok || st.State != exposeStateConnected || st.URL != "https://room.relay-b.example.test:2222" {
		t.Fatalf("post-relay-change status = (%+v, %v), want connected on relay-b", st, ok)
	}

	select {
	case <-firstProc.done:
	case <-time.After(2 * time.Second):
		t.Fatal("previous worker on relay-a was not stopped after relay change")
	}

	startsMu.Lock()
	defer startsMu.Unlock()
	if len(seenRelays) != 2 || seenRelays[0] != "relay-a.example.test" || seenRelays[1] != "relay-b.example.test:2222" {
		t.Fatalf("seenRelays = %v, want [relay-a.example.test relay-b.example.test:2222]", seenRelays)
	}
}

func TestExposeCLIParsingAndForegroundMode(t *testing.T) {
	statusEnv(t)

	// Help & empty args.
	var out, errb strings.Builder
	if code := run([]string{"expose"}, &out, &errb); code != exitUsage {
		t.Fatalf("tunn expose (no args) exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errb.String(), usageExpose) {
		t.Fatalf("stderr = %q, want usageExpose", errb.String())
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "-h"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose -h exit = %d, want 0", code)
	}
	if !strings.Contains(errb.String(), usageExposeList) || !strings.Contains(errb.String(), usageExposeRm) {
		t.Fatalf("expose -h stderr = %q, want ls & rm usage", errb.String())
	}

	// UsageTo advertises expose commands.
	var usageBuf strings.Builder
	usageTo(&usageBuf)
	for _, want := range []string{usageExpose, usageExposeList, usageExposeRm} {
		if !strings.Contains(usageBuf.String(), want) {
			t.Errorf("usageTo missing %q", want)
		}
	}

	// Invalid arguments rejected cleanly (including missing --name and missing rm target).
	for _, bad := range [][]string{
		{"expose", "3000"},
		{"expose", "3000", "--name", ""},
		{"expose", "3000", "--name", "   "},
		{"expose", "3000", "--name", strings.Repeat("a", prefs.MaxExposeNameLen+1)},
		{"expose", "notaport", "--name", "web"},
		{"expose", "3000", "--name", "bad.name"},
		{"expose", "3000", "--name", "web", "--auth", "nocolon"},
		{"expose", "rm"},
		{"expose", "rm", "web", "--all"},
		{"expose", "rm", "bad.name"},
		{"expose", "ls", "extra"},
	} {
		out.Reset()
		errb.Reset()
		if code := run(bad, &out, &errb); code != exitUsage {
			t.Errorf("run(%v) exit = %d, want %d (stderr=%q)", bad, code, exitUsage, errb.String())
		}
	}

	// Foreground mode (-f) with flags AFTER positional target, does NOT touch prefs.json.
	deps := withAppDeps(t)
	fgCtx, fgCancel := context.WithCancel(context.Background())
	deps.ExposeForegroundSignalCtx = func() (context.Context, context.CancelFunc) {
		return fgCtx, fgCancel
	}
	var gotSpec exposeRunSpec
	deps.ExposeForegroundStart = func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
		gotSpec = spec
		p := newFakeExposeProc()
		go func() {
			p.writeStdout("tunn.sh expose active:\n  https://preview-room.expose.example.com\n")
			// Trigger Ctrl-C shortly after printing URL.
			fgCancel()
			<-ctx.Done()
			p.finish(ctx.Err())
		}()
		return p, nil
	}

	out.Reset()
	errb.Reset()
	code := run([]string{"expose", "-f", "3000", "--name", "preview", "--preserve-host", "--auth", "u:p"}, &out, &errb)
	if code != 0 {
		t.Fatalf("tunn expose -f exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if gotSpec.Rule.Name != "preview" || gotSpec.Rule.Target != "127.0.0.1:3000" || !gotSpec.Rule.PreserveHost || gotSpec.Rule.Auth != "u:p" {
		t.Fatalf("foreground spec rule = %+v, unexpected", gotSpec.Rule)
	}
	if !strings.Contains(out.String(), "https://preview-room.expose.example.com") {
		t.Fatalf("foreground stdout = %q, want assigned URL", out.String())
	}
	// Foreground mode must NOT persist anything to prefs.json.
	dataPrefs, _ := prefs.Load(statusConfig().DataDir)
	if len(dataPrefs.Expose) != 0 {
		t.Fatalf("foreground mode mutated prefs.json: %+v", dataPrefs.Expose)
	}

	// Offline `tunn expose ls --json` returns empty rules array cleanly.
	deps.FetchRoomExposes = func(context.Context, string) ([]exposeRoomRoute, error) { return nil, nil }
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "ls", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose ls --json exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	var listResp exposeListResp
	if err := json.Unmarshal(bytes.TrimSpace([]byte(out.String())), &listResp); err != nil {
		t.Fatalf("decode ls --json: %v (raw=%q)", err, out.String())
	}
	if listResp.Rules == nil || len(listResp.Rules) != 0 {
		t.Fatalf("ls --json rules = %+v, want empty non-nil slice", listResp.Rules)
	}
}

func TestExposeSupervisorExponentialBackoffAndReset(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {

		var mu sync.Mutex
		var timestamps []time.Time
		var attempt atomic.Int32
		doneCh := make(chan struct{})

		sup := newTestExposeSupervisor(t, exposeSupervisorConfig{
			SSH443Policy:   func(string) string { return "off" },
			InitialBackoff: 60 * time.Millisecond,
			MaxBackoff:     200 * time.Millisecond,
			HealthyReset:   80 * time.Millisecond,
			Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
				n := attempt.Add(1)
				mu.Lock()
				timestamps = append(timestamps, time.Now())
				mu.Unlock()

				p := newFakeExposeProc()
				go func() {
					switch n {
					case 1, 2, 3:
						// Immediate failures -> backoff grows 60ms -> 120ms -> 200ms (capped).
						p.writeStderr("connection refused\n")
						p.finish(errors.New("exit status 255"))
					case 4:
						// Stay healthy past HealthyReset (80ms), then drop -> backoff resets to 60ms.
						p.writeStdout("  https://ok.expose.example.com\n")
						time.Sleep(120 * time.Millisecond)
						p.finish(errors.New("exit status 255"))
					default:
						p.writeStdout("  https://ok.expose.example.com\n")
						if n == 5 {
							close(doneCh)
						}
						<-ctx.Done()
						p.finish(ctx.Err())
					}
				}()
				return p, nil
			},
		})

		sup.Upsert(prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"})
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("did not reach attempt 5 in time (attempts=%d)", attempt.Load())
		}

		mu.Lock()
		ts := append([]time.Time(nil), timestamps...)
		mu.Unlock()
		if len(ts) < 5 {
			t.Fatalf("got %d timestamps, want >= 5", len(ts))
		}
		// Backoff 1->2 (~60ms), 2->3 (~120ms), 3->4 (~200ms cap).
		d12 := ts[1].Sub(ts[0])
		d23 := ts[2].Sub(ts[1])
		d34 := ts[3].Sub(ts[2])
		if d23 < d12 {
			t.Errorf("expected backoff growth: d12=%v, d23=%v", d12, d23)
		}
		if d34 > 600*time.Millisecond {
			t.Errorf("expected capped backoff <= 200ms (+scheduling): d34=%v", d34)
		}
	})
}

func TestExposeUsesHostTunnIdentityAndSSH443ConfigHost(t *testing.T) {
	var gotSpec exposeRunSpec
	started := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup := newExposeSupervisor(ctx, exposeSupervisorConfig{
		Relay: func() string { return "tunn.sh" },
		SSH:   func() []string { return []string{"ssh"} },
		ResolveSSH: func(_ context.Context, _ []string) []string {
			return []string{"ssh", "-i", "/data/host_ed25519", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}
		},
		SSH443Policy: func(string) string { return "always" },
		SSH443URL:    func(string) (string, bool) { return "wss://tunn.sh:443", true },
		Executable:   func() (string, error) { return "/usr/local/bin/tunn", nil },
		Netmon: func(ctx context.Context) (<-chan netmon.Change, func()) {
			ch := make(chan netmon.Change)
			return ch, func() {}
		},
		Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
			gotSpec = spec
			select {
			case started <- struct{}{}:
			default:
			}
			p := newFakeExposeProc()
			go func() {
				<-ctx.Done()
				p.finish(ctx.Err())
			}()
			return p, nil
		},
	})
	defer sup.Remove("web")

	sup.Upsert(prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("expose worker did not start")
	}

	joined := strings.Join(gotSpec.Args, " ")
	for _, want := range []string{
		"-i /data/host_ed25519",
		"-o IdentitiesOnly=yes",
		"-o IdentityAgent=none",
		"--ssh-host probe.tunn",
		"expose@tunn.sh",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expose argv = %q, missing %q", joined, want)
		}
	}
}

func TestClassifyExposeErrorStructuredCodesAndLegacyFallback(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		stderr       []string
		waitErr      error
		wantCode     string
		wantOwner    string
		wantNonRetry bool
		wantSubstr   string
	}{
		{
			name: "conflict with node owner beats OpenSSH warning",
			stderr: []string{
				"Warning: remote port forwarding failed for listen port 80",
				`tunn.sh: expose "web" failed: already exposed by node "workstation-a" (https://web-abcdefgh.expose.example.com)`,
			},
			wantCode:     exposeErrConflict,
			wantOwner:    "workstation-a",
			wantNonRetry: true,
			wantSubstr:   `already exposed by node "workstation-a"`,
		},
		{
			name: "conflict with device owner",
			stderr: []string{
				`tunn.sh: expose "api" failed: already exposed by device "laptop-1" (https://api-abcdefgh.expose.example.com)`,
			},
			wantCode:     exposeErrConflict,
			wantOwner:    "laptop-1",
			wantNonRetry: true,
			wantSubstr:   `already exposed by device "laptop-1"`,
		},
		{
			name:         "conflict without owner",
			stderr:       []string{`tunn.sh: expose "api" failed: route name already in use (https://api-abcdefgh.expose.example.com)`},
			wantCode:     exposeErrConflict,
			wantNonRetry: true,
			wantSubstr:   "route name already in use",
		},
		{
			name:         "revoked by member",
			stderr:       []string{`tunn.sh: expose "web" revoked by device "laptop-1"`},
			wantCode:     exposeErrRevoked,
			wantNonRetry: true,
			wantSubstr:   `revoked by device "laptop-1"`,
		},
		{
			name:         "restricted node",
			stderr:       []string{"Warning: remote port forwarding failed for listen port 80", "tunn.sh: permission denied (restricted nodes cannot expose public routes)"},
			wantCode:     exposeErrRestricted,
			wantNonRetry: true,
			wantSubstr:   "restricted nodes",
		},
		{
			name:         "disabled on server",
			stderr:       []string{"Warning: remote port forwarding failed for listen port 80", "tunn.sh: public expose is disabled on this server"},
			wantCode:     exposeErrDisabled,
			wantNonRetry: true,
			wantSubstr:   "public expose is disabled",
		},
		{
			name:         "invalid bind name",
			stderr:       []string{"Warning: remote port forwarding failed for listen port 80", `tunn.sh: expose "bad_name" failed: invalid bind name (must be 1..54 chars)`},
			wantCode:     exposeErrInvalidName,
			wantNonRetry: true,
			wantSubstr:   "invalid bind name",
		},
		{
			name: "legacy server fallback",
			stderr: []string{
				"Warning: remote port forwarding failed for listen port 80",
				"tunn.sh: no forwarded ports; pass -R <name>:80:127.0.0.1:<port>",
			},
			wantCode:     exposeErrConflict,
			wantNonRetry: true,
			wantSubstr:   "remote port forwarding failed",
		},
		{
			name:         "transient network error",
			stderr:       []string{"ssh: connect to host tunn.sh port 22: Connection timed out"},
			wantCode:     exposeErrNetwork,
			wantNonRetry: false,
			wantSubstr:   "Connection timed out",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, msg, owner, nonRetry := classifyExposeError(tc.stderr, tc.waitErr, "")
			if code != tc.wantCode || owner != tc.wantOwner || nonRetry != tc.wantNonRetry || !strings.Contains(msg, tc.wantSubstr) {
				t.Fatalf("classifyExposeError = (code=%q, owner=%q, nonRetry=%v, msg=%q), want (code=%q, owner=%q, nonRetry=%v, substr=%q)",
					code, owner, nonRetry, msg, tc.wantCode, tc.wantOwner, tc.wantNonRetry, tc.wantSubstr)
			}
		})
	}
}

func TestExposeSupervisorRevokedStopsReconnectAndFiresCallback(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	revokedCh := make(chan string, 1)
	procCh := make(chan *fakeExposeProc, 2)

	sup := newTestExposeSupervisor(t, exposeSupervisorConfig{
		InitialBackoff: 20 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
		OnRevoked: func(name string) {
			revokedCh <- name
		},
		Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
			attempts.Add(1)
			p := newFakeExposeProc()
			procCh <- p
			return p, nil
		},
	})

	w := sup.Upsert(prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"})
	p1 := <-procCh
	p1.writeStdout("tunn.sh expose active:\n  https://web-abcdefgh.expose.example.com\nPress Ctrl-C to stop.\n")
	if st, ok := sup.WaitInitial(context.Background(), "web", 2*time.Second); !ok || st.State != exposeStateConnected {
		t.Fatalf("WaitInitial = (%+v, %v), want connected", st, ok)
	}

	// Server sends revoke notice and exits process.
	p1.writeStderr(`tunn.sh: expose "web" revoked by node "workstation-b"` + "\n")
	p1.finish(errors.New("exit status 1"))

	select {
	case gotName := <-revokedCh:
		if gotName != "web" {
			t.Fatalf("OnRevoked(%q), want web", gotName)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnRevoked callback")
	}
	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		t.Fatal("revoked worker did not terminate")
	}
	// Ensure no reconnect happens after backoff window.
	time.Sleep(80 * time.Millisecond)
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d after revoke, want 1 (must not reconnect)", attempts.Load())
	}
	if sup.Count() != 0 {
		t.Fatalf("sup.Count() = %d after revoke, want 0", sup.Count())
	}
}

func TestBuildExposeSSHArgsExactOrder(t *testing.T) {
	t.Parallel()

	rule := prefs.ExposeRule{
		Name:         "api",
		Target:       "127.0.0.1:8080",
		PreserveHost: true,
		Auth:         "alice:secret",
	}
	spec := buildExposeSSHSpec(rule, "relay.example.com:2222", []string{"ssh", "-i", "/tmp/id_ed25519"}, false, nil, nil)
	wantSpecArgs := []string{
		"-i", "/tmp/id_ed25519",
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ProxyCommand=none",
		"-p", "2222",
		"-R", "api:80:127.0.0.1:8080",
		"expose@relay.example.com",
		"--", "--preserve-host", "--auth", "alice:secret",
	}
	if !slices.Equal(spec.Args, wantSpecArgs) {
		t.Fatalf("buildExposeSSHSpec args = %q, want %q", spec.Args, wantSpecArgs)
	}

}

func TestBuildExposeListSSHArgsPolicies(t *testing.T) {
	if exposeRoomListTimeout < 5*time.Second {
		t.Fatalf("exposeRoomListTimeout = %v, want >= 5s so Happy Eyeballs/:443 handshake is not starved", exposeRoomListTimeout)
	}

	ctx := context.Background()
	sshCmd := []string{"/usr/bin/ssh", "-i", "/tmp/id_ed25519"}
	t.Setenv("TUNN_SSH_443_URL", "")
	t.Setenv("TUNN_DATA", t.TempDir())

	checkNoControlMaster := func(t *testing.T, args []string) {
		t.Helper()
		joined := strings.Join(args, " ")
		for _, forbidden := range []string{"ControlMaster", "ControlPath", "ControlPersist"} {
			if strings.Contains(joined, forbidden) {
				t.Errorf("expose@ args must not include %s: %q", forbidden, joined)
			}
		}
	}

	t.Run("non-22 relay exact arg order", func(t *testing.T) {
		t.Setenv("TUNN_SSH_443", "auto")
		bin, listArgs := buildExposeListSSHArgs(ctx, "relay.example.com:2222", sshCmd)
		if bin != "/usr/bin/ssh" {
			t.Fatalf("bin = %q, want /usr/bin/ssh", bin)
		}
		wantListArgs := []string{
			"-i", "/tmp/id_ed25519",
			"-T",
			"-o", "BatchMode=yes",
			"-o", "ConnectTimeout=5",
			"-o", "ProxyCommand=none",
			"-p", "2222",
			"expose@relay.example.com",
			"ls", "--json",
		}
		if !slices.Equal(listArgs, wantListArgs) {
			t.Fatalf("args = %q, want %q", listArgs, wantListArgs)
		}
		checkNoControlMaster(t, listArgs)
	})

	t.Run("auto mode uses TargetProxyCommandArgs Happy Eyeballs", func(t *testing.T) {
		t.Setenv("TUNN_SSH_443", "auto")
		bin, args := buildExposeListSSHArgs(ctx, "", sshCmd)
		if bin != "/usr/bin/ssh" {
			t.Fatalf("bin = %q, want /usr/bin/ssh", bin)
		}
		wantProxy := cli.TargetProxyCommandArgs(ctx, prefs.DefaultRelay, sshCmd)
		wantArgs := append([]string{
			"-i", "/tmp/id_ed25519",
			"-T",
			"-o", "BatchMode=yes",
			"-o", "ConnectTimeout=5",
		}, wantProxy...)
		wantArgs = append(wantArgs, "expose@"+prefs.DefaultRelay, "ls", "--json")
		if !slices.Equal(args, wantArgs) {
			t.Fatalf("args = %q, want %q", args, wantArgs)
		}
		joined := strings.Join(args, " ")
		for _, want := range []string{"_ssh443", "--tcp-host", "--relay " + prefs.DefaultRelay, "--ssh-host probe.tunn", "-i /tmp/id_ed25519"} {
			if !strings.Contains(joined, want) {
				t.Errorf("auto args = %q, missing %q", joined, want)
			}
		}
		checkNoControlMaster(t, args)
	})

	t.Run("always mode uses direct :443 without --tcp-host", func(t *testing.T) {
		t.Setenv("TUNN_SSH_443", "always")
		bin, args := buildExposeListSSHArgs(ctx, "tunn.sh", nil)
		if bin != "ssh" {
			t.Fatalf("bin = %q, want ssh", bin)
		}
		joined := strings.Join(args, " ")
		for _, want := range []string{"-o ConnectTimeout=5", "_ssh443", "--relay tunn.sh", "--ssh-host probe.tunn", "expose@tunn.sh ls --json"} {
			if !strings.Contains(joined, want) {
				t.Errorf("always args = %q, missing %q", joined, want)
			}
		}
		for _, ban := range []string{"--tcp-host", "ProxyCommand=none"} {
			if strings.Contains(joined, ban) {
				t.Errorf("always args = %q, unexpectedly contains %q", joined, ban)
			}
		}
		checkNoControlMaster(t, args)
	})

	t.Run("off mode disables ProxyCommand", func(t *testing.T) {
		t.Setenv("TUNN_SSH_443", "off")
		_, args := buildExposeListSSHArgs(ctx, "tunn.sh", sshCmd)
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "-o ProxyCommand=none") {
			t.Errorf("off args = %q, missing -o ProxyCommand=none", joined)
		}
		if strings.Contains(joined, "_ssh443") {
			t.Errorf("off args = %q, unexpectedly contains _ssh443", joined)
		}
		checkNoControlMaster(t, args)
	})
}

func TestDefaultFetchRoomExposesSSH443Policies(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ssh")
	}

	dir := t.TempDir()
	argLog := filepath.Join(dir, "argv.log")
	fakeSSH := filepath.Join(dir, "fake-ssh.sh")
	// Simulates a port-22-blocked network: fails if ProxyCommand=none is passed
	// for tunn.sh, and succeeds when _ssh443 ProxyCommand is active (or when
	// hitting a non-22 relay port).
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %s
for a in "$@"; do
  if [ "$a" = "-G" ]; then
    printf 'identityfile /data/host_ed25519\nidentitiesonly yes\nidentityagent none\n'
    exit 0
  fi
done
case "$*" in
  *_ssh443*|*"-p 2222"*)
    printf '{"room":"amber-otter","domain":"expose.example.com","routes":[{"name":"web","url":"https://web.expose.example.com","owner":"workstation-a"}]}\n'
    exit 0
    ;;
  *)
    printf 'ssh: connect to host tunn.sh port 22: Connection timed out\n' >&2
    exit 255
    ;;
esac
`, argLog)
	if err := os.WriteFile(fakeSSH, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TUNN_SSH", fakeSSH)
	t.Setenv("TUNN_SSH_443_URL", "")

	cases := []struct {
		name       string
		mode       string
		prefs443   bool
		relay      string
		wantErr    string
		wantSubstr []string
		banSubstr  []string
	}{
		{
			name:  "auto mode succeeds in single ssh invocation when port 22 is unreachable",
			mode:  "auto",
			relay: "tunn.sh",
			wantSubstr: []string{
				"-i /data/host_ed25519",
				"-o ConnectTimeout=5",
				"-o ProxyCommand=",
				"_ssh443",
				"--tcp-host",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
				"expose@tunn.sh ls --json",
			},
			banSubstr: []string{"ProxyCommand=none", "ControlMaster", "ControlPath", "ControlPersist"},
		},
		{
			name:  "always mode via env uses direct :443 in single ssh invocation",
			mode:  "always",
			relay: "tunn.sh",
			wantSubstr: []string{
				"-o ProxyCommand=",
				"_ssh443",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
				"expose@tunn.sh ls --json",
			},
			banSubstr: []string{"--tcp-host", "ProxyCommand=none", "ControlMaster", "ControlPath", "ControlPersist"},
		},
		{
			name:     "always mode via prefs.json uses direct :443 in single ssh invocation",
			mode:     "",
			prefs443: true,
			relay:    "tunn.sh",
			wantSubstr: []string{
				"-o ProxyCommand=",
				"_ssh443",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
				"expose@tunn.sh ls --json",
			},
			banSubstr: []string{"--tcp-host", "ProxyCommand=none", "ControlMaster", "ControlPath", "ControlPersist"},
		},
		{
			name:       "off mode fails directly without :443 fallback when port 22 is unreachable",
			mode:       "off",
			relay:      "tunn.sh",
			wantErr:    "Connection timed out",
			wantSubstr: []string{"-o ProxyCommand=none", "expose@tunn.sh ls --json"},
			banSubstr:  []string{"_ssh443", "ControlMaster", "ControlPath", "ControlPersist"},
		},
		{
			name:       "non-22 relay uses ProxyCommand=none and -p 2222",
			mode:       "auto",
			relay:      "relay.example:2222",
			wantSubstr: []string{"-o ProxyCommand=none", "-p 2222", "expose@relay.example ls --json"},
			banSubstr:  []string{"_ssh443", "ControlMaster", "ControlPath", "ControlPersist"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(argLog)
			dataDir := t.TempDir()
			t.Setenv("TUNN_DATA", dataDir)
			t.Setenv("TUNN_SSH_443", tc.mode)
			if tc.prefs443 {
				p := prefs.Default()
				p.SSH443 = true
				if err := prefs.Save(dataDir, p); err != nil {
					t.Fatal(err)
				}
			}

			routes, err := defaultFetchRoomExposes(context.Background(), tc.relay)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("defaultFetchRoomExposes err = %v, want substring %q", err, tc.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("defaultFetchRoomExposes: %v", err)
				}
				if len(routes) != 1 || routes[0].Name != "web" {
					t.Fatalf("routes = %+v, want [web]", routes)
				}
			}

			rawLog, err := os.ReadFile(argLog)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
			// Exactly 2 invocations: ssh -G probe.tunn + single ssh expose@<host> ls --json.
			if len(lines) != 2 {
				t.Fatalf("expected 2 ssh invocations (-G + single expose ls), got %d:\n%s", len(lines), string(rawLog))
			}
			if !strings.Contains(lines[0], "-G probe.tunn") {
				t.Errorf("first invocation = %q, want -G probe.tunn", lines[0])
			}
			listLine := lines[1]
			for _, want := range tc.wantSubstr {
				if !strings.Contains(listLine, want) {
					t.Errorf("expose ls invocation = %q, missing %q", listLine, want)
				}
			}
			for _, ban := range tc.banSubstr {
				if strings.Contains(listLine, ban) {
					t.Errorf("expose ls invocation = %q, unexpectedly contains %q", listLine, ban)
				}
			}
		})
	}
}

func TestStoppedExposeStatuses(t *testing.T) {
	t.Parallel()

	if got := stoppedExposeStatuses(nil); got != nil {
		t.Fatalf("stoppedExposeStatuses(nil) = %#v, want nil", got)
	}
	if got := stoppedExposeStatuses([]prefs.ExposeRule{}); got != nil {
		t.Fatalf("stoppedExposeStatuses(empty) = %#v, want nil", got)
	}
	raw, err := json.Marshal(statusReport{Expose: stoppedExposeStatuses(nil)})
	if err != nil {
		t.Fatalf("marshal statusReport: %v", err)
	}
	if strings.Contains(string(raw), `"expose"`) {
		t.Fatalf("empty statusReport should omit expose field, got %s", raw)
	}

	got := stoppedExposeStatuses([]prefs.ExposeRule{
		{Name: "web", Target: "127.0.0.1:3000", PreserveHost: true, Auth: "alice:secret"},
	})
	if len(got) != 1 || got[0].Name != "web" || got[0].Target != "127.0.0.1:3000" ||
		got[0].State != exposeStateStopped || !got[0].PreserveHost || !got[0].HasAuth {
		t.Fatalf("stoppedExposeStatuses = %+v", got)
	}
}

func TestExposeSupervisorConcurrentUpsertNoWorkerLeak(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var procs []*fakeExposeProc
	sup := newTestExposeSupervisor(t, exposeSupervisorConfig{
		StopWait: 2 * time.Second,
		Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
			p := newFakeExposeProc()
			mu.Lock()
			procs = append(procs, p)
			mu.Unlock()
			go func() {
				<-ctx.Done()
				// Small delay widens the stopWorkers window for concurrent Upserts.
				time.Sleep(5 * time.Millisecond)
				p.finish(ctx.Err())
			}()
			return p, nil
		},
	})

	const callers = 6
	start := make(chan struct{})
	var wg sync.WaitGroup
	workers := make([]*exposeWorker, callers)
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			workers[idx] = sup.Upsert(prefs.ExposeRule{
				Name:   "web",
				Target: fmt.Sprintf("127.0.0.1:%d", 3000+idx),
			})
		}(i)
	}
	close(start)
	wg.Wait()

	if got := sup.Count(); got != 1 {
		t.Fatalf("sup.Count() = %d, want 1", got)
	}
	// Every worker other than the single surviving current worker must terminate.
	survivors := 0
	for _, w := range workers {
		if w == nil {
			t.Fatal("Upsert returned nil worker")
		}
		if sup.isCurrentWorker("web", w) {
			survivors++
			continue
		}
		select {
		case <-w.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("replaced worker for target %s leaked (never stopped)", w.rule.Target)
		}
	}
	if survivors != 1 {
		t.Fatalf("surviving workers = %d, want 1", survivors)
	}

	sup.StopAll()
	mu.Lock()
	allProcs := append([]*fakeExposeProc(nil), procs...)
	mu.Unlock()
	for i, proc := range allProcs {
		select {
		case <-proc.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("process %d did not exit after StopAll", i)
		}
	}
}

func TestWriteExposeAddSummaryNoticeAndStop(t *testing.T) {
	t.Parallel()

	t.Run("connected_without_auth", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := writeExposeAddSummary(exposeStatus{
			Name:   "web",
			URL:    "https://web-room.expose.example.com",
			Target: "127.0.0.1:3000",
			State:  exposeStateConnected,
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("code = %d, want 0", code)
		}
		want := "✔ tunn expose\n" +
			"  name:    web\n" +
			"  url:     https://web-room.expose.example.com\n" +
			"  target:  127.0.0.1:3000\n" +
			"  state:   connected\n" +
			"  notice:  public HTTPS (edge terminates TLS, no auth — pass --auth user:pass to protect)\n" +
			"  stop:    tunn expose rm web\n"
		if stdout.String() != want {
			t.Fatalf("stdout =\n%s\nwant:\n%s", stdout.String(), want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
	})

	t.Run("connected_with_auth", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := writeExposeAddSummary(exposeStatus{
			Name:         "api",
			URL:          "https://api-room.expose.example.com",
			Target:       "127.0.0.1:8080",
			PreserveHost: true,
			HasAuth:      true,
			State:        exposeStateConnected,
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("code = %d, want 0", code)
		}
		want := "✔ tunn expose\n" +
			"  name:    api\n" +
			"  url:     https://api-room.expose.example.com\n" +
			"  target:  127.0.0.1:8080\n" +
			"  options: preserve-host, basic-auth\n" +
			"  state:   connected\n" +
			"  notice:  public HTTPS (edge terminates TLS, protected by basic-auth)\n" +
			"  stop:    tunn expose rm api\n"
		if stdout.String() != want {
			t.Fatalf("stdout =\n%s\nwant:\n%s", stdout.String(), want)
		}
	})

	t.Run("connecting_state_omits_notice_and_stop", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := writeExposeAddSummary(exposeStatus{
			Name:   "web",
			Target: "127.0.0.1:3000",
			State:  exposeStateStarting,
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("code = %d, want 0", code)
		}
		if strings.Contains(stdout.String(), "notice:") || strings.Contains(stdout.String(), "stop:") {
			t.Fatalf("non-connected summary should omit notice/stop:\n%s", stdout.String())
		}
	})
}
