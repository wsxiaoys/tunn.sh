package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
)

const (
	usageExpose     = "tunn expose [-f] <port|host:port> [--name <name>] [--preserve-host] [--auth user:pass] [--relay <host[:port]>]"
	usageExposeList = "tunn expose ls [--json]"
	usageExposeRm   = "tunn expose rm [<name>] [--all]"
)

// Test seams for cmd/tunn expose CLI tests.
var (
	exposeInitialWait         = 5 * time.Second
	exposeForegroundStart     exposeStarter
	exposeForegroundSignalCtx = func() (context.Context, context.CancelFunc) {
		return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	}
)

func runExpose(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		writeExposeUsage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		writeExposeUsage(stderr)
		return 0
	case "ls", "list":
		return runExposeList(args[1:], stdout, stderr)
	case "rm", "remove":
		return runExposeRemove(args[1:], stdout, stderr)
	default:
		return runExposeAdd(args, stdout, stderr)
	}
}

func writeExposeUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  "+usageExpose)
	fmt.Fprintln(w, "  "+usageExposeList)
	fmt.Fprintln(w, "  "+usageExposeRm)
}

func runExposeAdd(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("expose", usageExpose, stderr)
	var foreground bool
	fs.BoolVar(&foreground, "f", false, "run in the foreground without persisting to prefs or the daemon")
	fs.BoolVar(&foreground, "foreground", false, "run in the foreground without persisting to prefs or the daemon")
	name := fs.String("name", "", "optional route name (<name>-<room-id>.<domain>; empty = default room URL)")
	preserveHost := fs.Bool("preserve-host", false, "forward the public Host header instead of localhost")
	auth := fs.String("auth", "", "require HTTP Basic Auth (user:pass)")
	relay := fs.String("relay", "", "tunn.sh relay address (host or host:port)")

	permuted := permuteArgs(args, map[string]bool{
		"name":  true,
		"auth":  true,
		"relay": true,
	})
	if code := parseFlags(fs, permuted); code >= 0 {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: "+usageExpose)
		return exitUsage
	}

	relaySet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "relay" {
			relaySet = true
		}
	})

	rule, err := prefs.NormalizeExposeRule(prefs.ExposeRule{
		Name:         *name,
		Target:       fs.Arg(0),
		PreserveHost: *preserveHost,
		Auth:         *auth,
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: expose:", err)
		return exitUsage
	}

	dataDir := env.DataDir()
	p, _ := prefs.Load(dataDir)
	effRelay := strings.TrimSpace(*relay)
	if !relaySet || effRelay == "" {
		effRelay = p.EffectiveRelay()
	}

	if foreground {
		return runExposeForeground(rule, effRelay, stdout, stderr)
	}

	dc := newDaemonClient(daemonSockPath())
	if dc.probe() {
		if relaySet {
			if _, err := prefs.Update(dataDir, func(cur *prefs.Prefs) error {
				cur.Relay = effRelay
				return nil
			}); err != nil {
				fmt.Fprintln(stderr, "tunn.sh: expose: prefs:", err)
				return exitErr
			}
		}
	} else {
		// Persist the rule before booting a fresh unified daemon so daemon boot
		// sees len(p.Expose) > 0 and does NOT force-enable Node mode.
		updated, err := prefs.Update(dataDir, func(cur *prefs.Prefs) error {
			next, _, uerr := prefs.UpsertExposeRule(cur.Expose, rule)
			if uerr != nil {
				return uerr
			}
			cur.Expose = next
			if relaySet {
				cur.Relay = effRelay
			}
			return nil
		})
		if err != nil {
			fmt.Fprintln(stderr, "tunn.sh: expose: prefs:", err)
			return exitErr
		}
		p = updated

		cfg := nodeConfig(effRelay, p.Node.Shell, !p.Node.PeerRelay, !p.Node.MDNS, p.Node.DirectPort)
		bin := resolveDaemonBinary(cfg.CacheDir, appDeps.GOOS)
		if _, _, err := ensureDaemon(cfg, bin); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: expose:", err)
			return exitErr
		}
		if err := waitDaemonSockReady(dc, upReadyTimeout); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: expose:", err)
			return exitErr
		}
	}

	st, err := dc.exposeAdd(context.Background(), exposeAddReq{
		Name:         rule.Name,
		Target:       rule.Target,
		PreserveHost: rule.PreserveHost,
		Auth:         rule.Auth,
		WaitMs:       int(exposeInitialWait / time.Millisecond),
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: expose:", err)
		return exitErr
	}

	return writeExposeAddSummary(st, stdout, stderr)
}

