package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

func (a *App) cmdDispatch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("dispatch", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	role := fs.String("role", "", "role to dispatch (required)")
	cmdFlag := fs.String("cmd", "", "launch command to run (overrides FCT_DISPATCH_CMD)")
	dryRun := fs.Bool("dry-run", false, "print planned dispatch without executing or mutating state")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 || *role == "" {
		return fmt.Errorf("usage: fct dispatch <project> <id> --role <role> [--cmd \"...\"] [--dry-run]")
	}

	project, id := pos[0], pos[1]
	if err := validateName("project", project); err != nil {
		return err
	}
	if err := validateName("task id", id); err != nil {
		return err
	}
	if err := validateName("role", *role); err != nil {
		return err
	}

	cfg, err := loadConfig(a.getenv)
	if err != nil {
		return err
	}
	stPath := cfg.stateFile(project, id)
	st, err := readState(stPath)
	if err != nil {
		return fmt.Errorf("read task %s/%s: %w", project, id, err)
	}
	roleMeta, err := loadRole(cfg, *role)
	if err != nil {
		return err
	}

	stepFile, err := nextStepFile(cfg.stepsDir(project, id), *role)
	if err != nil {
		return err
	}
	tab := fmt.Sprintf("%s-%s-%s", project, id, *role)

	env := []string{
		"FCT_PROJECT=" + project,
		"FCT_TASK_ID=" + id,
		"FCT_ROLE=" + *role,
		"FCT_ROLE_FILE=" + roleMeta.Path,
		"FCT_BRIEF_FILE=" + cfg.briefFile(project, id),
		"FCT_STEP_FILE=" + stepFile,
		"FCT_TAB=" + tab,
	}

	launchCmd := strings.TrimSpace(*cmdFlag)
	if launchCmd == "" {
		launchCmd = strings.TrimSpace(a.getenv("FCT_DISPATCH_CMD"))
	}

	if *dryRun {
		fmt.Fprintf(a.stdout, "dry-run dispatch %s/%s\n", project, id)
		fmt.Fprintf(a.stdout, "  role:      %s\n", *role)
		fmt.Fprintf(a.stdout, "  tab:       %s\n", tab)
		fmt.Fprintf(a.stdout, "  step_file: %s\n", stepFile)
		if launchCmd != "" {
			fmt.Fprintf(a.stdout, "  cmd:       %s\n", launchCmd)
		} else {
			fmt.Fprintf(a.stdout, "  cmd:       %s\n", formatDispatchTemplate(env))
		}
		fmt.Fprintln(a.stdout, "  env:")
		for _, kv := range env {
			fmt.Fprintf(a.stdout, "    %s\n", kv)
		}
		return nil
	}

	if launchCmd == "" {
		return fmt.Errorf("no dispatch command configured: pass --cmd \"...\", set FCT_DISPATCH_CMD, or use --dry-run")
	}

	stdout, stderr, err := a.runner.RunShell(ctx, launchCmd, env)
	if stdout != "" {
		fmt.Fprint(a.stdout, stdout)
	}
	if stderr != "" {
		fmt.Fprint(a.stderr, stderr)
	}
	if err != nil {
		return fmt.Errorf("dispatch command failed: %w", err)
	}

	if *role == "reviewer" {
		st.Status = StatusReview
	} else {
		st.Status = StatusRunning
	}
	st.Role = *role
	st.Tab = tab
	if *role == "worker" || *role == "reviewer" {
		st.Round++
	}
	st.UpdatedAt = a.now().UTC().Format(time.RFC3339)

	if err := writeStateAtomic(stPath, st); err != nil {
		return err
	}

	fmt.Fprintf(a.stdout, "dispatched %s/%s role=%s tab=%s step=%s status=%s round=%d\n",
		project, id, st.Role, st.Tab, stepFile, st.Status, st.Round)
	return nil
}

func formatDispatchTemplate(env []string) string {
	parts := make([]string, 0, len(env)+1)
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		parts = append(parts, k+"="+shellQuote(v))
	}
	parts = append(parts, "<agent-command>")
	return strings.Join(parts, " ")
}

