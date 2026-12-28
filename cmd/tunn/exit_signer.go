package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
)

type sshGIdentityConfig struct {
	identityAgent    string
	identityAgentSet bool
	identityFiles    []string
}

func (d exitSignerDeps) buildSSHGArgs(relay string) (string, []string) {
	getenv := d.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	sshCmd := strings.Fields(getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	host, port := link.SplitRelayHostPort(relay)
	args := append([]string(nil), sshCmd[1:]...)
	args = append(args, "-G")
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	args = append(args, host)
	return sshCmd[0], args
}

func (d exitSignerDeps) runSSHG(ctx context.Context, relay string) ([]byte, error) {
	bin, args := d.buildSSHGArgs(relay)
	return exec.CommandContext(ctx, bin, args...).Output()
}

// parseSSHGOutput extracts identityagent and identityfile directives from
// `ssh -G <host>` output. Keys are matched case-insensitively.
func parseSSHGOutput(out string) sshGIdentityConfig {
	var cfg sshGIdentityConfig
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := splitSSHGLine(line)
		if !ok {
			continue
		}
		switch strings.ToLower(key) {
		case "identityagent":
			if !cfg.identityAgentSet {
				cfg.identityAgent = trimMatchingQuotes(val)
				cfg.identityAgentSet = true
			}
		case "identityfile":
			if p := trimMatchingQuotes(val); p != "" {
				cfg.identityFiles = append(cfg.identityFiles, p)
			}
		}
	}
	return cfg
}

func splitSSHGLine(line string) (key, val string, ok bool) {
	idx := strings.IndexAny(line, " \t")
	if idx <= 0 {
		return "", "", false
	}
	key = line[:idx]
	val = strings.TrimSpace(line[idx+1:])
	if val == "" {
		return "", "", false
	}
	return key, val, true
}

func trimMatchingQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func (d exitSignerDeps) expandSSHPath(raw, home string) string {
	if raw == "" {
		return ""
	}
	expanded := os.Expand(raw, d.Getenv)
	if expanded == "" {
		return ""
	}
	if expanded == "~" && home != "" {
		return home
	}
	if (strings.HasPrefix(expanded, "~/") || strings.HasPrefix(expanded, `~\`)) && home != "" {
		return filepath.Join(home, expanded[2:])
	}
	return expanded
}

func (d exitSignerDeps) resolveIdentityAgentPath(cfg sshGIdentityConfig, home string) string {
	if cfg.identityAgentSet {
		val := strings.TrimSpace(cfg.identityAgent)
		if strings.EqualFold(val, "none") {
			return ""
		}
		if val == "SSH_AUTH_SOCK" {
			return strings.TrimSpace(d.Getenv("SSH_AUTH_SOCK"))
		}
		return d.expandSSHPath(val, home)
	}
	return strings.TrimSpace(d.Getenv("SSH_AUTH_SOCK"))
}

// newDesktopExitSignerSource returns an exit.SignerSource that discovers SSH
// signers for relay using `ssh -G <relay>`: ssh-agent keys first (with cleanup
// closing the agent socket immediately after Stream 0 auth), followed by
// unencrypted IdentityFile keys. Passphrase-protected key files are skipped
// silently without prompting.
func newDesktopExitSignerSource(relay string) exit.SignerSource {
	return newDesktopExitSignerSourceWithDeps(relay, appDeps.ExitSigner)
}

func newDesktopExitSignerSourceWithDeps(relay string, deps exitSignerDeps) exit.SignerSource {
	deps = deps.resolve()
	if strings.TrimSpace(relay) == "" {
		relay = "tunn.sh"
	}
	return func(ctx context.Context) ([]ssh.Signer, func(), error) {
		home, _ := deps.UserHome()

		var cfg sshGIdentityConfig
		out, err := deps.RunSSHG(ctx, relay)
		if err == nil && len(out) > 0 {
			cfg = parseSSHGOutput(string(out))
		} else {
			cfg.identityFiles = []string{
				"~/.ssh/id_ed25519",
				"~/.ssh/id_ecdsa",
				"~/.ssh/id_rsa",
			}
		}

		var (
			signers   []ssh.Signer
			agentConn io.ReadWriteCloser
		)

		// 1. Agent signers first. Keep the socket open only if it yielded signers.
		if agentPath := deps.resolveIdentityAgentPath(cfg, home); agentPath != "" {
			if rwc, derr := deps.DialAgent(ctx, agentPath); derr == nil && rwc != nil {
				ag := agent.NewClient(rwc)
				if agSigners, serr := ag.Signers(); serr == nil && len(agSigners) > 0 {
					signers = append(signers, agSigners...)
					agentConn = rwc
				} else {
					_ = rwc.Close()
				}
			}
		}

		// 2. Unencrypted identity files next (deduplicated, preserving order).
		seen := make(map[string]struct{}, len(cfg.identityFiles))
		for _, rawPath := range cfg.identityFiles {
			p := deps.expandSSHPath(rawPath, home)
			if p == "" {
				continue
			}
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}

			pemBytes, rerr := os.ReadFile(p)
			if rerr != nil {
				continue
			}
			s, perr := ssh.ParsePrivateKey(pemBytes)
			if perr != nil {
				// Skip encrypted/passphrase-protected or malformed files silently.
				continue
			}
			signers = append(signers, s)
		}

		if len(signers) == 0 {
			if agentConn != nil {
				_ = agentConn.Close()
			}
			return nil, func() {}, errors.New("exit: no usable SSH signers found")
		}

		cleanup := func() {}
		if agentConn != nil {
			var once sync.Once
			cleanup = func() {
				once.Do(func() {
					_ = agentConn.Close()
				})
			}
		}
		return signers, cleanup, nil
	}
}
