package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/winconsole"
)

const (
	githubStarRepo      = "wsxiaoys/tunn.sh"
	githubStarTimeout   = 5 * time.Second
	phoneAppSummaryLine = "https://app.tunn.sh (native iOS/Android app — no VPN needed)"
)

// canOfferGitHubStar reports whether the interactive setup checklist should
// include the optional `github star` item. It stays strictly local (no network
// calls) so TUI startup incurs zero latency: `gh` must be on PATH, gh's
// hosts.yml must exist and be non-empty, and the user must not have already
// starred via `tunn` on this machine.
func canOfferGitHubStar(initial prefs.Prefs) bool {
	if initial.GitHubStarred {
		return false
	}
	lookPath := appDeps.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if _, err := lookPath("gh"); err != nil {
		return false
	}
	return ghHostsFileNonEmpty()
}

func ghHostsPath() string {
	if dir := strings.TrimSpace(os.Getenv("GH_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "hosts.yml")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "gh", "hosts.yml")
}

func ghHostsFileNonEmpty() bool {
	p := ghHostsPath()
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() || fi.Size() == 0 {
		return false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	return len(bytes.TrimSpace(b)) > 0
}

func defaultStarGitHubRepo(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, githubStarTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "gh", "api", "-X", "PUT", "/user/starred/"+githubStarRepo)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

// maybeStarGitHubRepo executes the best-effort `gh` star call when the user
// interactively kept the `github star` checklist item checked. Non-interactive
// runs, already-starred machines, and unchecked runs never invoke `gh`.
// Failure never fails `tunn install` or `tunn connect`.
func maybeStarGitHubRepo(dataDir string, initial, chosen prefs.Prefs, interactive bool) string {
	if !interactive || initial.GitHubStarred || !chosen.GitHubStarred {
		return ""
	}
	starFn := appDeps.StarGitHubRepo
	if starFn == nil {
		starFn = defaultStarGitHubRepo
	}
	if err := starFn(context.Background()); err != nil {
		return "  github star  skipped (failed)\n"
	}
	_, _ = prefs.Update(dataDir, func(cur *prefs.Prefs) error {
		cur.GitHubStarred = true
		return nil
	})
	return "  github star  starred " + githubStarRepo + "\n"
}
