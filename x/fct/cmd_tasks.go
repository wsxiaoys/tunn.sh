package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"text/tabwriter"
	"time"
)

func (a *App) cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	force := fs.Bool("force", false, "overwrite existing template files")
	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("init takes no positional arguments")
	}

	cfg, err := loadConfig(a.getenv)
	if err != nil {
		return err
	}
	res, err := initHome(cfg, *force)
	if err != nil {
		return err
	}

	fmt.Fprintf(a.stdout, "initialized %s (%d created, %d overwritten, %d skipped)\n",
		cfg.Home, len(res.Created), len(res.Overwritten), len(res.Skipped))
	return nil
}

func (a *App) cmdCreate(args []string) error {
	fs := flag.NewFlagSet("create", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	title := fs.String("title", "", "task title")
	branch := fs.String("branch", "", "git branch name (default: task/<id>)")
	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return fmt.Errorf("usage: fct create <project> <id> [--title \"...\"] [--branch \"...\"]")
	}

	project, id := pos[0], pos[1]
	if err := validateName("project", project); err != nil {
		return err
	}
	if err := validateName("task id", id); err != nil {
		return err
	}

	br := *branch
	if br == "" {
		br = "task/" + id
	}
	if err := validateRef("branch", br); err != nil {
		return err
	}

	cfg, err := loadConfig(a.getenv)
	if err != nil {
		return err
	}

	taskDir := cfg.TaskDir(project, id)
	if _, err := os.Stat(taskDir); err == nil {
		return fmt.Errorf("task %s/%s already exists", project, id)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat task dir: %w", err)
	}

	if err := os.MkdirAll(cfg.stepsDir(project, id), 0o755); err != nil {
		return fmt.Errorf("create task directories: %w", err)
	}

	st := TaskState{
		ID:        id,
		Project:   project,
		Title:     *title,
		Status:    StatusQueued,
		Branch:    br,
		Role:      "",
		Tab:       "",
		Round:     0,
		UpdatedAt: a.now().UTC().Format(time.RFC3339),
	}
	if err := writeStateAtomic(cfg.stateFile(project, id), st); err != nil {
		return err
	}

	heading := st.Title
	if heading == "" {
		heading = id
	}
	brief := fmt.Sprintf(`# %s

- **Project**: %s
- **Task ID**: %s
- **Branch**: %s

## Goal

Describe the desired outcome and constraints.

## Acceptance Criteria

- [ ] Implementation complete and verified in worktree
- [ ] Tests passing
`, heading, project, id, br)

	if err := os.WriteFile(cfg.briefFile(project, id), []byte(brief), 0o644); err != nil {
		return fmt.Errorf("write brief.md: %w", err)
	}

	fmt.Fprintf(a.stdout, "created %s/%s (branch: %s)\n", project, id, br)
	return nil
}

func (a *App) cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	status := fs.String("status", "", "task status")
	role := fs.String("role", "", "current role")
	tab := fs.String("tab", "", "active terminal tab")
	round := fs.Int("round", 0, "review/implementation round")
	title := fs.String("title", "", "task title")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return fmt.Errorf("usage: fct update <project> <id> [--status S] [--role R] [--tab T] [--round N] [--title \"...\"]")
	}

	project, id := pos[0], pos[1]
	if err := validateName("project", project); err != nil {
		return err
	}
	if err := validateName("task id", id); err != nil {
		return err
	}

	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	if setFlags["status"] {
		if err := validateStatus(*status); err != nil {
			return err
		}
	}
	if setFlags["role"] && *role != "" {
		if err := validateName("role", *role); err != nil {
			return err
		}
	}
	if setFlags["round"] && *round < 0 {
		return fmt.Errorf("invalid round %d: must be >= 0", *round)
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

	if setFlags["status"] {
		st.Status = *status
	}
	if setFlags["role"] {
		st.Role = *role
	}
	if setFlags["tab"] {
		st.Tab = *tab
	}
	if setFlags["round"] {
		st.Round = *round
	}
	if setFlags["title"] {
		st.Title = *title
	}
	st.UpdatedAt = a.now().UTC().Format(time.RFC3339)

	if err := writeStateAtomic(stPath, st); err != nil {
		return err
	}

	fmt.Fprintf(a.stdout, "updated %s/%s (status: %s)\n", project, id, st.Status)
	return nil
}

func (a *App) cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	project := fs.String("project", "", "filter by project")
	active := fs.Bool("active", false, "exclude done and abandoned tasks")
	asJSON := fs.Bool("json", false, "output as JSON array")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("list takes no positional arguments")
	}

	cfg, err := loadConfig(a.getenv)
	if err != nil {
		return err
	}
	tasks, err := listTasks(cfg, *project, *active)
	if err != nil {
		return err
	}

	if *asJSON {
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(tasks)
	}

	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROJECT/ID\tSTATUS\tROLE\tTAB\tUPDATED\tTITLE")
	for _, t := range tasks {
		role := t.Role
		if role == "" {
			role = "-"
		}
		tab := t.Tab
		if tab == "" {
			tab = "-"
		}
		fmt.Fprintf(tw, "%s/%s\t%s\t%s\t%s\t%s\t%s\n",
			t.Project, t.ID, t.Status, role, tab, t.UpdatedAt, t.Title)
	}
	return tw.Flush()
}

func (a *App) cmdShow(args []string) error {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return fmt.Errorf("usage: fct show <project> <id>")
	}

	project, id := pos[0], pos[1]
	if err := validateName("project", project); err != nil {
		return err
	}
	if err := validateName("task id", id); err != nil {
		return err
	}

	cfg, err := loadConfig(a.getenv)
	if err != nil {
		return err
	}
	st, err := readState(cfg.stateFile(project, id))
	if err != nil {
		return fmt.Errorf("read task %s/%s: %w", project, id, err)
	}
	steps, err := listSteps(cfg.stepsDir(project, id))
	if err != nil {
		return err
	}

	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s\n\nsteps:\n", data)
	if len(steps) == 0 {
		fmt.Fprintln(a.stdout, "  (none)")
	} else {
		for _, s := range steps {
			fmt.Fprintf(a.stdout, "  %s\n", s)
		}
	}
	return nil
}

func (a *App) cmdRoles(args []string) error {
	fs := flag.NewFlagSet("roles", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("roles takes no positional arguments")
	}

	cfg, err := loadConfig(a.getenv)
	if err != nil {
		return err
	}
	roles, err := discoverRoles(cfg)
	if err != nil {
		return err
	}

	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ROLE\tMODE\tDESCRIPTION")
	for _, r := range roles {
		mode := r.Mode
		if mode == "" {
			mode = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Name, mode, r.Description)
	}
	return tw.Flush()
}