func runExposeForeground(rule prefs.ExposeRule, relay string, stdout, stderr io.Writer) int {
	ctx, stop := exposeForegroundSignalCtx()
	defer stop()

	sup := newExposeSupervisor(ctx, exposeSupervisorConfig{
		Relay:         func() string { return relay },
		DataDir:       env.DataDir,
		Log:           io.Discard,
		Foreground:    true,
		ForegroundOut: stdout,
		ForegroundErr: stderr,
		Start:         exposeForegroundStart,
	})
	defer sup.StopAll()

	w := sup.Upsert(rule)
	if w == nil {
		fmt.Fprintln(stderr, "tunn.sh: expose: failed to start worker")
		return exitErr
	}

	select {
	case <-w.done:
		st := w.snapshot()
		if ctx.Err() == nil && st.State == exposeStateError {
			return exitErr
		}
		return 0
	case <-ctx.Done():
		sup.StopAll()
		return 0
	}
}

func waitDaemonSockReady(dc *daemonClient, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if dc.probe() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon control socket %s did not become ready", dc.sockPath)
		}
		time.Sleep(upReadyPoll)
	}
}

func writeExposeAddSummary(st exposeStatus, stdout, stderr io.Writer) int {
	label := st.Name
	if label == "" {
		label = "default"
	}
	var opts []string
	if st.PreserveHost {
		opts = append(opts, "preserve-host")
	}
	if st.HasAuth {
		opts = append(opts, "basic-auth")
	}

	switch {
	case st.State == exposeStateConnected && st.URL != "":
		fmt.Fprintln(stdout, "✔ tunn expose")
		if st.Name != "" {
			fmt.Fprintf(stdout, "  name:    %s\n", st.Name)
		}
		fmt.Fprintf(stdout, "  url:     %s\n", st.URL)
		fmt.Fprintf(stdout, "  target:  %s\n", st.Target)
		if len(opts) > 0 {
			fmt.Fprintf(stdout, "  options: %s\n", strings.Join(opts, ", "))
		}
		fmt.Fprintf(stdout, "  state:   %s\n", st.State)
		return 0
	case st.State == exposeStateError:
		fmt.Fprintf(stderr, "tunn.sh: expose (%s -> %s): %s\n", label, st.Target, st.LastError)
		fmt.Fprintln(stderr, "  hint: run `tunn expose ls` or `tunn logs --expose` for details")
		return exitErr
	default:
		fmt.Fprintf(stdout, "tunn expose (%s)\n", st.State)
		if st.Name != "" {
			fmt.Fprintf(stdout, "  name:    %s\n", st.Name)
		}
		fmt.Fprintf(stdout, "  target:  %s\n", st.Target)
		if len(opts) > 0 {
			fmt.Fprintf(stdout, "  options: %s\n", strings.Join(opts, ", "))
		}
		if st.LastError != "" {
			fmt.Fprintf(stdout, "  error:   %s\n", st.LastError)
		}
		fmt.Fprintln(stdout, "  hint:    run `tunn expose ls` or `tunn logs --expose` to check status")
		return 0
	}
}

func runExposeList(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("expose ls", usageExposeList, stderr)
	jsonOut := fs.Bool("json", false, "print expose routes as JSON")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageExposeList)
		return exitUsage
	}

	var resp exposeListResp
	dc := newDaemonClient(daemonSockPath())
	if dc.probe() {
		var err error
		resp, err = dc.exposeList(context.Background())
		if err != nil {
			fmt.Fprintln(stderr, "tunn.sh: expose ls:", err)
			return exitErr
		}
	} else {
		p, _ := prefs.Load(env.DataDir())
		resp.Rules = make([]exposeStatus, 0, len(p.Expose))
		for _, r := range p.Expose {
			resp.Rules = append(resp.Rules, exposeStatus{
				Name:         r.Name,
				Target:       r.Target,
				State:        exposeStateStopped,
				PreserveHost: r.PreserveHost,
				HasAuth:      r.Auth != "",
			})
		}
	}
	if resp.Rules == nil {
		resp.Rules = []exposeStatus{}
	}

	if *jsonOut {
		if err := json.NewEncoder(stdout).Encode(resp); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: expose ls:", err)
			return exitErr
		}
		return 0
	}

	if len(resp.Rules) == 0 {
		fmt.Fprintln(stdout, "no expose routes configured")
		return 0
	}
	for _, r := range resp.Rules {
		name := r.Name
		if name == "" {
			name = "default"
		}
		urlCol := r.URL
		if urlCol == "" {
			urlCol = "-"
		}
		var extras []string
		if r.PreserveHost {
			extras = append(extras, "preserve-host")
		}
		if r.HasAuth {
			extras = append(extras, "basic-auth")
		}
		line := fmt.Sprintf("%-12s %-22s %-13s %s", name, r.Target, r.State, urlCol)
		if len(extras) > 0 {
			line += "  [" + strings.Join(extras, ", ") + "]"
		}
		if r.LastError != "" {
			line += "  (" + r.LastError + ")"
		}
		fmt.Fprintln(stdout, line)
	}
	return 0
}

