package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/ssh443/sshresolve"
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

func TestBuildExposeExecCmdAndRedaction(t *testing.T) {
	t.Parallel()

	if got := buildExposeExecCmd(prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"}); got != "" {
		t.Fatalf("bare rule exec cmd = %q, want empty (triggers ssh shell)", got)
	}

	rule := prefs.ExposeRule{
		Name:         "api",
		Target:       "127.0.0.1:8080",
		PreserveHost: true,
		Auth:         "alice:super-secret-pass",
	}
	if got, want := buildExposeExecCmd(rule), "-- --preserve-host --auth alice:super-secret-pass"; got != want {
		t.Fatalf("buildExposeExecCmd = %q, want %q", got, want)
	}

	redactedLine := redactExposeText("cmd --auth alice:super-secret-pass err=super-secret-pass", rule.Auth)
	if strings.Contains(redactedLine, "super-secret-pass") {
		t.Fatalf("redactExposeText leaked password: %s", redactedLine)
	}

	spaceRule := prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000", Auth: "alice:pass word"}
	spaceCmd := buildExposeExecCmd(spaceRule)
	if !strings.Contains(spaceCmd, "'alice:pass word'") {
		t.Fatalf("expected POSIX-quoted auth arg, got %q", spaceCmd)
	}
	if strings.Contains(redactExposeText(spaceCmd, spaceRule.Auth), "pass word") {
		t.Fatalf("redactExposeText leaked quoted auth password")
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

func TestExposeSupervisorModePropagationAndErrorClassification(t *testing.T) {
	t.Parallel()

	t.Run("ssh443 policy propagates mode into exposeRunSpec", func(t *testing.T) {
		t.Parallel()
		var gotSpec atomic.Value

		sup := newTestExposeSupervisor(t, exposeSupervisorConfig{
			SSH443Policy: func(string) string { return "always" },
			Start: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
				gotSpec.Store(spec)
				p := newFakeExposeProc()
				go func() {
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
			t.Fatalf("WaitInitial = (%+v, %v), want connected", st, ok)
		}
		spec, _ := gotSpec.Load().(exposeRunSpec)
		if spec.Mode != "always" {
			t.Fatalf("spec.Mode = %q, want always", spec.Mode)
		}
	})

	t.Run("non-retryable server error surfaces immediately", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32

		sup := newTestExposeSupervisor(t, exposeSupervisorConfig{
			SSH443Policy:   func(string) string { return "auto" },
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
			t.Fatalf("attempts = %d, want 1", attempts.Load())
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

type testExposeSSHBehavior struct {
	rejectForward    bool
	diagStderr       string
	bannerURL        string
	onServerConn     func(ssc *ssh.ServerConn)
	beforeShellReply func(ssc *ssh.ServerConn)
}

type testExposeSSHObserved struct {
	user          atomic.Value
	bindAddr      atomic.Value
	bindPort      atomic.Uint32
	sessionReq    atomic.Value
	execCmd       atomic.Value
	cancelForward atomic.Bool
	connClosed    chan struct{}
}

func startTestExposeSSHServer(t *testing.T, beh testExposeSSHBehavior) (addr string, signer ssh.Signer, obs *testExposeSSHObserved) {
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
	signer, err = ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}

	obs = &testExposeSSHObserved{connClosed: make(chan struct{})}
	var closeOnce sync.Once

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			obs.user.Store(c.User())
			if string(key.Marshal()) == string(signer.PublicKey().Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized")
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
				defer closeOnce.Do(func() { close(obs.connClosed) })
				ssc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer ssc.Close()
				go func() {
					for req := range reqs {
						switch req.Type {
						case "tcpip-forward":
							var payload tcpipForwardRequest
							_ = ssh.Unmarshal(req.Payload, &payload)
							obs.bindAddr.Store(payload.BindAddr)
							obs.bindPort.Store(payload.BindPort)
							if beh.rejectForward {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
							} else if req.WantReply {
								_ = req.Reply(true, ssh.Marshal(&struct{ Port uint32 }{Port: 80}))
							}
						case "cancel-tcpip-forward":
							obs.cancelForward.Store(true)
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
						default:
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
						}
					}
				}()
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
							switch req.Type {
							case "shell":
								obs.sessionReq.Store("shell")
								if beh.beforeShellReply != nil {
									beh.beforeShellReply(ssc)
								}
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
							case "exec":
								var payload struct{ Command string }
								_ = ssh.Unmarshal(req.Payload, &payload)
								obs.sessionReq.Store("exec")
								obs.execCmd.Store(payload.Command)
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
							default:
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							if beh.rejectForward {
								if beh.diagStderr != "" {
									_, _ = io.WriteString(ch.Stderr(), beh.diagStderr)
								}
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&struct{ Status uint32 }{Status: 1}))
								return
							}
							if beh.bannerURL != "" {
								_, _ = io.WriteString(ch, "tunn.sh expose active:\n  "+beh.bannerURL+"\n")
							}
							if beh.onServerConn != nil {
								go beh.onServerConn(ssc)
							}
							// Block until the client closes the SSH connection.
							_ = ssc.Wait()
							return
						}
					}()
				}
			}(c)
		}
	}()
	return ln.Addr().String(), signer, obs
}

func TestStartSSHExposeProcessInProcess(t *testing.T) {
	t.Parallel()

	t.Run("auth_exec_forwarded_tcpip_and_destination_validation", func(t *testing.T) {
		t.Parallel()

		// Local echo backend to receive forwarded-tcpip traffic.
		var backendHits atomic.Int32
		backendLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = backendLn.Close() })
		go func() {
			for {
				c, err := backendLn.Accept()
				if err != nil {
					return
				}
				backendHits.Add(1)
				go func(conn net.Conn) {
					defer conn.Close()
					_, _ = io.Copy(conn, conn)
				}(c)
			}
		}()

		fwdResultCh := make(chan error, 1)
		addr, signer, obs := startTestExposeSSHServer(t, testExposeSSHBehavior{
			bannerURL: "https://api-room.expose.example.com",
			onServerConn: func(ssc *ssh.ServerConn) {
				// 1. Mismatched DestAddr must be rejected without dialing backend.
				badPayload := ssh.Marshal(&forwardedTCPIPData{
					DestAddr: "wrong-name", DestPort: 80, OriginAddr: "127.0.0.1", OriginPort: 12345,
				})
				if ch, _, err := ssc.OpenChannel("forwarded-tcpip", badPayload); err == nil {
					_ = ch.Close()
					fwdResultCh <- errors.New("mismatched DestAddr was accepted")
					return
				}
				// 2. Mismatched DestPort must also be rejected.
				badPortPayload := ssh.Marshal(&forwardedTCPIPData{
					DestAddr: "api", DestPort: 443, OriginAddr: "127.0.0.1", OriginPort: 12346,
				})
				if ch, _, err := ssc.OpenChannel("forwarded-tcpip", badPortPayload); err == nil {
					_ = ch.Close()
					fwdResultCh <- errors.New("mismatched DestPort was accepted")
					return
				}
				if backendHits.Load() != 0 {
					fwdResultCh <- fmt.Errorf("backend dialed %d times on rejected channels", backendHits.Load())
					return
				}
				// 3. Matching DestAddr/DestPort splices bidirectionally.
				okPayload := ssh.Marshal(&forwardedTCPIPData{
					DestAddr: "api", DestPort: 80, OriginAddr: "127.0.0.1", OriginPort: 12347,
				})
				ch, reqs, err := ssc.OpenChannel("forwarded-tcpip", okPayload)
				if err != nil {
					fwdResultCh <- fmt.Errorf("valid forwarded-tcpip rejected: %w", err)
					return
				}
				go ssh.DiscardRequests(reqs)
				defer ch.Close()
				if _, err := io.WriteString(ch, "ping-expose"); err != nil {
					fwdResultCh <- err
					return
				}
				_ = ch.CloseWrite()
				echoed, err := io.ReadAll(ch)
				if err != nil {
					fwdResultCh <- err
					return
				}
				if string(echoed) != "ping-expose" {
					fwdResultCh <- fmt.Errorf("echoed = %q, want ping-expose", string(echoed))
					return
				}
				fwdResultCh <- nil
			},
		})

		dataDir := t.TempDir()
		var gotOpts sshresolve.RelayDialOptions
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		proc, err := startSSHExposeProcessWithDial(ctx, exposeRunSpec{
			Rule: prefs.ExposeRule{
				Name:         "api",
				Target:       backendLn.Addr().String(),
				PreserveHost: true,
				Auth:         "dev:s3cr3t pass",
			},
			Relay:   addr,
			DataDir: dataDir,
			Mode:    "off",
		}, func(dctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
			gotOpts = opts
			opts.Signers = []ssh.Signer{signer}
			opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
			opts.UserHome = func() (string, error) { return dataDir, nil }
			return sshresolve.DialRelaySSH(dctx, opts)
		})
		if err != nil {
			t.Fatalf("startSSHExposeProcessWithDial: %v", err)
		}

		drainDone := make(chan struct{})
		var outBuf bytes.Buffer
		go func() {
			defer close(drainDone)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); _, _ = io.Copy(&outBuf, proc.Stdout()) }()
			go func() { defer wg.Done(); _, _ = io.Copy(io.Discard, proc.Stderr()) }()
			wg.Wait()
		}()

		select {
		case ferr := <-fwdResultCh:
			if ferr != nil {
				t.Fatalf("forwarded-tcpip check failed: %v", ferr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for forwarded-tcpip round-trip")
		}

		if gotOpts.User != "expose" {
			t.Errorf("User = %q, want expose", gotOpts.User)
		}
		if gotOpts.ConfigHost != sshresolve.DefaultTargetProbeHost {
			t.Errorf("ConfigHost = %q, want %q", gotOpts.ConfigHost, sshresolve.DefaultTargetProbeHost)
		}
		if gotOpts.KeepAliveInterval != 15*time.Second || gotOpts.KeepAliveMaxMisses != 3 {
			t.Errorf("keepalive = (%v, %d), want (15s, 3)", gotOpts.KeepAliveInterval, gotOpts.KeepAliveMaxMisses)
		}
		if req, _ := obs.sessionReq.Load().(string); req != "exec" {
			t.Errorf("session req = %q, want exec", req)
		}
		if cmd, _ := obs.execCmd.Load().(string); cmd != "-- --preserve-host --auth 'dev:s3cr3t pass'" {
			t.Errorf("exec cmd = %q, want quoted --auth", cmd)
		}
		if ba, _ := obs.bindAddr.Load().(string); ba != "api" || obs.bindPort.Load() != 80 {
			t.Errorf("tcpip-forward = (%q, %d), want (api, 80)", ba, obs.bindPort.Load())
		}

		cancel()
		_ = proc.Wait()
		<-drainDone
		select {
		case <-obs.connClosed:
		case <-time.After(3 * time.Second):
			t.Fatal("server SSH conn did not close on cancel")
		}
		if !obs.cancelForward.Load() {
			t.Error("expected cancel-tcpip-forward on teardown")
		}
	})

	t.Run("bare_rule_uses_shell_and_silent_forward_reject_classifies_conflict", func(t *testing.T) {
		t.Parallel()

		addr, signer, obs := startTestExposeSSHServer(t, testExposeSSHBehavior{
			rejectForward: true,
		})
		dataDir := t.TempDir()
		proc, err := startSSHExposeProcessWithDial(context.Background(), exposeRunSpec{
			Rule:    prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"},
			Relay:   addr,
			DataDir: dataDir,
			Mode:    "off",
		}, func(dctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
			opts.Signers = []ssh.Signer{signer}
			opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
			opts.UserHome = func() (string, error) { return dataDir, nil }
			return sshresolve.DialRelaySSH(dctx, opts)
		})
		if err != nil {
			t.Fatalf("startSSHExposeProcessWithDial: %v", err)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = io.Copy(io.Discard, proc.Stdout()) }()
		go func() { defer wg.Done(); _, _ = io.Copy(io.Discard, proc.Stderr()) }()
		wg.Wait()
		waitErr := proc.Wait()

		if req, _ := obs.sessionReq.Load().(string); req != "shell" {
			t.Errorf("bare rule session req = %q, want shell", req)
		}
		if !errors.Is(waitErr, errExposeForwardRejected) {
			t.Fatalf("waitErr = %v, want errExposeForwardRejected", waitErr)
		}
		code, _, _, nonRetry := classifyExposeError(nil, waitErr, "")
		if code != exposeErrConflict || !nonRetry {
			t.Fatalf("classifyExposeError = (%q, nonRetry=%v), want (conflict, true)", code, nonRetry)
		}
	})

	t.Run("cancel_during_shell_setup_sends_cancel_tcpip_forward", func(t *testing.T) {
		t.Parallel()

		shellEntered := make(chan struct{})
		var shellOnce sync.Once
		addr, signer, obs := startTestExposeSSHServer(t, testExposeSSHBehavior{
			beforeShellReply: func(ssc *ssh.ServerConn) {
				shellOnce.Do(func() { close(shellEntered) })
				_ = ssc.Wait()
			},
		})
		dataDir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		startDone := make(chan error, 1)
		go func() {
			_, err := startSSHExposeProcessWithDial(ctx, exposeRunSpec{
				Rule:    prefs.ExposeRule{Name: "web", Target: "127.0.0.1:3000"},
				Relay:   addr,
				DataDir: dataDir,
				Mode:    "off",
			}, func(dctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				opts.Signers = []ssh.Signer{signer}
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
				opts.UserHome = func() (string, error) { return dataDir, nil }
				return sshresolve.DialRelaySSH(dctx, opts)
			})
			startDone <- err
		}()

		select {
		case <-shellEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for shell request on server")
		}

		cancel()

		select {
		case err := <-startDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("startSSHExposeProcessWithDial err = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("startSSHExposeProcessWithDial hung after cancel during shell setup")
		}
		select {
		case <-obs.connClosed:
		case <-time.After(3 * time.Second):
			t.Fatal("server SSH conn did not close on cancel")
		}
		if !obs.cancelForward.Load() {
			t.Fatal("expected cancel-tcpip-forward when canceled during shell setup")
		}
	})
}

