package main

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

type RoleMeta struct {
	Name        string
	Mode        string
	Description string
	Path        string
}

// parseFrontmatter extracts simple key: value pairs from leading YAML frontmatter.
func parseFrontmatter(content string) map[string]string {
	fields := make(map[string]string)
	content = strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(content, "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) != "---" {
		return fields
	}
	for i := 1; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "---" {
			break
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		if k != "" {
			fields[k] = v
		}
	}
	return fields
}

func loadRole(cfg Config, role string) (RoleMeta, error) {
	if err := validateName("role", role); err != nil {
		return RoleMeta{}, err
	}
	path := cfg.roleFile(role)
	data, err := os.ReadFile(path)
	if err != nil {
		return RoleMeta{}, fmt.Errorf("load role %q: %w", role, err)
	}
	fm := parseFrontmatter(string(data))
	return RoleMeta{
		Name:        role,
		Mode:        fm["mode"],
		Description: fm["description"],
		Path:        path,
	}, nil
}

func discoverRoles(cfg Config) ([]RoleMeta, error) {
	entries, err := os.ReadDir(cfg.rolesDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read roles dir: %w", err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".md")
		if validateName("role", name) != nil {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	roles := make([]RoleMeta, 0, len(names))
	for _, name := range names {
		meta, err := loadRole(cfg, name)
		if err != nil {
			return nil, err
		}
		roles = append(roles, meta)
	}
	return roles, nil
}