func runExposeRemove(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("expose rm", usageExposeRm, stderr)
	all := fs.Bool("all", false, "remove all expose routes")
	permuted := permuteArgs(args, nil)
	if code := parseFlags(fs, permuted); code >= 0 {
		return code
	}
	if *all && fs.NArg() > 0 {
		fmt.Fprintln(stderr, "tunn.sh: expose rm: --all cannot be combined with a route name")
		return exitUsage
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "usage: "+usageExposeRm)
		return exitUsage
	}

	var name string
	if !*all && fs.NArg() == 1 {
		raw := strings.TrimSpace(fs.Arg(0))
		if !strings.EqualFold(raw, "default") {
			norm, err := prefs.NormalizeExposeName(raw)
			if err != nil {
				fmt.Fprintln(stderr, "tunn.sh: expose rm:", err)
				return exitUsage
			}
			name = norm
		} else {
			name = "default"
		}
	}

	dataDir := env.DataDir()
	dc := newDaemonClient(daemonSockPath())
	if dc.probe() {
		resp, err := dc.exposeRemove(context.Background(), exposeRemoveReq{
			Name: name,
			All:  *all,
		})
		if err != nil {
			fmt.Fprintln(stderr, "tunn.sh: expose rm:", err)
			return exitErr
		}
		if resp.Removed == 0 {
			if *all {
				fmt.Fprintln(stderr, "tunn.sh: expose: no routes configured")
			} else {
				label := name
				if label == "" {
					label = "default"
				}
				fmt.Fprintf(stderr, "tunn.sh: expose: route %q not found\n", label)
			}
		} else {
			if *all {
				fmt.Fprintf(stdout, "✔ removed %d expose route(s)\n", resp.Removed)
			} else {
				label := name
				if label == "" {
					label = "default"
				}
				fmt.Fprintf(stdout, "✔ removed expose route %s\n", label)
			}
		}

		if !resp.AnyActive {
			dc.shutdownAndWait(context.Background())
			actions, err := node.Disconnect(statusConfig())
			if err != nil {
				fmt.Fprintln(stderr, "tunn.sh: expose rm: stop daemon:", err)
				return exitErr
			}
			for _, a := range actions {
				fmt.Fprintln(stderr, "tunn.sh: "+a)
			}
			fmt.Fprintln(stderr, "tunn.sh: daemon stopped (no active subsystems)")
		}
		return 0
	}

	// Daemon is not running: update prefs.json directly.
	var removed int
	var remaining int
	var nodeEnabled, deviceEnabled bool
	_, err := prefs.Update(dataDir, func(p *prefs.Prefs) error {
		nodeEnabled = p.Node.Enabled
		deviceEnabled = p.Device.Enabled
		if *all {
			removed = len(p.Expose)
			p.Expose = nil
			remaining = 0
			return nil
		}
		target := name
		if target == "default" {
			foundLiteral := false
			for _, er := range p.Expose {
				if er.Name == "default" {
					foundLiteral = true
					break
				}
			}
			if !foundLiteral {
				target = ""
			}
		}
		var ok bool
		p.Expose, ok = prefs.RemoveExposeRule(p.Expose, target)
		if ok {
			removed = 1
		}
		remaining = len(p.Expose)
		return nil
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: expose rm: prefs:", err)
		return exitErr
	}

	if removed == 0 {
		if *all {
			fmt.Fprintln(stderr, "tunn.sh: expose: no routes configured")
		} else {
			label := name
			if label == "" {
				label = "default"
			}
			fmt.Fprintf(stderr, "tunn.sh: expose: route %q not found\n", label)
		}
	} else if *all {
		fmt.Fprintf(stdout, "✔ removed %d expose route(s)\n", removed)
	} else {
		label := name
		if label == "" {
			label = "default"
		}
		fmt.Fprintf(stdout, "✔ removed expose route %s\n", label)
	}

	if remaining == 0 && !nodeEnabled && !deviceEnabled {
		actions, err := node.Disconnect(statusConfig())
		if err != nil {
			fmt.Fprintln(stderr, "tunn.sh: expose rm: stop daemon:", err)
			return exitErr
		}
		for _, a := range actions {
			fmt.Fprintln(stderr, "tunn.sh: "+a)
		}
	}
	return 0
}

// permuteArgs reorders flags before positional arguments so users can write
// either `tunn expose 3000 --name web` or `tunn expose --name web 3000`.
// Stops reordering at `--`.
func permuteArgs(args []string, valueFlags map[string]bool) []string {
	var flagsOut, posOut []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posOut = append(posOut, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flagsOut = append(flagsOut, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && valueFlags[name] && i+1 < len(args) {
				i++
				flagsOut = append(flagsOut, args[i])
			}
			continue
		}
		posOut = append(posOut, a)
	}
	return append(flagsOut, posOut...)
}
