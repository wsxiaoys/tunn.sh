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

// newDesktopExitSignerSource returns an exit.SignerSource that discovers SSH
// signers for relay via the unified caller signer resolver (ssh443 +
// sshresolve): honors `ssh -G` IdentityAgent, IdentityFile, IdentitiesOnly,
// FIDO2 SK `.pub`-to-agent matching, cached caller fingerprint prioritization,
// and non-matched `sk-*` keys ordered last.
func newDesktopExitSignerSource(relay string) exit.SignerSource {
	return newDesktopExitSignerSourceWithDeps(relay, appDeps.ExitSigner)
}

func newDesktopExitSignerSourceWithDeps(relay string, deps exitSignerDeps) exit.SignerSource {
	deps = deps.resolve()
	if strings.TrimSpace(relay) == "" {
		relay = "tunn.sh"
	}
	return func(ctx context.Context) ([]ssh.Signer, func(), error) {
		runSSHG := sshresolve.RunSSHG
		if deps.RunSSHG != nil {
			fn := deps.RunSSHG
			runSSHG = func(ctx context.Context, _ []string, relay string) ([]byte, error) {
				return fn(ctx, relay)
			}
		}
		signers, cleanup, err := ssh443.ResolveCallerSigners(ctx, ssh443.CallerSignerOptions{
			Relay:     relay,
			StateDir:  deps.StateDir,
			RunSSHG:   runSSHG,
			DialAgent: deps.DialAgent,
			UserHome:  deps.UserHome,
			Getenv:    deps.Getenv,
		})
		if err != nil {
			return nil, func() {}, errors.New("exit: no usable SSH signers found")
		}
		return signers, cleanup, nil
	}
}
