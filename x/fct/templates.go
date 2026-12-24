package main

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

//go:embed templates/*
var embeddedTemplates embed.FS

type initResult struct {
	Created     []string
	Overwritten []string
	Skipped     []string
}

func initHome(cfg Config, force bool) (initResult, error) {
	var res initResult
	for _, dir := range []string{cfg.Home, cfg.rolesDir(), cfg.cronsDir(), cfg.TasksDir(), cfg.ProjectsDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return res, fmt.Errorf("create dir %s: %w", dir, err)
		}
	}

	err := fs.WalkDir(embeddedTemplates, "templates", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel := strings.TrimPrefix(path, "templates")
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			return nil
		}
		target := filepath.Join(cfg.Home, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}

		data, err := embeddedTemplates.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read embedded %s: %w", path, err)
		}

		_, statErr := os.Stat(target)
		exists := statErr == nil
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("stat %s: %w", target, statErr)
		}

		if exists && !force {
			res.Skipped = append(res.Skipped, rel)
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("create parent dir for %s: %w", target, err)
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", target, err)
		}
		if exists {
			res.Overwritten = append(res.Overwritten, rel)
		} else {
			res.Created = append(res.Created, rel)
		}
		return nil
	})
	return res, err
}
