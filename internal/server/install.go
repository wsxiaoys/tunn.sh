package server

import (
	"flag"
	"fmt"

	"charm.land/ssh"

	"tunn.sh/internal/sshconfig"
)

// cmdInstall prints a self-contained installer for this machine. Dial is the
// default: `ssh tunn.sh install | sh` fetches the tunn client to `$cache/tunn`
// (reusing the `connect` bootstrapper's download + sha256 path), links it onto
// PATH at `$HOME/.local/bin/tunn`, and execs `tunn install --relay <relay>` so
// the user can explicitly choose which components (SSH config, agent skill,
// auto-update) to set up. A missing or un-fetchable client is not fatal — the
// script falls back to writing the dial ssh config block whose guard degrades
// to `ssh -W`.
//
// With --dial=false it prints the pure `ProxyJump` mode instead: `Host *.tunn`
// → `ProxyJump tunn.sh`, for a machine that must not (or cannot) run the
// client. No IdentityFile: the caller is not enrolling a node.
func (s *Server) cmdInstall(sess ssh.Session, args []string) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(sess.Stderr())
	fs.Usage = func() {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: install [--dial=false] [--ps1]")
	}
	dial := fs.Bool("dial", true, "install the tunn client and dial ProxyCommand (--dial=false writes a ProxyJump instead)")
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
			fmt.Fprint(sess, installSnippetPS1(s.Public, s.clients))
			return 0
		}
		fmt.Fprint(sess, sshconfig.SnippetPS1(s.Public.Host, s.Public.Port, ""))
		return 0
	}
	if *dial {
		fmt.Fprint(sess, installSnippet(s.Public, s.clients))
		return 0
	}
	fmt.Fprint(sess, sshconfig.Snippet(s.Public.Host, s.Public.Port, ""))
	return 0
}

// installSnippet is the default (dial) Unix installer: fetch the tunn client
// (best effort), link it onto PATH (clientLink), and exec `tunn install` to
// run the interactive setup checklist and apply chosen components. If the
// download fails, it falls back to writing the dial ssh config block so
// `ssh <name>.tunn` still works via `ssh -W`.
func installSnippet(pub Public, clients *clientSet) string {
	fetch, _ := clientInstallScript(pub, clients, false, `"$cache/tunn"`)
	return `#!/bin/sh
# tunn.sh installer — pipe me to sh:  ` + pub.SSH() + ` install | sh
set -eu
umask 077
# Install the tunn client at $cache/tunn, then run ` + "`tunn install`" + ` so you can
# choose what to set up. Best effort: without it the fallback block uses ssh -W.
` + fetch + `if [ -x "$cache/tunn" ]; then
  TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache exec "$cache/tunn" install --relay ` + shq(pub.Jump()) + `
fi
` + sshconfig.BlockInstaller(pub.Host, sshconfig.DialBlock(pub.Host, pub.Port, ""))
}

// installSnippetPS1 is the Windows PowerShell (5.1 and 7+) dial installer:
// fetch and SHA-256-verify tunn.exe via raw stdout stream, add $cache to User
// PATH and session PATH, and run `tunn.exe install --relay <relay>`. If
// fetching tunn.exe fails, falls back cleanly to writing the ProxyJump block
// directly as UTF-8 without BOM. Wrapped in `& { ... }` so
// `$ErrorActionPreference` and local variables stay isolated from the caller's
// interactive session when piped to `Invoke-Expression`.
func installSnippetPS1(pub Public, clients *clientSet) string {
	fetch := clientInstallScriptPS1(pub, clients)
	return `# tunn.sh installer (PowerShell) — run:  ` + pub.SSH() + ` install --ps1 | Out-String | iex
& {
$ErrorActionPreference = 'Stop'
` + fetch + `if (Test-Path -LiteralPath $bin) {
  $prevCache = $env:TUNN_CACHE
  $prevSSH = $env:TUNN_SSH
  $prevEAP = $ErrorActionPreference
  $env:TUNN_CACHE = $cache
  $env:TUNN_SSH = $sshSpec
  $ErrorActionPreference = 'Continue'
  try {
    & $bin install --relay ` + psq(pub.Jump()) + `
    if ($LASTEXITCODE -ne 0) { throw "tunn.exe install failed (exit $LASTEXITCODE)" }
  } finally {
    $env:TUNN_CACHE = $prevCache
    $env:TUNN_SSH = $prevSSH
    $ErrorActionPreference = $prevEAP
  }
} else {
` + sshconfig.BlockInstallerPS1(pub.Host, sshconfig.Block(pub.Host, pub.Port, "")) + `}
}
`
}
