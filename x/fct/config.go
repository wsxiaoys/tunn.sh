package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Config struct {
	Home string
}

func loadConfig(getenv func(string) string) (Config, error) {
	home := strings.TrimSpace(getenv("FCT_HOME"))
	if home == "" {
		userHome := strings.TrimSpace(getenv("HOME"))
		if userHome == "" {
			var err error
			userHome, err = os.UserHomeDir()
			if err != nil {
				return Config{}, fmt.Errorf("resolve home directory: %w", err)
			}
		}
		home = filepath.Join(userHome, "fct")
	}

	return Config{
		Home: filepath.Clean(home),
	}, nil
}

func (c Config) rolesDir() string {
	return filepath.Join(c.Home, "roles")
}

func (c Config) roleFile(role string) string {
	return filepath.Join(c.rolesDir(), role+".md")
}

func (c Config) cronsDir() string {
	return filepath.Join(c.Home, "crons")
}

func (c Config) TasksDir() string {
	return filepath.Join(c.Home, "tasks")
}

func (c Config) ProjectsDir() string {
	return filepath.Join(c.Home, "projects")
}

func (c Config) projectTasksDir(project string) string {
	return filepath.Join(c.TasksDir(), project)
}

func (c Config) TaskDir(project, id string) string {
	return filepath.Join(c.projectTasksDir(project), id)
}

func (c Config) stateFile(project, id string) string {
	return filepath.Join(c.TaskDir(project, id), "state.json")
}

func (c Config) briefFile(project, id string) string {
	return filepath.Join(c.TaskDir(project, id), "brief.md")
}

func (c Config) stepsDir(project, id string) string {
	return filepath.Join(c.TaskDir(project, id), "steps")
}

// validateName enforces safe path and shell identifiers:
// [a-zA-Z0-9._-], non-empty, not "." or "..", and no leading "-".
func validateName(kind, name string) error {
	if name == "" {
		return fmt.Errorf("invalid %s: must not be empty", kind)
	}
	if name == "." || name == ".." {
		return fmt.Errorf("invalid %s %q: must not be '.' or '..'", kind, name)
	}
	if name[0] == '-' {
		return fmt.Errorf("invalid %s %q: must not start with '-'", kind, name)
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		ok := (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '.' || ch == '_' || ch == '-'
		if !ok {
			return fmt.Errorf("invalid %s %q: contains disallowed character %q", kind, name, ch)
		}
	}
	return nil
}

// validateRef validates a git branch or ref name (e.g. "task/fix-1" or "origin/master").
func validateRef(kind, ref string) error {
	if ref == "" {
		return fmt.Errorf("invalid %s: must not be empty", kind)
	}
	if ref[0] == '-' || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return fmt.Errorf("invalid %s %q: invalid leading or trailing character", kind, ref)
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "//") {
		return fmt.Errorf("invalid %s %q: invalid path sequence", kind, ref)
	}
	for i := 0; i < len(ref); i++ {
		ch := ref[i]
		ok := (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '.' || ch == '_' || ch == '-' || ch == '/'
		if !ok {
			return fmt.Errorf("invalid %s %q: contains disallowed character %q", kind, ref, ch)
		}
	}
	return nil
}

// shellQuote wraps s in POSIX single quotes, escaping embedded single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