func TestFetchRoomExposesInProcess(t *testing.T) {
	t.Parallel()

	if exposeRoomListTimeout < 5*time.Second {
		t.Fatalf("exposeRoomListTimeout = %v, want >= 5s", exposeRoomListTimeout)
	}

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		var gotCmd atomic.Value
		addr, signer, gotUser := startTestRoomInfoSSHServer(t, func(cmd string, stdout, _ io.Writer) int {
			gotCmd.Store(cmd)
			_, _ = io.WriteString(stdout, `{"room":"amber-otter","domain":"expose.example.com","routes":[{"name":"web","url":"https://web.expose.example.com","owner":"workstation-a"}]}`+"\n")
			return 0
		})
		dataDir := t.TempDir()
		var gotOpts sshresolve.RelayDialOptions
		routes, err := fetchRoomExposesWithDial(
			context.Background(),
			addr,
			dataDir,
			nil,
			func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				gotOpts = opts
				opts.Signers = []ssh.Signer{signer}
				opts.Mode = "off"
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
				opts.UserHome = func() (string, error) { return dataDir, nil }
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		)
		if err != nil {
			t.Fatalf("fetchRoomExposesWithDial: %v", err)
		}
		if len(routes) != 1 || routes[0].Name != "web" || routes[0].Owner != "workstation-a" {
			t.Fatalf("routes = %+v, want [web/workstation-a]", routes)
		}
		if gotOpts.User != "expose" || gotOpts.ConfigHost != sshresolve.DefaultTargetProbeHost {
			t.Errorf("opts = (user=%q configHost=%q), want (expose, %q)", gotOpts.User, gotOpts.ConfigHost, sshresolve.DefaultTargetProbeHost)
		}
		if u, _ := gotUser.Load().(string); u != "expose" {
			t.Errorf("server saw user %q, want expose", u)
		}
		if cmd, _ := gotCmd.Load().(string); cmd != "ls --json" {
			t.Errorf("server saw cmd %q, want ls --json", cmd)
		}
	})

	t.Run("remote_stderr_first_line", func(t *testing.T) {
		t.Parallel()
		addr, signer, _ := startTestRoomInfoSSHServer(t, func(_ string, _, stderr io.Writer) int {
			_, _ = io.WriteString(stderr, "tunn.sh: public expose is disabled\nsecond line\n")
			return 1
		})
		dataDir := t.TempDir()
		_, err := fetchRoomExposesWithDial(
			context.Background(),
			addr,
			dataDir,
			nil,
			func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				opts.Signers = []ssh.Signer{signer}
				opts.Mode = "off"
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
				opts.UserHome = func() (string, error) { return dataDir, nil }
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		)
		if err == nil || err.Error() != "tunn.sh: public expose is disabled" {
			t.Fatalf("err = %v, want first stderr line", err)
		}
	})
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