func (a *App) cmdSync(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	base := fs.String("base", "origin/master", "base git ref for incremental bundle")
	dryRun := fs.Bool("dry-run", false, "print exact SSH pipeline without executing")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 4 {
		return fmt.Errorf("usage: fct sync <project> <id> <from-node> <to-node> [--base origin/master] [--dry-run]")
	}

	project, id, fromNode, toNode := pos[0], pos[1], pos[2], pos[3]
	if err := validateName("project", project); err != nil {
		return err
	}
	if err := validateName("task id", id); err != nil {
		return err
	}
	if err := validateName("from-node", fromNode); err != nil {
		return err
	}
	if err := validateName("to-node", toNode); err != nil {
		return err
	}
	if err := validateRef("base", *base); err != nil {
		return err
	}

	cfg, err := loadConfig(a.getenv)
	if err != nil {
		return err
	}

	branch := "task/" + id
	if st, err := readState(cfg.stateFile(project, id)); err == nil && st.Branch != "" {
		branch = st.Branch
	}
	if err := validateRef("branch", branch); err != nil {
		return err
	}

	wtExpr := remoteWorktreeExpr(project, id)
	bundlePath := fmt.Sprintf("/tmp/fct-%s-%s.bundle", project, id)

	fromHost := fromNode + ".tunn"
	toHost := toNode + ".tunn"

	fromRemote := fmt.Sprintf("git -C %s bundle create - %s", wtExpr, shellQuote(*base+".."+branch))
	toRemote := fmt.Sprintf("trap 'rm -f %s' EXIT; cat > %s && git -C %s fetch %s %s && git -C %s checkout -B %s FETCH_HEAD",
		shellQuote(bundlePath), shellQuote(bundlePath), wtExpr, shellQuote(bundlePath), shellQuote(branch), wtExpr, shellQuote(branch))

	fromArgs := []string{fromHost, fromRemote}
	toArgs := []string{toHost, toRemote}

	if *dryRun {
		fmt.Fprintf(a.stdout, "ssh %s %s | ssh %s %s\n",
			fromHost, shellQuote(fromRemote), toHost, shellQuote(toRemote))
		return nil
	}

	if err := a.runner.RunPipeline(ctx, "ssh", fromArgs, "ssh", toArgs); err != nil {
		return fmt.Errorf("sync %s/%s (%s -> %s): %w", project, id, fromNode, toNode, err)
	}

	fmt.Fprintf(a.stdout, "synced %s/%s (%s) from %s to %s\n", project, id, branch, fromNode, toNode)
	return nil
}

func remoteWorktreeExpr(project, id string) string {
	return `"$HOME"/` + shellQuote(fmt.Sprintf("projects/%s.worktrees/%s", project, id))
}

func remoteRepoExpr(project string) string {
	return `"$HOME"/` + shellQuote(fmt.Sprintf("projects/%s", project))
}

type checkAlert struct {
	TaskState
	Reason string `json:"reason"`
}

func (a *App) cmdCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	staleStr := fs.String("stale", "30m", "mark running tasks older than this duration as stale")
	asJSON := fs.Bool("json", false, "output as JSON array")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("check takes no positional arguments")
	}

	stale, err := time.ParseDuration(*staleStr)
	if err != nil || stale <= 0 {
		return fmt.Errorf("invalid --stale duration %q", *staleStr)
	}

	cfg, err := loadConfig(a.getenv)
	if err != nil {
		return err
	}
	tasks, err := listTasks(cfg, "", true)
	if err != nil {
		return err
	}

	now := a.now().UTC()
	var alerts []checkAlert
	for _, t := range tasks {
		switch t.Status {
		case StatusReview:
			alerts = append(alerts, checkAlert{TaskState: t, Reason: "review"})
		case StatusBlocked:
			alerts = append(alerts, checkAlert{TaskState: t, Reason: "blocked"})
		case StatusRunning:
			updatedAt, parseErr := time.Parse(time.RFC3339, t.UpdatedAt)
			if parseErr == nil && now.Sub(updatedAt) > stale {
				alerts = append(alerts, checkAlert{TaskState: t, Reason: "stale"})
			}
		}
	}

	// Quiet no-op: print nothing and exit 0 so poll-tasks cron does not wake the LLM.
	if len(alerts) == 0 {
		return nil
	}

	if *asJSON {
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(alerts)
	}

	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROJECT/ID\tSTATUS\tREASON\tROLE\tUPDATED\tTITLE")
	for _, al := range alerts {
		role := al.Role
		if role == "" {
			role = "-"
		}
		fmt.Fprintf(tw, "%s/%s\t%s\t%s\t%s\t%s\t%s\n",
			al.Project, al.ID, al.Status, al.Reason, role, al.UpdatedAt, al.Title)
	}
	return tw.Flush()
}

