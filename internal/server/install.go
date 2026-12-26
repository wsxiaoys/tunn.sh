package server

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"charm.land/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/sshconfig"
)

// cmdInstall prints a self-contained installer for this machine. Dial is the
// default: `ssh tunn.sh install | sh` fetches the tunn client to `$cache/tunn`
// (reusing the `connect` bootstrapper's download + sha256 path), links it onto
// PATH at `$HOME/.local/bin/tunn`, and execs `tunn install --relay <relay>` so
// the user can explicitly choose which components (SSH config, agent skill,
// auto-update) to set up. A missing or un-fetchable client is not fatal — the
// script falls back to writing the pure ProxyJump ssh config block.
//
// With --dial=false it prints the pure `ProxyJump` mode instead: `Host *.tunn`
// → `ProxyJump tunn.sh`, for a machine that must not (or cannot) run the
// client. No IdentityFile: the caller is not enrolling a node.
func parseInstallArgs(args []string, errOut io.Writer) (dial, ps1, ok bool) {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() {
		fmt.Fprintln(errOut, "tunn.sh: usage: install [--dial=false] [--ps1]")
	}
	dialFlag := fs.Bool("dial", true, "install the tunn client and dial ProxyCommand (--dial=false writes a ProxyJump instead)")
	ps1Flag := fs.Bool("ps1", false, "emit a Windows PowerShell installer instead of POSIX sh")
	if err := fs.Parse(args); err != nil {
		return false, false, false
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return false, false, false
	}
	return *dialFlag, *ps1Flag, true
}

func (s *Server) cmdInstall(sess ssh.Session, args []string) int {
	dial, ps1, ok := parseInstallArgs(args, sess.Stderr())
	if !ok {
		return 2
	}
	if ps1 {
		if dial {
			fmt.Fprint(sess, installSnippetPS1(s.Public, s.clients, s.DownloadBaseURL))
			return 0
		}
		fmt.Fprint(sess, sshconfig.SnippetPS1(s.Public.Host, s.Public.Port, ""))
		return 0
	}
	if dial {
		fmt.Fprint(sess, installSnippet(s.Public, s.clients, s.DownloadBaseURL))
		return 0
	}
	fmt.Fprint(sess, sshconfig.Snippet(s.Public.Host, s.Public.Port, ""))
	return 0
}

// installSnippet is the default (dial) Unix installer: fetch the tunn client
// (best effort), link it onto PATH (clientLink), and exec `tunn install` to
// run the interactive setup checklist and apply chosen components. If the
// download fails, it falls back cleanly to writing the ProxyJump ssh config
// block so `ssh <name>.tunn` still works without the client binary.
func installSnippet(pub Public, clients *clientSet, dlBaseURL string) string {
	fetch, _ := clientInstallScript(pub, clients, dlBaseURL, false, `"$cache/tunn"`)
	return `#!/bin/sh
# tunn.sh installer — pipe me to sh:  ` + pub.SSH() + ` install | sh
set -eu
umask 077
# Install the tunn client at $cache/tunn, then run ` + "`tunn install`" + ` so you can
# choose what to set up. Best effort: without it the fallback block uses ProxyJump.
` + fetch + `if [ -x "$cache/tunn" ]; then
  TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache exec "$cache/tunn" install --relay ` + shq(pub.Jump()) + `
fi
` + sshconfig.BlockInstaller(pub.Host, sshconfig.Block(pub.Host, pub.Port, ""))
}

