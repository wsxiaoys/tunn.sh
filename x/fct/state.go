package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusReview    = "review"
	StatusBlocked   = "blocked"
	StatusDone      = "done"
	StatusAbandoned = "abandoned"
)

var validStatuses = map[string]bool{
	StatusQueued:    true,
	StatusRunning:   true,
	StatusReview:    true,
	StatusBlocked:   true,
	StatusDone:      true,
	StatusAbandoned: true,
}

func validateStatus(status string) error {
	if !validStatuses[status] {
		return fmt.Errorf("invalid status %q (valid: queued, running, review, blocked, done, abandoned)", status)
	}
	return nil
}

func isActiveStatus(status string) bool {
	return status != StatusDone && status != StatusAbandoned
}

type TaskState struct {
	ID        string `json:"id"`
	Project   string `json:"project"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	Branch    string `json:"branch"`
	Role      string `json:"role"`
	Tab       string `json:"tab"`
	Round     int    `json:"round"`
	UpdatedAt string `json:"updated_at"`
}

// writeStateAtomic writes state.json via a temp file in the same directory and os.Rename.
func writeStateAtomic(path string, st TaskState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".state-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp state file: %w", err)
	}
	cleanup = false
	return nil
}

func readState(path string) (TaskState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return TaskState{}, err
	}
	var st TaskState
	if err := json.Unmarshal(data, &st); err != nil {
		return TaskState{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return st, nil
}

func listTasks(cfg Config, projectFilter string, activeOnly bool) ([]TaskState, error) {
	var projects []string
	if projectFilter != "" {
		if err := validateName("project", projectFilter); err != nil {
			return nil, err
		}
		projects = []string{projectFilter}
	} else {
		entries, err := os.ReadDir(cfg.projectsDir())
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return []TaskState{}, nil
			}
			return nil, fmt.Errorf("read projects dir: %w", err)
		}
		for _, e := range entries {
			if e.IsDir() {
				projects = append(projects, e.Name())
			}
		}
	}

	sort.Strings(projects)
	tasks := make([]TaskState, 0)
	for _, proj := range projects {
		tEntries, err := os.ReadDir(cfg.projectTasksDir(proj))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read tasks dir for %s: %w", proj, err)
		}
		for _, te := range tEntries {
			if !te.IsDir() {
				continue
			}
			stPath := cfg.stateFile(proj, te.Name())
			st, err := readState(stPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, err
			}
			if activeOnly && !isActiveStatus(st.Status) {
				continue
			}
			tasks = append(tasks, st)
		}
	}

	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].Project != tasks[j].Project {
			return tasks[i].Project < tasks[j].Project
		}
		return tasks[i].ID < tasks[j].ID
	})
	return tasks, nil
}

func listSteps(stepsDir string) ([]string, error) {
	entries, err := os.ReadDir(stepsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read steps dir: %w", err)
	}
	var steps []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".md") {
			steps = append(steps, e.Name())
		}
	}
	sort.Strings(steps)
	return steps, nil
}

// nextStepFile computes the next zero-padded step path (e.g. steps/01-oracle.md).
func nextStepFile(stepsDir, role string) (string, error) {
	steps, err := listSteps(stepsDir)
	if err != nil {
		return "", err
	}
	maxSeq := 0
	for _, name := range steps {
		prefix, _, ok := strings.Cut(name, "-")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(prefix)
		if err == nil && n > maxSeq {
			maxSeq = n
		}
	}
	filename := fmt.Sprintf("%02d-%s.md", maxSeq+1, role)
	return filepath.Join(stepsDir, filename), nil
}
