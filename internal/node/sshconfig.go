package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"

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
//   - Host *.tunn: always pins isolated host_ed25519 (`IdentityFile`,
//     `IdentitiesOnly yes`, `IdentityAgent none`) regardless of restricted, so
//     outbound `*.tunn` traffic on a `tunn connect` node never silently falls
//     back to the user's interactive Device key / ssh-agent (triggering Touch
//     ID popups). When restricted is true, outbound `*.tunn` fails cleanly
//     with permission denied instead.
func hostKeySplitIdentities(hostKeyPath string, isDevice, restricted bool) (relayID, targetID sshconfig.HostIdentity) {
	isolated := sshconfig.IsolatedIdentity(hostKeyPath)
	if isDevice || restricted {
		return sshconfig.HostIdentity{}, isolated
	}
	return isolated, isolated
}

// InstallSSHConfig writes ~/.ssh/config.d/tunn.conf and includes it from
// ~/.ssh/config, returning the ~/.ssh/config path ("" when there is no home
// directory). It is role-aware and decouples `Host <relay>` from `Host *.tunn`
// when <DataDir>/host_ed25519 is active; when a custom cfg.SSH override is set,
// it falls back to ssh -G resolution.
func InstallSSHConfig(cfg Config) (string, error) {
	jump, port := splitServer(cfg.Server)
	relayID, targetID := resolvedSSHConfigIdentities(cfg, jump, port)
	return InstallSSHConfigSplit(cfg, relayID, targetID)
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

// EnsureSSHConfigForHostKey ensures ~/.ssh/config.d/tunn.conf and its Include
// directive in ~/.ssh/config exist on startup for a host_ed25519 node without
// overwriting an existing managed tunn.conf before TypeWelcome delivers the
// authoritative role.
//
//   - If ~/.ssh/config.d/tunn.conf already contains a managed block:
//   - If ~/.ssh/config already includes it cleanly, neither file is touched.
//   - Otherwise ~/.ssh/config is updated to include it while preserving the
//     identities already recorded in tunn.conf.
//   - If ~/.ssh/config.d/tunn.conf does not exist (or has no managed block):
//   - Installs a fail-safe tunn.conf with Host <relay> free of IdentityFile
//     and Host *.tunn pinned to isolated host_ed25519 (when host_ed25519 is
//     active) until TypeWelcome syncs the live role.
func EnsureSSHConfigForHostKey(cfg Config) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", err
	}
	cfgPath := filepath.Join(home, ".ssh", "config")
	incPath := sshconfig.IncludePath(cfgPath)
	if incBytes, incErr := os.ReadFile(incPath); incErr == nil {
		s := string(incBytes)
		if strings.Contains(s, sshBlockStart) && strings.Contains(s, sshBlockEnd) {
			incLine := sshconfig.IncludeDirective(cfgPath)
			if cfgBytes, cfgErr := os.ReadFile(cfgPath); cfgErr == nil {
				raw := string(cfgBytes)
				if sshconfig.EnsureIncludeFor(raw, incLine) == raw {
					return cfgPath, nil
				}
				if len(cfgBytes) > 0 {
					if err := backupSSHConfigOnce(cfgPath, cfgBytes); err != nil {
						return "", err
					}
				}
			}
			jump, _ := splitServer(cfg.Server)
			if _, err := sshconfig.Refresh(cfgPath, jump); err != nil {
				return "", err
			}
			return cfgPath, nil
		}
	}
	var targetID sshconfig.HostIdentity
	if useHostKeyActive(cfg) {
		targetID = sshconfig.IsolatedIdentity(HostKeyPath(cfg.DataDir))
	}
	return InstallSSHConfigSplit(cfg, sshconfig.HostIdentity{}, targetID)
}

func resolvedSSHConfigIdentities(cfg Config, jump, port string) (relayID, targetID sshconfig.HostIdentity) {
	restricted := cfg.NoSSHIdentity
	isDevice := cfg.HasLocalDevice
	if !cfg.Foreground && strings.TrimSpace(cfg.DataDir) != "" {
		if p, err := prefs.Load(cfg.DataDir); err == nil {
			if !isDevice && p.Device.Enabled {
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

// syncSSHConfigFromControl keeps ~/.ssh/config.d/tunn.conf aligned with live
// server-reported SelfRestricted and SelfIsDevice values (plus local Device
// detection) delivered in TypeWelcome and TypeKeys without caching role flags
// in prefs.json.
func syncSSHConfigFromControl(cfg Config, m proto.Msg, hostPub ssh.PublicKey) {
	if m.SelfRestricted == nil || cfg.Foreground || !useHostKeyActive(cfg) {
		return
	}
	p, err := prefs.Load(cfg.DataDir)
	if err != nil || !p.SSHConfig {
		return
	}
	restricted := *m.SelfRestricted
	serverIsDevice := m.SelfIsDevice != nil && *m.SelfIsDevice
	localIsDevice := serverIsDevice || p.Device.Enabled || cfg.HasLocalDevice
	if !restricted && !localIsDevice {
		localIsDevice = localDeviceKeyMatchesAuthorizedKeys(cfg, m.AuthorizedKeys, hostPub)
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

// writeManagedBlockSplit installs the managed config at ~/.ssh/config.d/tunn.conf
// and ensures path (~/.ssh/config) includes it, creating files if needed, and
// reports whether anything changed. The first change to path backs the
// original up to path+".tunn.bak".
func writeManagedBlockSplit(path, jump, port string, relayID, targetID sshconfig.HostIdentity) (bool, error) {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if len(old) > 0 && sshconfig.EnsureIncludeFor(string(old), sshconfig.IncludeDirective(path)) != string(old) {
		if err := backupSSHConfigOnce(path, old); err != nil {
			return false, err
		}
	}
	return sshconfig.InstallSplit(path, jump, port, relayID, targetID, true, "")
}

func backupSSHConfigOnce(path string, old []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	bak := path + ".tunn.bak"
	if _, err := os.Stat(bak); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(bak, old, 0o600); err != nil {
			return err
		}
	}
	return nil
}
