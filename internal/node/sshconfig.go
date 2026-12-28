package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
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

// hostKeySplitIdentities computes the independent HostIdentity settings for
// `Host <relay>` and `Host *.tunn` on a node using <DataDir>/host_ed25519:
//
//   - Host <relay>: omits IdentityFile/IdentitiesOnly/IdentityAgent when
//     isDevice || restricted (keeping room admin `ssh tunn.sh` gated by
//     ~/.ssh/config / Secretive Touch ID on workstations), and pins isolated
//     host_ed25519 on headless unrestricted nodes.
//   - Host *.tunn: omits identity directives when restricted, and pins isolated
//     host_ed25519 (`IdentityFile`, `IdentitiesOnly yes`, `IdentityAgent none`)
//     when !restricted — even when isDevice is true so remote sessions on an
//     explicitly unrestricted Device+Node can `ssh <peer>.tunn` unattended.
func hostKeySplitIdentities(hostKeyPath string, isDevice, restricted bool) (relayID, targetID sshconfig.HostIdentity) {
	if restricted {
		return sshconfig.HostIdentity{}, sshconfig.HostIdentity{}
	}
	isolated := sshconfig.IsolatedIdentity(hostKeyPath)
	if isDevice {
		return sshconfig.HostIdentity{}, isolated
	}
	return isolated, isolated
}

// InstallSSHConfig writes ~/.ssh/config.d/tunn.conf and includes it from
// ~/.ssh/config, returning the ~/.ssh/config path ("" when there is no home
// directory). It is role-aware and decouples `Host <relay>` from `Host *.tunn`
// when UseHostKey is active; otherwise it preserves legacy ssh -G resolution.
func InstallSSHConfig(cfg Config) (string, error) {
	jump, port := splitServer(cfg.Server)
	relayID, targetID := resolvedSSHConfigIdentities(cfg, jump, port)
	return InstallSSHConfigSplit(cfg, relayID, targetID)
}

// InstallSSHConfigWithIdentity writes ~/.ssh/config.d/tunn.conf with the same
// explicit identity operand for both `Host <relay>` and `Host *.tunn` (""
// writes routing directives only) and ensures ~/.ssh/config includes it.
func InstallSSHConfigWithIdentity(cfg Config, identity string) (string, error) {
	id := sshconfig.HostIdentity{File: identity}
	return InstallSSHConfigSplit(cfg, id, id)
}

// InstallSSHConfigSplit writes ~/.ssh/config.d/tunn.conf with independent
// HostIdentity settings for `Host <relay>` and `Host *.tunn`, and ensures
// ~/.ssh/config includes it without rewriting ~/.ssh/config if already included.
func InstallSSHConfigSplit(cfg Config, relayID, targetID sshconfig.HostIdentity) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", err
	}
	jump, port := splitServer(cfg.Server)
	path := filepath.Join(home, ".ssh", "config")
	_, err = writeManagedBlockSplit(path, jump, port, relayID, targetID)
	return path, err
}

func resolvedSSHConfigIdentities(cfg Config, jump, port string) (relayID, targetID sshconfig.HostIdentity) {
	restricted := cfg.NoSSHIdentity
	isDevice := cfg.HasLocalDevice
	if !cfg.Foreground && strings.TrimSpace(cfg.DataDir) != "" {
		if p, err := prefs.Load(cfg.DataDir); err == nil {
			if !restricted && p.Node.NoSSHIdentity {
				restricted = true
			}
			if !isDevice && (p.Node.HasLocalDevice || p.Device.Enabled) {
				isDevice = true
			}
		}
	}
	if useHostKeyActive(cfg) {
		return hostKeySplitIdentities(HostKeyPath(cfg.DataDir), isDevice, restricted)
	}
	if restricted {
		return sshconfig.HostIdentity{}, sshconfig.HostIdentity{}
	}
	id := sshconfig.HostIdentity{File: identityFile(cfg.SSH, jump, port)}
	return id, id
}

// syncSSHConfigFromControl keeps ~/.ssh/config.d/tunn.conf (and persisted
// prefs.Node role flags) aligned with live server-reported SelfRestricted and
// SelfIsDevice values delivered in TypeWelcome and TypeKeys.
func syncSSHConfigFromControl(cfg Config, m proto.Msg) {
	if m.SelfRestricted == nil || cfg.Foreground {
		return
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return
	}
	p, err := prefs.Load(cfg.DataDir)
	if err != nil || !p.Node.Enabled || !p.Node.UseHostKey || !p.SSHConfig {
		return
	}
	restricted := *m.SelfRestricted
	serverIsDevice := m.SelfIsDevice != nil && *m.SelfIsDevice
	localIsDevice := p.Node.HasLocalDevice || p.Device.Enabled || serverIsDevice

	if p.Node.NoSSHIdentity != restricted || (serverIsDevice && !p.Node.HasLocalDevice) {
		if _, uerr := prefs.Update(cfg.DataDir, func(cur *prefs.Prefs) error {
			if !cur.Node.Enabled || !cur.Node.UseHostKey {
				return nil
			}
			cur.Node.NoSSHIdentity = restricted
			if serverIsDevice {
				cur.Node.HasLocalDevice = true
			}
			return nil
		}); uerr != nil && cfg.Log != nil {
			fmt.Fprintf(cfg.Log, "tunn.sh: live ssh config prefs update: %v\n", uerr)
		}
	}

	relayID, targetID := hostKeySplitIdentities(HostKeyPath(cfg.DataDir), localIsDevice, restricted)
	if _, err := InstallSSHConfigSplit(cfg, relayID, targetID); err != nil && cfg.Log != nil {
		fmt.Fprintf(cfg.Log, "tunn.sh: live ssh config sync: %v\n", err)
	}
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
	id := sshconfig.HostIdentity{File: identity}
	return writeManagedBlockSplit(path, jump, port, id, id)
}

func writeManagedBlockSplit(path, jump, port string, relayID, targetID sshconfig.HostIdentity) (bool, error) {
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
	return sshconfig.InstallSplit(path, jump, port, relayID, targetID, true, "")
}

// managedBlock renders the node's managed block: the outer hop pins the
// identity, the `*.tunn` host gives the caller the short form.
func managedBlock(jump, port, identity string) string {
	return sshconfig.DialBlock(jump, port, identity)
}
