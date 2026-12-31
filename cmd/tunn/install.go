package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/winconsole"
	"tunn.sh/internal/x/link"
)

// setupContext carries caller context (relay host/port, room name) used by the
// interactive setup checklist to render live previews of the ssh config block
// and agent skill before writing them.
type setupContext struct {
	Relay           string
	Port            string
	Room            string
	OfferGitHubStar bool
}

// runInstall implements `tunn install [--relay <host[:port]>]`: asks the user
// what tunn.sh should set up on this machine (SSH config, coding agent skill,
// auto-update), saves their choices to <DataDir>/prefs.json, applies or
// reverses each component accordingly, warms `_signal`, and prints a concise
// summary to stderr.
func runInstall(args []string, stderr io.Writer) int {
	fs := newFlagSet("install", usageInstall, stderr)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: "+usageInstall)
		return exitUsage
	}

	host, port := link.SplitRelayHostPort(*relay)
	dataDir := env.DataDir()
	initial, _ := prefs.Load(dataDir)
	applySSH443Env(&initial)
	chosen, interactive, cancelled, err := appDeps.ChooseSetup(initial, setupContext{Relay: host, Port: port})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh:", err)
		return exitErr
	}
	if cancelled {
		fmt.Fprintln(stderr, "tunn.sh: cancelled")
		return exitErr
	}

	if _, err := prefs.Update(dataDir, func(cur *prefs.Prefs) error {
		cur.SSHConfig = chosen.SSHConfig
		cur.Skill = chosen.Skill
		cur.AutoUpdate = chosen.AutoUpdate
		cur.SSH443 = chosen.SSH443
		return nil
	}); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: prefs:", err)
		return exitErr
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		fmt.Fprintln(stderr, "tunn.sh: install: cannot determine home directory")
		return exitErr
	}

	cfgPath := filepath.Join(home, ".ssh", "config")
	cacheDir := env.CacheDir()
	goos := appDeps.effectiveGOOS()
	cacheBin := filepath.Join(cacheDir, selfupdate.BinaryNameFor(goos))
	binPath := resolveDaemonBinary(cacheDir, goos)
	nonCacheBin := !samePathForGOOS(goos, binPath, cacheBin)

	var sshStatus string
	if chosen.SSHConfig {
		if _, err := sshconfig.Install(cfgPath, host, port, "", true, binPath); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: ssh config:", err)
			return exitErr
		}
		sshStatus = "~/.ssh/config.d/tunn.conf (Host *.tunn)"
	} else {
		removed, err := sshconfig.Remove(cfgPath)
		if err != nil {
			fmt.Fprintln(stderr, "tunn.sh: ssh config:", err)
			return exitErr
		}
		if removed {
			sshStatus = "removed"
		} else {
			sshStatus = "off"
		}
	}

	var skillStatus string
	if chosen.Skill {
		sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
		if len(sshCmd) == 0 {
			sshCmd = []string{"ssh"}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		room, err := appDeps.FetchRoom(ctx, sshCmd, *relay)
		cancel()
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: warning: could not fetch agent skill: %v\n", err)
			skillStatus = "skipped (unavailable)"
		} else if room != "" {
			if err := skill.InstallRoom(room); err != nil {
				fmt.Fprintf(stderr, "tunn.sh: warning: could not install agent skill: %v\n", err)
				skillStatus = "skipped (install failed)"
			} else {
				skillStatus = "~/.agents/skills/tunn"
				if claudeDirExists() {
					skillStatus += " (+ ~/.claude/skills/tunn)"
				}
			}
		} else {
			skillStatus = "skipped (unavailable)"
		}
	} else {
		removed, err := skill.Uninstall()
		if err != nil {
			fmt.Fprintln(stderr, "tunn.sh: skill:", err)
			return exitErr
		}
		if removed {
			skillStatus = "removed"
		} else {
			skillStatus = "off"
		}
	}

	_ = appDeps.WarmSignal(context.Background(), *relay)

	binStatus := binPath
	if appDeps.GOOS == "windows" {
		if appDeps.InWindowsUserPath != nil && appDeps.InWindowsUserPath(filepath.Dir(binPath)) {
			binStatus += " (in User PATH)"
		} else {
			binStatus += " (not in User PATH)"
		}
	} else if _, err := os.Lstat(filepath.Join(home, ".local", "bin", "tunn")); err == nil {
		binStatus += " (linked ~/.local/bin/tunn)"
	}

	autoStatus := "off"
	if chosen.AutoUpdate {
		if nonCacheBin {
			autoStatus = fmt.Sprintf("enabled (applies only to %s)", cacheBin)
		} else {
			autoStatus = "enabled"
		}
	}

	ssh443Line := ""
	if chosen.SSH443 {
		ssh443Line = "  ssh 443      always\n"
	}
	githubStarLine := maybeStarGitHubRepo(dataDir, initial, chosen, interactive)

	fmt.Fprintf(stderr, "✔ installed tunn\n"+
		"  binary       %s\n"+
		"  ssh config   %s\n"+
		"  agent skill  %s\n"+
		"  auto update  %s\n"+
		"%s%s"+
		"  phone        %s\n",
		binStatus, sshStatus, skillStatus, autoStatus, ssh443Line, githubStarLine, phoneAppSummaryLine)
	return 0
}

