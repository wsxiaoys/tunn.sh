package node

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"tunn.sh/internal/prefs"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/sshconfig"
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
// directory). It is role-aware: when NoSSHIdentity is set (Restricted nodes
// and Devices), IdentityFile is omitted so ~/.ssh/config / IdentityAgent works
// without interference; when UseHostKey is active on a non-Restricted node,
// IdentityFile points to <DataDir>/host_ed25519; otherwise it preserves legacy
// ssh -G identity resolution.
func InstallSSHConfig(cfg Config) (string, error) {
	jump, port := splitServer(cfg.Server)
	return InstallSSHConfigWithIdentity(cfg, resolvedSSHConfigIdentity(cfg, jump, port))
}

// InstallSSHConfigWithIdentity writes ~/.ssh/config.d/tunn.conf with the
// explicit identity operand ("" writes routing directives only, with no
// IdentityFile) and ensures ~/.ssh/config includes it.
func InstallSSHConfigWithIdentity(cfg Config, identity string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", err
	}
	jump, port := splitServer(cfg.Server)
	path := filepath.Join(home, ".ssh", "config")
	_, err = writeManagedBlock(path, jump, port, identity)
	return path, err
}

func resolvedSSHConfigIdentity(cfg Config, jump, port string) string {
	noID := cfg.NoSSHIdentity
	if !noID && strings.TrimSpace(cfg.DataDir) != "" {
		if p, err := prefs.Load(cfg.DataDir); err == nil && p.Node.NoSSHIdentity {
			noID = true
		}
	}
	if noID {
		return ""
	}
	if useHostKeyActive(cfg) {
		return HostKeyPath(cfg.DataDir)
	}
	return identityFile(cfg.SSH, jump, port)
}

// identityFile is the key ssh would use for host: the first IdentityFile
// resolved by `ssh -G` that exists on disk, else the first one, else "".
// `ssh -G` reads the same command (and so the same TUNN_SSH / config) that
// the node dials with, so this is the node's identity.
func identityFile(sshCmd []string, host, port string) string {
	if len(sshCmd) == 0 {
		return ""
	}
	return sshresolve.ResolveIdentityRaw(sshCmd, host, port)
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
