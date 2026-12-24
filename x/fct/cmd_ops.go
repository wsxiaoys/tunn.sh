package main

import (
	"encoding/json"
	"flag"
	"fmt"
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
		BriefFile:   cfg.briefFile(project, id),
		StepFile:    stepFile,
		ProjectsDir: cfg.ProjectsDir(),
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
	fmt.Fprintf(a.stdout, "brief_file=%s\n", out.BriefFile)
	fmt.Fprintf(a.stdout, "step_file=%s\n", out.StepFile)
	fmt.Fprintf(a.stdout, "projects_dir=%s\n", out.ProjectsDir)
	return nil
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
