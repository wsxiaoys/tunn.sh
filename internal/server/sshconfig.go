package server

import (
	"flag"
	"fmt"

	"charm.land/ssh"

	"tunn.sh/internal/sshconfig"
)

// cmdSSHConfig prints a self-contained POSIX sh installer for the managed ssh
// config block. Dial is the default: `ssh tunn.sh ssh-config | sh` prints the
// `ProxyCommand` mode, whose `Host *.tunn` runs the tunn `dial` agent (LAN
// direct, relay fallback). The installer first fetches the client to
// `$cache/tunn` (reusing the `connect` bootstrapper's download + sha256 path),
// because a ProxyCommand cannot point at a binary that is not there; it then
// links it onto PATH at `$HOME/.local/bin/tunn` (clientLink), so a caller-only
// machine can run the local diagnostics (`tunn ping`, `tunn netcheck`). A
// missing or un-fetchable client is not fatal — the block's guard degrades to
// `ssh -W`.
//
// With --dial=false it prints the `ProxyJump` mode instead: the same block, but
// `Host *.tunn` → `ProxyJump tunn.sh`, for a machine that must not (or
// cannot) run the client. No IdentityFile: the caller is not enrolling a node.
func (s *Server) cmdSSHConfig(sess ssh.Session, args []string) int {
	fs := flag.NewFlagSet("ssh-config", flag.ContinueOnError)
	fs.SetOutput(sess.Stderr())
	fs.Usage = func() {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: ssh-config [--dial=false] [--ps1]")
	}
	dial := fs.Bool("dial", true, "install the tunn dial ProxyCommand (--dial=false writes a ProxyJump instead)")
	ps1 := fs.Bool("ps1", false, "emit a Windows PowerShell installer instead of POSIX sh")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	if *ps1 {
		if *dial {
			fmt.Fprint(sess, dialSnippetPS1(s.Public, s.clients))
			return 0
		}
		fmt.Fprint(sess, sshconfig.SnippetPS1(s.Public.Host, s.Public.Port, ""))
		return 0
	}
	if *dial {
		fmt.Fprint(sess, dialSnippet(s.Public, s.clients))
		return 0
	}
	fmt.Fprint(sess, sshconfig.Snippet(s.Public.Host, s.Public.Port, ""))
	return 0
}

// dialSnippet is the default (dial) installer: fetch the tunn client (best
// effort), link it onto PATH (clientLink), then install the ProxyCommand block.
// The fetch + sha256 + clientLink + `_signal --warm` block is shared with
// bootstrapScript (clientInstallScript); a download failure only warns, so the
// block's missing-binary guard keeps `ssh <name>.tunn` working.
func dialSnippet(pub Public, clients *clientSet) string {
	fetch, _ := clientInstallScript(pub, clients, false, `"$cache/tunn"`)
	return `#!/bin/sh
# tunn.sh ssh config installer — pipe me to sh:  ` + pub.SSH() + ` ssh-config | sh
set -eu
umask 077
# Install the tunn client at $cache/tunn, so the ProxyCommand below can find it.
# Best effort: without it the block's guard falls back to ssh -W.
` + fetch + sshconfig.BlockInstaller(pub.Host, sshconfig.DialBlock(pub.Host, pub.Port, ""))
}

// dialSnippetPS1 is the Windows PowerShell (5.1 and 7+) dial installer: fetch
// and SHA-256-verify tunn.exe via raw stdout stream, add $cache to User PATH,
// delegate ~/.ssh/config editing to `tunn.exe _install-ssh-config`, and warm
// `_signal`. If fetching tunn.exe fails, falls back cleanly to writing the
// ProxyJump block directly as UTF-8 without BOM. Wrapped in `& { ... }` so
// `$ErrorActionPreference` and local variables stay isolated from the caller's
// interactive session when piped to `Invoke-Expression`.
func dialSnippetPS1(pub Public, clients *clientSet) string {
	fetch := clientInstallScriptPS1(pub, clients)
	installArgs := "--relay " + psq(pub.Host)
	if pub.Port != "" && pub.Port != "22" {
		installArgs += " --port " + psq(pub.Port)
	}
	return `# tunn.sh ssh config installer (PowerShell) — run:  ` + pub.SSH() + ` ssh-config --ps1 | Out-String | iex
& {
$ErrorActionPreference = 'Stop'
` + fetch + `if (Test-Path -LiteralPath $bin) {
  $prevCache = $env:TUNN_CACHE
  $prevEAP = $ErrorActionPreference
  $env:TUNN_CACHE = $cache
  $ErrorActionPreference = 'Continue'
  try {
    & $bin _install-ssh-config ` + installArgs + `
    if ($LASTEXITCODE -ne 0) { throw "tunn.exe _install-ssh-config failed (exit $LASTEXITCODE)" }
    try {
      & $bin _signal --relay ` + psq(pub.Jump()) + ` --warm 2>$null | Out-Null
    } catch {}
  } finally {
    $env:TUNN_CACHE = $prevCache
    $ErrorActionPreference = $prevEAP
  }
} else {
` + sshconfig.BlockInstallerPS1(pub.Host, sshconfig.Block(pub.Host, pub.Port, "")) + `}
}
`
}
