package node

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The managed block `tunn connect` writes into the user's ssh config: it
// pins the identity this node connects with and defines `Host node+*` so
// `ssh node+<name> '<cmd>'` and `scp` reach the room through tunn.sh (M5.2).
// The markers let the block be found, refreshed, and removed by hand.
const (
	sshBlockStart = "# >>> tunn.sh connect (managed) >>>"
	sshBlockEnd   = "# <<< tunn.sh connect (managed) <<<"
)

// InstallSSHConfig writes the managed block into ~/.ssh/config and returns
// the config path ("" when there is no home directory). It is idempotent:
// the block is rewritten in place, and the pre-existing file is backed up to
// <path>.tunn.bak on the first change.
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

// identityFile is the key ssh would use for host: the first IdentityFile
// resolved by `ssh -G` that exists on disk, else the first one, else "".
// `ssh -G` reads the same command (and so the same TUNN_SSH / config) that
// the node dials with, so this is the node's identity.
func identityFile(sshCmd []string, host, port string) string {
	if len(sshCmd) == 0 {
		return ""
	}
	args := append([]string(nil), sshCmd[1:]...)
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	args = append(args, "-G", host)
	out, err := exec.Command(sshCmd[0], args...).Output()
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

// writeManagedBlock replaces the managed block in path, creating the file if
// needed, and reports whether it changed. The first change backs the original
// up to path+".tunn.bak".
func writeManagedBlock(path, jump, port, identity string) (bool, error) {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	next := replaceBlock(string(old), managedBlock(jump, port, identity))
	if next == string(old) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	if len(old) > 0 {
		bak := path + ".tunn.bak"
		if _, err := os.Stat(bak); errors.Is(err, os.ErrNotExist) {
			if err := os.WriteFile(bak, old, 0o600); err != nil {
				return false, err
			}
		}
	}
	return true, os.WriteFile(path, []byte(next), 0o600)
}

// managedBlock renders the block: the outer hop pins the identity, the
// `node+*` host gives the agent the short form.
func managedBlock(jump, port, identity string) string {
	var b strings.Builder
	b.WriteString(sshBlockStart + "\n")
	if identity != "" || (port != "" && port != "22") {
		fmt.Fprintf(&b, "Host %s\n", jump)
		if port != "" && port != "22" {
			fmt.Fprintf(&b, "  Port %s\n", port)
		}
		if identity != "" {
			fmt.Fprintf(&b, "  IdentityFile %s\n", identity)
		}
	}
	b.WriteString("Host node+*\n")
	fmt.Fprintf(&b, "  ProxyJump %s\n", jump)
	if identity != "" {
		fmt.Fprintf(&b, "  IdentityFile %s\n", identity)
	}
	b.WriteString(sshBlockEnd + "\n")
	return b.String()
}

// replaceBlock drops any existing managed block from existing and appends a
// fresh one, preserving the rest of the file.
func replaceBlock(existing, block string) string {
	if i := strings.Index(existing, sshBlockStart); i >= 0 {
		if j := strings.Index(existing, sshBlockEnd); j >= i {
			existing = existing[:i] + existing[j+len(sshBlockEnd):]
		}
	}
	existing = strings.TrimRight(existing, "\n")
	if existing == "" {
		return block
	}
	return existing + "\n\n" + block
}
