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

type startOutput struct {
	Project     string `json:"project"`
	ID          string `json:"id"`
	Branch      string `json:"branch"`
	Role        string `json:"role"`
	Tab         string `json:"tab"`
	Round       int    `json:"round"`
	RoleFile    string `json:"role_file"`
	BriefFile   string `json:"brief_file"`
	StepFile    string `json:"step_file"`
	ProjectsDir string `json:"projects_dir"`
}

func (a *App) cmdStart(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	role := fs.String("role", "", "role to start (required)")
	tabFlag := fs.String("tab", "", "terminal tab name (default: <project>-<id>-<role>)")
	asJSON := fs.Bool("json", false, "output resolved fields as JSON")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 || *role == "" {
		return fmt.Errorf("usage: fct start <project> <id> --role <role> [--tab <tab>] [--json]")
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

	tab := strings.TrimSpace(*tabFlag)
	if tab == "" {
		tab = fmt.Sprintf("%s-%s-%s", project, id, *role)
	}

	st.Status = StatusRunning
	st.Role = *role
	st.Tab = tab
	if *role == "worker" {
		st.Round++
	}
	st.UpdatedAt = a.now().UTC().Format(time.RFC3339)

	if err := writeStateAtomic(stPath, st); err != nil {
		return err
	}

	out := startOutput{
		Project:     project,
		ID:          id,
		Branch:      st.Branch,
		Role:        st.Role,
		Tab:         st.Tab,
		Round:       st.Round,
		RoleFile:    roleMeta.Path,
		BriefFile:   cfg.briefFile(project, id),
		StepFile:    stepFile,
		ProjectsDir: cfg.Projects,
	}

	if *asJSON {
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}

	fmt.Fprintf(a.stdout, "project=%s\n", out.Project)
	fmt.Fprintf(a.stdout, "id=%s\n", out.ID)
	fmt.Fprintf(a.stdout, "branch=%s\n", out.Branch)
	fmt.Fprintf(a.stdout, "role=%s\n", out.Role)
	fmt.Fprintf(a.stdout, "tab=%s\n", out.Tab)
	fmt.Fprintf(a.stdout, "round=%d\n", out.Round)
	fmt.Fprintf(a.stdout, "role_file=%s\n", out.RoleFile)
	fmt.Fprintf(a.stdout, "brief_file=%s\n", out.BriefFile)
	fmt.Fprintf(a.stdout, "step_file=%s\n", out.StepFile)
	fmt.Fprintf(a.stdout, "projects_dir=%s\n", out.ProjectsDir)
	return nil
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
	repoExpr := remoteRepoExpr(project)

	fromHost := fromNode + ".tunn"
	toHost := toNode + ".tunn"

	fromRemote := fmt.Sprintf("git -C %s bundle create - %s", wtExpr, shellQuote(*base+".."+branch))
	toRemote := fmt.Sprintf(
		`b=$(mktemp /tmp/fct-bundle.XXXXXX) && trap 'rm -f "$b"' EXIT && cat > "$b" && git -C %s fetch "$b" %s && if [ ! -d %s ]; then git -C %s worktree add -B %s %s FETCH_HEAD; else git -C %s checkout -B %s FETCH_HEAD; fi`,
		repoExpr, shellQuote(branch), wtExpr, repoExpr, shellQuote(branch), wtExpr, wtExpr, shellQuote(branch),
	)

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
	pruneMissing := fs.Bool("prune-missing", false, "also remove worktrees not tracked in FCT_HOME/projects")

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

	listCmd := `sh -c 'for d in "$HOME"/projects/*.worktrees/*; do if [ -d "$d" ]; then printf "%s\n" "$d"; fi; done'`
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
			reason, eligible, err := cleanupEligibility(cfg, project, id, *pruneMissing)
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
			rmCmd := fmt.Sprintf("git -C %s worktree remove --force %s 2>/dev/null || (rm -rf %s && git -C %s worktree prune)", repoExpr, wtExpr, wtExpr, repoExpr)
			if _, rmStderr, rmErr := a.runner.Run(ctx, "ssh", []string{host, rmCmd}, nil); rmErr != nil {
				return fmt.Errorf("remove worktree %s/%s on %s: %w (stderr: %s)", project, id, node, rmErr, strings.TrimSpace(rmStderr))
			}
			fmt.Fprintf(a.stdout, "[removed] %s: %s/%s (%s)\n", node, project, id, reason)
		}
	}
	return nil
}

func cleanupEligibility(cfg Config, project, id string, pruneMissing bool) (reason string, eligible bool, err error) {
	st, err := readState(cfg.stateFile(project, id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if pruneMissing {
				return "missing", true, nil
			}
			return "", false, nil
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