// applySSH443Env updates p.SSH443 when TUNN_SSH_443 is explicitly set in the
// environment to a recognized value, leaving p.SSH443 unchanged when unset or
// unrecognized.
func applySSH443Env(p *prefs.Prefs) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TUNN_SSH_443"))) {
	case "always", "on", "1", "true", "yes", "force":
		p.SSH443 = true
	case "off", "auto", "0", "false", "no", "never":
		p.SSH443 = false
	}
}

func fetchRoomIDArgsFor(ctx context.Context, goos, relay string, sshCmd []string) []string {
	relay = strings.TrimSpace(relay)
	if relay == "" {
		relay = prefs.DefaultRelay
	}
	host, _ := link.SplitRelayHostPort(relay)
	args := cli.ControlMasterArgsFor(goos, relay)
	args = append(args, cli.TargetProxyCommandArgs(ctx, relay, sshCmd)...)
	return append(args, host, "sync", runtime.GOOS+"/"+runtime.GOARCH)
}

const fetchRoomMaxOutputBytes = 256 * 1024 // 256 KiB cap on sync stdout/stderr

type cappedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.max <= 0 {
		return len(p), nil
	}
	rem := c.max - c.buf.Len()
	if rem <= 0 {
		c.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		_, _ = c.buf.Write(p[:rem])
		c.truncated = true
		return len(p), nil
	}
	_, _ = c.buf.Write(p)
	return len(p), nil
}

func samePathForGOOS(goos, a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if ra, err := filepath.EvalSymlinks(ca); err == nil && ra != "" {
		ca = ra
	}
	if rb, err := filepath.EvalSymlinks(cb); err == nil && rb != "" {
		cb = rb
	}
	if goos == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func fetchRoomID(ctx context.Context, sshCmd []string, relay string) (string, error) {
	args := fetchRoomIDArgsFor(ctx, appDeps.effectiveGOOS(), relay, sshCmd)

	cmd := exec.CommandContext(ctx, sshCmd[0], append(append([]string(nil), sshCmd[1:]...), args...)...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	stdout := &cappedBuffer{max: fetchRoomMaxOutputBytes}
	stderr := &cappedBuffer{max: fetchRoomMaxOutputBytes}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := runFetchRoomCmd(ctx, cmd); err != nil {
		if msg := strings.TrimSpace(stderr.buf.String()); msg != "" {
			return "", fmt.Errorf("%v: %s", err, msg)
		}
		return "", err
	}
	if stdout.truncated {
		return "", errors.New("sync output exceeded size limit")
	}
	var resp struct {
		Room string `json:"room"`
	}
	if err := json.Unmarshal(stdout.buf.Bytes(), &resp); err != nil {
		return "", err
	}
	return resp.Room, nil
}

// windowsUserPathContains reports whether dir appears in a semicolon-delimited
// Windows User PATH value (matching raw or expanded entries case-insensitively
// and ignoring trailing path separators).
func windowsUserPathContains(rawPath, dir string, expand func(string) string) bool {
	normDir := normalizeWindowsPathEntry(dir)
	if normDir == "" || strings.TrimSpace(rawPath) == "" {
		return false
	}
	for _, entry := range strings.Split(rawPath, ";") {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		if strings.EqualFold(normalizeWindowsPathEntry(entry), normDir) {
			return true
		}
		if expand != nil {
			if exp := expand(entry); strings.EqualFold(normalizeWindowsPathEntry(exp), normDir) {
				return true
			}
		}
	}
	return false
}

func normalizeWindowsPathEntry(p string) string {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, "/", `\`)
	p = strings.TrimRight(p, `\`)
	return p
}
