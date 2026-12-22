package node

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/winconsole"
)

// The managed ssh config `tunn connect` writes at ~/.ssh/config.d/tunn.conf
// (included from ~/.ssh/config): it pins the identity this node connects with
// and defines `Host *.tunn` so `ssh <name>.tunn '<cmd>'` and `scp` reach the
// room through tunn.sh (M8). The block format and markers live in
// internal/sshconfig, shared with the server's `install` installer.
const (
	sshBlockStart = sshconfig.BlockStart
	sshBlockEnd   = sshconfig.BlockEnd
)

// InstallSSHConfig writes ~/.ssh/config.d/tunn.conf and includes it from
// ~/.ssh/config, returning the ~/.ssh/config path ("" when there is no home
// directory). It is idempotent: the include file is rewritten in place, and
// a pre-existing ~/.ssh/config is backed up to <path>.tunn.bak on first change.
func InstallSSHConfig(cfg Config) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", err
	}
	jump, port := splitServer(cfg.Server)
	path := filepath.Join(home, ".ssh", "config")
	_, err = writeManagedBlock(path, jump, port, identityFile(cfg.SSH, jump, port))
	return path, err
}

func identityCmd(sshCmd []string, host, port string) *exec.Cmd {
	args := append([]string(nil), sshCmd[1:]...)
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	args = append(args, "-G", host)
	cmd := exec.Command(sshCmd[0], args...)
	winconsole.HideWindow(cmd)
	return cmd
}

// identityFile is the key ssh would use for host: the first IdentityFile
// resolved by `ssh -G` that exists on disk, else the first one, else "".
// `ssh -G` reads the same command (and so the same TUNN_SSH / config) that
// the node dials with, so this is the node's identity.
func identityFile(sshCmd []string, host, port string) string {
	if len(sshCmd) == 0 {
		return ""
	}
	out, err := identityCmd(sshCmd, host, port).Output()
	if err != nil {
		return ""
	}
	var first string
	for _, line := range strings.Split(string(out), "\n") {
		v, ok := strings.CutPrefix(strings.TrimSpace(line), "identityfile ")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if first == "" {
			first = v
		}
		if _, err := os.Stat(expandHome(v)); err == nil {
			return v
		}
	}
	return first
}

func expandHome(p string) string {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~/"))
}

// writeManagedBlock installs the managed config at ~/.ssh/config.d/tunn.conf
// and ensures path (~/.ssh/config) includes it, creating files if needed, and
// reports whether anything changed. The first change to path backs the
// original up to path+".tunn.bak".
func writeManagedBlock(path, jump, port, identity string) (bool, error) {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if len(old) > 0 && sshconfig.EnsureIncludeFor(string(old), sshconfig.IncludeDirective(path)) != string(old) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return false, err
		}
		bak := path + ".tunn.bak"
		if _, err := os.Stat(bak); errors.Is(err, os.ErrNotExist) {
			if err := os.WriteFile(bak, old, 0o600); err != nil {
				return false, err
			}
		}
	}
	return sshconfig.Install(path, jump, port, identity, true, "")
}

// managedBlock renders the node's managed block: the outer hop pins the
// identity, the `*.tunn` host gives the caller the short form.
func managedBlock(jump, port, identity string) string {
	return sshconfig.DialBlock(jump, port, identity)
}
