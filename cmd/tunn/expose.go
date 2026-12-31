package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
)

const (
	usageExpose     = "tunn expose [-f] <port|host:port> --name <name> [--preserve-host] [--auth user:pass] [--relay <host[:port]>]"
	usageExposeList = "tunn expose ls [--local] [--json]"
	usageExposeRm   = "tunn expose rm (<name> | --all)"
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
	name := fs.String("name", "", "required route name (<name>-<suffix>.<domain>; 1..54 chars of a-z, 0-9, -)")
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

	var preBoot bool
	var preBootPrev *prefs.ExposeRule
	for _, existing := range p.Expose {
		if strings.EqualFold(existing.Name, rule.Name) {
			cp := existing
			preBootPrev = &cp
			break
		}
	}

	ready, err := ensureDaemonReady(daemonReadyOpts{
		PreparePrefs: func(matched bool) error {
			if matched {
				if !relaySet {
					return nil
				}
				updated, err := prefs.Update(dataDir, func(cur *prefs.Prefs) error {
					cur.DaemonManaged = true
					cur.Relay = effRelay
					return nil
				})
				if err != nil {
					return fmt.Errorf("prefs: %w", err)
				}
				p = updated
				return nil
			}
			preBoot = true
			// Persist the rule before booting or restarting the unified daemon so
			// daemon boot sees len(p.Expose) > 0 and does NOT force-enable Node mode.
			updated, err := prefs.Update(dataDir, func(cur *prefs.Prefs) error {
				next, _, uerr := prefs.UpsertExposeRule(cur.Expose, rule)
				if uerr != nil {
					return uerr
				}
				cur.DaemonManaged = true
				cur.Expose = next
				if relaySet {
					cur.Relay = effRelay
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("prefs: %w", err)
			}
			p = updated
			return nil
		},
		Config: func() node.Config {
			return nodeConfig(effRelay, p.Node.Shell, !p.Node.PeerRelay, !p.Node.MDNS, p.Node.DirectPort)
		},
		WaitSock: true,
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: expose:", err)
		return exitErr
	}

	st, err := ready.Client.exposeAdd(context.Background(), exposeAddReq{
		Name:         rule.Name,
		Target:       rule.Target,
		PreserveHost: rule.PreserveHost,
		Auth:         rule.Auth,
		WaitMs:       int(appDeps.ExposeInitialWait / time.Millisecond),
		PreBoot:      preBoot,
		PreBootPrev:  preBootPrev,
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: expose:", err)
		return exitErr
	}

	if st.State == exposeStateError && isDeterministicExposeError(st.ErrorCode) && !ready.AlreadyRunning {
		curPrefs, _ := prefs.Load(dataDir)
		if !curPrefs.HasActiveSubsystems() {
			ready.Client.shutdownAndWait(context.Background())
			if _, derr := appDeps.effectiveDisconnectNode()(statusConfig()); derr != nil {
				fmt.Fprintf(stderr, "tunn.sh: warning: uninstall daemon service: %v\n", derr)
			}
		}
	}

	return writeExposeAddSummary(st, stdout, stderr)
}

func runExposeForeground(rule prefs.ExposeRule, relay string, stdout, stderr io.Writer) int {
	if appDeps.BindForegroundJob != nil {
		appDeps.BindForegroundJob()
	}
	sigCtxFn := appDeps.ExposeForegroundSignalCtx
	if sigCtxFn == nil {
		sigCtxFn = defaultExposeForegroundSignalCtx
	}
	ctx, stop := sigCtxFn()
	defer stop()

	sup := newExposeSupervisor(ctx, exposeSupervisorConfig{
		Relay:         func() string { return relay },
		DataDir:       env.DataDir,
		Log:           io.Discard,
		Foreground:    true,
		ForegroundOut: stdout,
		ForegroundErr: stderr,
		Start:         appDeps.ExposeForegroundStart,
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

func writeExposeAddSummary(st exposeStatus, stdout, stderr io.Writer) int {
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
		fmt.Fprintf(stdout, "  name:    %s\n", st.Name)
		fmt.Fprintf(stdout, "  url:     %s\n", st.URL)
		fmt.Fprintf(stdout, "  target:  %s\n", st.Target)
		if len(opts) > 0 {
			fmt.Fprintf(stdout, "  options: %s\n", strings.Join(opts, ", "))
		}
		fmt.Fprintf(stdout, "  state:   %s\n", st.State)
		if st.HasAuth {
			fmt.Fprintln(stdout, "  notice:  public HTTPS (edge terminates TLS, protected by basic-auth)")
		} else {
			fmt.Fprintln(stdout, "  notice:  public HTTPS (edge terminates TLS, no auth — pass --auth user:pass to protect)")
		}
		fmt.Fprintf(stdout, "  stop:    tunn expose rm %s\n", st.Name)
		return 0
	case st.State == exposeStateError:
		fmt.Fprintf(stderr, "tunn.sh: expose (%s -> %s): %s\n", st.Name, st.Target, st.LastError)
		if st.ErrorCode == exposeErrConflict {
			fmt.Fprintf(stderr, "  hint: run `tunn expose ls` to inspect active room routes, or `ssh expose@tunn.sh rm %s` to revoke\n", st.Name)
		} else {
			fmt.Fprintln(stderr, "  hint: run `tunn expose ls` or `tunn logs --expose` for details")
		}
		return exitErr
	default:
		fmt.Fprintf(stdout, "tunn expose (%s)\n", st.State)
		fmt.Fprintf(stdout, "  name:    %s\n", st.Name)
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
	localOnly := fs.Bool("local", false, "show only local routes without querying the room")
	jsonOut := fs.Bool("json", false, "print expose routes as JSON")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageExposeList)
		return exitUsage
	}

	p, _ := prefs.Load(env.DataDir())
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
		resp.Rules = stoppedExposeStatuses(p.Expose)
	}
	if resp.Rules == nil {
		resp.Rules = []exposeStatus{}
	}

	if !*localOnly {
		fetchFn := appDeps.FetchRoomExposes
		if fetchFn == nil {
			fetchFn = defaultFetchRoomExposes
		}
		roomRoutes, err := fetchFn(context.Background(), p.EffectiveRelay())
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: expose ls: room routes unavailable (%v); showing local routes only\n", err)
		} else if len(roomRoutes) > 0 {
			resp.RoomRoutes = roomRoutes
		}
	}

	if *jsonOut {
		if err := json.NewEncoder(stdout).Encode(resp); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: expose ls:", err)
			return exitErr
		}
		return 0
	}

	selfName := ""
	if appDeps.Daemon.LocalNodeName != nil {
		selfName = strings.TrimSpace(appDeps.Daemon.LocalNodeName())
	} else {
		selfName = strings.TrimSpace(defaultLocalNodeName())
	}
	roomByName := make(map[string]exposeRoomRoute, len(resp.RoomRoutes))
	for _, rr := range resp.RoomRoutes {
		roomByName[strings.ToLower(rr.Name)] = rr
	}

	type listRow struct {
		name   string
		node   string
		target string
		state  string
		url    string
		extras []string
		errMsg string
		local  bool
	}
	rows := make([]listRow, 0, len(resp.Rules)+len(resp.RoomRoutes))
	connectedLocal := make(map[string]bool, len(resp.Rules))

	for _, r := range resp.Rules {
		lowName := strings.ToLower(r.Name)
		nodeCol := "local"
		if selfName != "" {
			nodeCol = selfName + " (local)"
		} else if rr, ok := roomByName[lowName]; ok && r.State == exposeStateConnected && rr.Owner != "" {
			nodeCol = rr.Owner + " (local)"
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
		if r.State == exposeStateConnected {
			connectedLocal[lowName] = true
		}
		rows = append(rows, listRow{
			name:   r.Name,
			node:   nodeCol,
			target: r.Target,
			state:  r.State,
			url:    urlCol,
			extras: extras,
			errMsg: r.LastError,
			local:  true,
		})
	}

	for _, rr := range resp.RoomRoutes {
		if connectedLocal[strings.ToLower(rr.Name)] {
			continue
		}
		nodeCol := rr.Owner
		if nodeCol == "" {
			nodeCol = "-"
		}
		urlCol := rr.URL
		if urlCol == "" {
			urlCol = "-"
		}
		rows = append(rows, listRow{
			name:   rr.Name,
			node:   nodeCol,
			target: "-",
			state:  exposeStateConnected,
			url:    urlCol,
		})
	}

	if len(rows) == 0 {
		fmt.Fprintln(stdout, "no expose routes configured")
		return 0
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].name != rows[j].name {
			return rows[i].name < rows[j].name
		}
		if rows[i].local != rows[j].local {
			return rows[i].local
		}
		return rows[i].node < rows[j].node
	})

	nameW := len("NAME")
	nodeW := len("NODE")
	targetW := len("TARGET")
	stateW := len("STATE")
	for _, r := range rows {
		nameW = max(nameW, utf8.RuneCountInString(r.name))
		nodeW = max(nodeW, utf8.RuneCountInString(r.node))
		targetW = max(targetW, utf8.RuneCountInString(r.target))
		stateW = max(stateW, utf8.RuneCountInString(r.state))
	}
	pad := func(s string, w int) string {
		if d := w - utf8.RuneCountInString(s); d > 0 {
			return s + strings.Repeat(" ", d)
		}
		return s
	}
	fmt.Fprintf(stdout, "%s  %s  %s  %s  %s\n",
		pad("NAME", nameW), pad("NODE", nodeW), pad("TARGET", targetW), pad("STATE", stateW), "URL")
	for _, r := range rows {
		line := fmt.Sprintf("%s  %s  %s  %s  %s",
			pad(r.name, nameW), pad(r.node, nodeW), pad(r.target, targetW), pad(r.state, stateW), r.url)
		if len(r.extras) > 0 {
			line += "  [" + strings.Join(r.extras, ", ") + "]"
		}
		if r.errMsg != "" {
			line += "  (" + r.errMsg + ")"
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
	if !*all && fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: "+usageExposeRm)
		return exitUsage
	}

	var name string
	if !*all {
		norm, err := prefs.NormalizeExposeName(fs.Arg(0))
		if err != nil {
			fmt.Fprintln(stderr, "tunn.sh: expose rm:", err)
			return exitUsage
		}
		name = norm
	}

	dataDir := env.DataDir()
	var removed int

	res, err := stopDaemonSubsystem(context.Background(), daemonStopOpts{
		StopOnline: func(ctx context.Context, dc *daemonClient) (subsystemSummary, error) {
			resp, err := dc.exposeRemove(ctx, exposeRemoveReq{
				Name: name,
				All:  *all,
			})
			if err != nil {
				return subsystemSummary{}, err
			}
			removed = resp.Removed
			return resp.subsystemSummary, nil
		},
		StopOffline: func() (subsystemSummary, error) {
			updated, err := prefs.Update(dataDir, func(p *prefs.Prefs) error {
				if *all {
					removed = len(p.Expose)
					if removed > 0 {
						p.DaemonManaged = true
					}
					p.Expose = nil
					return nil
				}
				var ok bool
				p.Expose, ok = prefs.RemoveExposeRule(p.Expose, name)
				if ok {
					removed = 1
					p.DaemonManaged = true
				}
				return nil
			})
			if err != nil {
				return subsystemSummary{}, fmt.Errorf("prefs: %w", err)
			}
			return subsystemSummaryFromPrefs(updated), nil
		},
		AfterStop: func(bool) {
			if removed == 0 {
				if *all {
					fmt.Fprintln(stderr, "tunn.sh: expose: no routes configured")
				} else {
					fmt.Fprintf(stderr, "tunn.sh: expose: route %q not found locally\n", name)
					fmt.Fprintf(stderr, "  hint: to revoke a route held by another node, run `ssh expose@tunn.sh rm %s`\n", name)
				}
			} else if *all {
				fmt.Fprintf(stdout, "✔ removed %d expose route(s)\n", removed)
			} else {
				fmt.Fprintf(stdout, "✔ removed expose route %s\n", name)
			}
		},
		DisconnectErrPrefix: "stop daemon",
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: expose rm:", err)
		return exitErr
	}
	if res.KeptAlive {
		return 0
	}
	for _, a := range res.Actions {
		fmt.Fprintln(stderr, "tunn.sh: "+a)
	}
	if res.DaemonLive {
		fmt.Fprintln(stderr, "tunn.sh: daemon stopped (no active subsystems)")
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