func (a *App) cmdCleanup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("cleanup", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	nodeFlag := fs.String("node", "", "limit cleanup to a single node")
	apply := fs.Bool("apply", false, "actually remove eligible worktrees (default is dry-run)")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("cleanup takes no positional arguments")
	}

	cfg, err := loadConfig(a.getenv)
	if err != nil {
		return err
	}

	var nodes []string
	if *nodeFlag != "" {
		if err := validateName("node", *nodeFlag); err != nil {
			return err
		}
		nodes = []string{*nodeFlag}
	} else {
		stdout, stderr, err := a.runner.Run(ctx, "ssh", []string{"tunn.sh", "info", "--json"}, nil)
		if err != nil {
			return fmt.Errorf("discover online nodes via ssh tunn.sh info: %w (stderr: %s)", err, strings.TrimSpace(stderr))
		}
		nodes, err = parseOnlineNodes(stdout)
		if err != nil {
			return err
		}
	}

	listCmd := `for d in "$HOME"/projects/*.worktrees/*; do [ -d "$d" ] && printf '%s\n' "$d"; done`
	for _, node := range nodes {
		host := node + ".tunn"
		stdout, stderr, err := a.runner.Run(ctx, "ssh", []string{host, listCmd}, nil)
		if err != nil {
			return fmt.Errorf("inspect worktrees on %s: %w (stderr: %s)", node, err, strings.TrimSpace(stderr))
		}
		for _, line := range strings.Split(stdout, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			project, id, ok := parseWorktreePath(line)
			if !ok {
				continue
			}
			reason, eligible, err := cleanupEligibility(cfg, project, id)
			if err != nil {
				return err
			}
			if !eligible {
				continue
			}

			if !*apply {
				fmt.Fprintf(a.stdout, "[dry-run] %s: remove %s/%s (%s)\n", node, project, id, reason)
				continue
			}

			wtExpr := remoteWorktreeExpr(project, id)
			repoExpr := remoteRepoExpr(project)
			rmCmd := fmt.Sprintf("git -C %s worktree remove --force %s 2>/dev/null || rm -rf %s", repoExpr, wtExpr, wtExpr)
			if _, rmStderr, rmErr := a.runner.Run(ctx, "ssh", []string{host, rmCmd}, nil); rmErr != nil {
				return fmt.Errorf("remove worktree %s/%s on %s: %w (stderr: %s)", project, id, node, rmErr, strings.TrimSpace(rmStderr))
			}
			fmt.Fprintf(a.stdout, "[removed] %s: %s/%s (%s)\n", node, project, id, reason)
		}
	}
	return nil
}

func cleanupEligibility(cfg Config, project, id string) (reason string, eligible bool, err error) {
	st, err := readState(cfg.stateFile(project, id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "missing", true, nil
		}
		return "", false, err
	}
	if st.Status == StatusDone || st.Status == StatusAbandoned {
		return st.Status, true, nil
	}
	return "", false, nil
}

// parseWorktreePath extracts (<project>, <id>) from a path ending in
// ".../<project>.worktrees/<id>".
func parseWorktreePath(p string) (project, id string, ok bool) {
	p = strings.TrimRight(p, "/")
	id = path.Base(p)
	parent := path.Base(path.Dir(p))
	if !strings.HasSuffix(parent, ".worktrees") {
		return "", "", false
	}
	project = strings.TrimSuffix(parent, ".worktrees")
	if validateName("project", project) != nil || validateName("task id", id) != nil {
		return "", "", false
	}
	return project, id, true
}

// parseOnlineNodes parses online node names from either `ssh tunn.sh info --json`
// or plain-text `ssh tunn.sh info` output.
func parseOnlineNodes(output string) ([]string, error) {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return nil, nil
	}

	if strings.HasPrefix(trimmed, "{") {
		var payload struct {
			Nodes []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"nodes"`
		}
		if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
			return nil, fmt.Errorf("parse tunn.sh info JSON: %w", err)
		}
		var nodes []string
		for _, n := range payload.Nodes {
			if strings.EqualFold(n.Status, "online") && validateName("node", n.Name) == nil {
				nodes = append(nodes, n.Name)
			}
		}
		sort.Strings(nodes)
		return nodes, nil
	}

	// Fallback for plain-text `ssh tunn.sh info` output:
	// online rows contain `ssh <name>.tunn`.
	seen := make(map[string]bool)
	var nodes []string
	for _, line := range strings.Split(trimmed, "\n") {
		fields := strings.Fields(line)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "ssh" && strings.HasSuffix(fields[i+1], ".tunn") {
				name := strings.TrimSuffix(fields[i+1], ".tunn")
				if validateName("node", name) == nil && !seen[name] {
					seen[name] = true
					nodes = append(nodes, name)
				}
			}
		}
	}
	sort.Strings(nodes)
	return nodes, nil
}