// installSnippetPS1 is the Windows PowerShell (5.1 and 7+) dial installer:
// fetch and SHA-256-verify tunn.exe via raw stdout stream, add $cache to User
// PATH and session PATH, and run `tunn.exe install --relay <relay>`. If
// fetching tunn.exe fails, falls back cleanly to writing the ProxyJump block
// directly as UTF-8 without BOM. Wrapped in `& { ... }` so
// `$ErrorActionPreference` and local variables stay isolated from the caller's
// interactive session when piped to `Invoke-Expression`.
func installSnippetPS1(pub Public, clients *clientSet, dlBaseURL string) string {
	fetch := clientInstallScriptPS1(pub, clients, dlBaseURL)
	progress := ""
	if dlBaseURL != "" {
		progress = "$ProgressPreference = 'SilentlyContinue'\n"
	}
	return `# tunn.sh installer (PowerShell) — run:  ` + pub.SSH() + ` install --ps1 | Out-String | iex
& {
$ErrorActionPreference = 'Stop'
` + progress + fetch + `if (Test-Path -LiteralPath $bin) {
` + ps1UpgradeGuard("  ") + `  $prevCache = $env:TUNN_CACHE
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

func sanitizeBaseURL(baseURL string) string {
	baseURL = strings.NewReplacer("\r", "", "\n", "").Replace(strings.TrimSpace(baseURL))
	return strings.TrimRight(baseURL, "/")
}

// installSnippetHTTP is the HTTPS Unix device installer served at
// `GET /install.sh` (`curl -fsSL https://tunn.sh/install.sh | sh`): downloads
// the tunn client over HTTPS (no ssh required), verifies SHA-256, links
// ~/.local/bin/tunn, and execs `tunn install --relay <relay>`. Falls back to
// writing the ProxyJump ssh config block if the download fails.
func installSnippetHTTP(pub Public, clients *clientSet, dlBaseURL, reqBaseURL string) string {
	reqBaseURL = sanitizeBaseURL(reqBaseURL)
	fetch := clientInstallScriptHTTP(clients, dlBaseURL, reqBaseURL)
	return `#!/bin/sh
# tunn.sh installer — pipe me to sh:  curl -fsSL ` + reqBaseURL + `/install.sh | sh
set -eu
umask 077
# Install the tunn client at $cache/tunn, then run ` + "`tunn install`" + ` so you can
# choose what to set up. Best effort: without it the fallback block uses ProxyJump.
` + fetch + `if [ -x "$cache/tunn" ]; then
  TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache exec "$cache/tunn" install --relay ` + shq(pub.Jump()) + `
fi
` + sshconfig.BlockInstaller(pub.Host, sshconfig.Block(pub.Host, pub.Port, ""))
}

// installSnippetHTTPPS1 is the HTTPS Windows PowerShell (5.1 and 7+) device
// installer served at `GET /install.ps1` (`irm https://tunn.sh/install.ps1 | iex`).
func installSnippetHTTPPS1(pub Public, clients *clientSet, dlBaseURL, reqBaseURL string) string {
	reqBaseURL = sanitizeBaseURL(reqBaseURL)
	fetch := clientInstallScriptHTTPPS1(clients, dlBaseURL, reqBaseURL)
	return `# tunn.sh installer (PowerShell) — run:  irm ` + reqBaseURL + `/install.ps1 | iex
& {
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
` + fetch + `if (Test-Path -LiteralPath $bin) {
` + ps1UpgradeGuard("  ") + `  $prevCache = $env:TUNN_CACHE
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

// httpInstaller adapts Server's Public config and clientSet to
// edgehttp.Installer so edgehttp stays independent of internal/server.
type httpInstaller struct {
	pub       Public
	clients   *clientSet
	dlBaseURL string
}

func (h httpInstaller) InstallSH(baseURL string) string {
	return installSnippetHTTP(h.pub, h.clients, h.dlBaseURL, baseURL)
}

func (h httpInstaller) InstallPS1(baseURL string) string {
	return installSnippetHTTPPS1(h.pub, h.clients, h.dlBaseURL, baseURL)
}

func (h httpInstaller) Download(goos, goarch string) (edgehttp.ClientDownload, bool) {
	if h.clients == nil {
		return edgehttp.ClientDownload{}, false
	}
	c, ok := h.clients.get(goos + "/" + goarch)
	if !ok {
		return edgehttp.ClientDownload{}, false
	}
	if h.dlBaseURL != "" {
		return edgehttp.ClientDownload{
			RedirectURL: h.dlBaseURL + "/" + c.filename,
			Filename:    c.filename,
		}, true
	}
	if c.path == "" {
		return edgehttp.ClientDownload{}, false
	}
	return edgehttp.ClientDownload{
		Path:     c.path,
		Filename: c.filename,
	}, true
}
