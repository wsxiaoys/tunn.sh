package main

import (
	"context"
	"errors"
	"strings"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
)

func resolveDesktopTargetSignersWithDeps(
	ctx context.Context,
	relay, configHost string,
	deps exitSignerDeps,
) ([]ssh.Signer, func(), error) {
	deps = deps.resolve()
	if strings.TrimSpace(relay) == "" {
		relay = "tunn.sh"
	}
	if strings.TrimSpace(configHost) == "" {
		configHost = sshresolve.DefaultTargetProbeHost
	}
	runSSHG := sshresolve.RunSSHG
	if deps.RunSSHG != nil {
		fn := deps.RunSSHG
		runSSHG = func(ctx context.Context, _ []string, host string) ([]byte, error) {
			return fn(ctx, host)
		}
	}
	return ssh443.ResolveCallerSigners(ctx, ssh443.CallerSignerOptions{
		Relay:      relay,
		ConfigHost: configHost,
		RunSSHG:    runSSHG,
		DialAgent:  deps.DialAgent,
		UserHome:   deps.UserHome,
		Getenv:     deps.Getenv,
	})
}

// newDesktopExitSignerSource returns an exit.SignerSource that discovers SSH
// signers for `Host *.tunn` via the unified caller signer resolver (ssh443 +
// sshresolve): honors `ssh -G` IdentityAgent, IdentityFile, IdentitiesOnly,
// FIDO2 SK `.pub`-to-agent matching, and non-matched `sk-*` keys ordered last.
func newDesktopExitSignerSource(relay string) exit.SignerSource {
	return newDesktopExitSignerSourceWithDeps(relay, appDeps.ExitSigner)
}

func newDesktopExitSignerSourceWithDeps(relay string, deps exitSignerDeps) exit.SignerSource {
	return func(ctx context.Context) ([]ssh.Signer, func(), error) {
		signers, cleanup, err := resolveDesktopTargetSignersWithDeps(ctx, relay, sshresolve.DefaultTargetProbeHost, deps)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return nil, func() {}, ctx.Err()
			}
			return nil, func() {}, errors.New("exit: no usable SSH signers found")
		}
		return signers, cleanup, nil
	}
}
