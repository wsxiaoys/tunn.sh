package server

import (
	"fmt"
	"strings"

	"charm.land/ssh"

	"tunn.sh/internal/pair"
)

const crockfordAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// handleKeylessSession handles SSH connections that fell back to zero-prompt
// keyboard-interactive auth (sess.PublicKey() == nil). It never touches the
// room store, pairing registry, OIDC enrollment, exec upstreams, callers, or
// binary downloads.
func (s *Server) handleKeylessSession(sess ssh.Session) {
	if sess.User() == skillsUser || sess.User() == exposeUser {
		s.writeKeylessHint(sess)
		_ = sess.Exit(1)
		return
	}
	if _, routed := s.execUpstreams[sess.User()]; routed {
		s.writeKeylessHint(sess)
		_ = sess.Exit(1)
		return
	}
	args := sess.Command()
	if len(args) == 0 {
		s.writeKeylessHint(sess)
		_ = sess.Exit(1)
		return
	}
	var code int
	switch args[0] {
	case "connect":
		code = s.cmdKeylessConnect(sess)
	case "install":
		code = s.cmdKeylessInstall(sess, args[1:])
	default:
		s.writeKeylessHint(sess)
		code = 1
	}
	_ = sess.Exit(code)
}

func (s *Server) writeKeylessHint(sess ssh.Session) {
	nl := sessionNewline(sess)
	lines := []string{
		"tunn.sh: no SSH key was offered by your SSH client.",
		"Create one first, then re-run your command:",
		"",
		"  ssh-keygen -t ed25519 -N '' -f ~/.ssh/id_ed25519",
		"",
		"If you already have a key, check its permissions (chmod 600) or pass -i <key>.",
	}
	for _, line := range lines {
		fmt.Fprintf(sess.Stderr(), "%s%s", line, nl)
	}
}

func (s *Server) cmdKeylessConnect(sess ssh.Session) int {
	opts, err := parseConnectArgs(sess.RawCommand())
	if err != nil {
		if wantsEnrollOnly(sess.RawCommand()) {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
			return 2
		}
		fmt.Fprint(sess, connectErrorLine("tunn.sh: "+err.Error(), wantsPS1(sess.RawCommand()), 2))
		return 2
	}
	if opts.enrollOnly {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: --enroll-only requires an SSH public key")
		return 1
	}
	if strings.ContainsAny(opts.code, "\x00\n\r") || strings.ContainsAny(opts.oidc, "\x00\n\r") {
		fmt.Fprint(sess, connectErrorLine("tunn.sh: invalid flag value", opts.ps1, 2))
		return 2
	}
	remoteCmd := buildConnectRemoteCmd(opts)
	if opts.ps1 {
		fmt.Fprint(sess, keylessBootstrapScriptPS1(s.Public, remoteCmd))
		return 0
	}
	fmt.Fprint(sess, keylessBootstrapScript(s.Public, remoteCmd))
	return 0
}

func (s *Server) cmdKeylessInstall(sess ssh.Session, args []string) int {
	dial, ps1, ok := parseInstallArgs(args, sess.Stderr())
	if !ok {
		return 2
	}
	remoteCmd := buildInstallRemoteCmd(dial, ps1)
	if ps1 {
		fmt.Fprint(sess, keylessBootstrapScriptPS1(s.Public, remoteCmd))
		return 0
	}
	fmt.Fprint(sess, keylessBootstrapScript(s.Public, remoteCmd))
	return 0
}

func isCrockfordInviteCode(s string) bool {
	if len(s) != 10 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(crockfordAlphabet, s[i]) < 0 {
			return false
		}
	}
	return true
}

func formatConnectCode(code string) string {
	if isCrockfordInviteCode(code) {
		return pair.GroupCode(code)
	}
	return code
}

func isSafeRemoteWord(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == ':' || c == '@' || c == '/' || c == '+' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// remoteWord formats a single argument token inside an SSH remote exec command
// string parsed by splitWordSpans. Plain ASCII identifier-like words stay
// unquoted for readability; anything with spaces, quotes, or metacharacters is
// POSIX single-quoted so splitWordSpans recovers the exact original value.
func remoteWord(s string) string {
	if isSafeRemoteWord(s) {
		return s
	}
	return shq(s)
}

// buildConnectRemoteCmd reconstructs the `connect ...` SSH exec string strictly
// from a validated connectOpts struct (never interpolating sess.RawCommand()).
func buildConnectRemoteCmd(opts connectOpts) string {
	parts := []string{"connect"}
	if opts.foreground {
		parts = append(parts, "--foreground")
	}
	if opts.ps1 {
		parts = append(parts, "--ps1")
	}
	if opts.system {
		parts = append(parts, "--system")
	}
	if opts.session {
		parts = append(parts, "--session")
	}
	if opts.code != "" {
		parts = append(parts, "--code", remoteWord(formatConnectCode(opts.code)))
	}
	if opts.oidc != "" {
		parts = append(parts, "--oidc", remoteWord(opts.oidc))
	}
	if opts.name != "" {
		parts = append(parts, "--name", remoteWord(opts.name))
	}
	if opts.shell != "" {
		parts = append(parts, "--shell", remoteWord(opts.shell))
	}
	return strings.Join(parts, " ")
}

// buildInstallRemoteCmd reconstructs the `install ...` SSH exec string strictly
// from validated flags.
func buildInstallRemoteCmd(dial, ps1 bool) string {
	parts := []string{"install"}
	if !dial {
		parts = append(parts, "--dial=false")
	}
	if ps1 {
		parts = append(parts, "--ps1")
	}
	return strings.Join(parts, " ")
}

func publicHost(pub Public) string {
	if pub.Host != "" {
		return pub.Host
	}
	return "tunn.sh"
}

func sshVerboseCmd(pub Public) string {
	host := publicHost(pub)
	if pub.Port != "22" && pub.Port != "" {
		return "ssh -v -p " + pub.Port + " " + host
	}
	return "ssh -v " + host
}

// winArgQuote quotes s as a single Win32 CommandLineToArgvW argument.
func winArgQuote(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	bs := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			bs++
		case '"':
			for k := 0; k < bs*2+1; k++ {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			bs = 0
		default:
			for k := 0; k < bs; k++ {
				b.WriteByte('\\')
			}
			b.WriteByte(s[i])
			bs = 0
		}
	}
	for k := 0; k < bs*2; k++ {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}

// keylessBootstrapScript returns a POSIX sh self-healing script that ensures
// the machine has a usable SSH key (without overwriting existing keys), then
// re-runs remoteCmd over SSH and executes the resulting bootstrap/install
// script with a TUNN_KEYGEN_RETRY=1 infinite-loop guard.
func keylessBootstrapScript(pub Public, remoteCmd string) string {
	host := publicHost(pub)
	sshArgs := shq(host)
	if pub.Port != "22" && pub.Port != "" {
		sshArgs = "-p " + shq(pub.Port) + " " + shq(host)
	}
	diag := "Check ~/.ssh permissions (chmod 700 ~/.ssh && chmod 600 ~/.ssh/id_*) or run: " + sshVerboseCmd(pub)
	return `#!/bin/sh
# tunn.sh keyless bootstrapper — generates an SSH key and re-runs the command
set -eu
umask 077
if [ "${TUNN_KEYGEN_RETRY:-}" = 1 ]; then
  echo 'tunn.sh: SSH client still did not offer a public key after key setup.' >&2
  echo ` + shq(diag) + ` >&2
  exit 1
fi
if [ -z "${HOME:-}" ]; then
  echo 'tunn.sh: HOME is not set; cannot locate ~/.ssh to generate a key' >&2
  exit 1
fi
ssh_dir="$HOME/.ssh"
has_default=0
for cand in id_ed25519 id_ecdsa id_rsa id_ed25519_sk id_ecdsa_sk id_dsa; do
  if [ -e "$ssh_dir/$cand" ] || [ -L "$ssh_dir/$cand" ]; then
    has_default=1
    break
  fi
done
pin_identity=0
if [ "$has_default" = 0 ]; then
  key="$ssh_dir/id_ed25519"
else
  key="$ssh_dir/tunn_ed25519"
  pin_identity=1
fi
if [ ! -e "$key" ] && [ ! -L "$key" ]; then
  if ! command -v ssh-keygen >/dev/null 2>&1; then
    echo 'tunn.sh: ssh-keygen not found; install OpenSSH client tools or create an SSH key manually, then re-run' >&2
    exit 1
  fi
  mkdir -p "$ssh_dir"
  chmod 700 "$ssh_dir"
  if [ "$pin_identity" = 1 ]; then
    echo "tunn.sh: existing SSH key was not offered; generating $key" >&2
  else
    echo "tunn.sh: no SSH key found; generating $key" >&2
  fi
  ssh-keygen -q -t ed25519 -N '' -f "$key" </dev/null
  chmod 600 "$key"
else
  echo "tunn.sh: using existing SSH key $key" >&2
fi
ssh_cmd=${TUNN_SSH:-ssh}
tmp_dir=${TMPDIR:-/tmp}
if command -v mktemp >/dev/null 2>&1; then
  script_tmp=$(mktemp "$tmp_dir/tunn-bootstrap.XXXXXX")
else
  script_tmp="$tmp_dir/tunn-bootstrap.$$"
  : > "$script_tmp"
fi
trap 'rm -f "$script_tmp"' EXIT
if [ "$pin_identity" = 1 ]; then
  $ssh_cmd -i "$key" -o IdentitiesOnly=yes ` + sshArgs + ` ` + shq(remoteCmd) + ` </dev/null > "$script_tmp"
else
  $ssh_cmd -i "$key" ` + sshArgs + ` ` + shq(remoteCmd) + ` </dev/null > "$script_tmp"
fi
status=0
if [ "$pin_identity" = 1 ]; then
  TUNN_KEYGEN_RETRY=1 TUNN_SSH="$ssh_cmd -i $key -o IdentitiesOnly=yes" sh "$script_tmp" || status=$?
else
  TUNN_KEYGEN_RETRY=1 sh "$script_tmp" || status=$?
fi
exit "$status"
`
}

// keylessBootstrapScriptPS1 returns a Windows PowerShell (5.1 and 7+)
// self-healing script that ensures an SSH key exists without overwriting
// existing keys, re-runs remoteCmd over SSH using ProcessStartInfo (avoiding
// PowerShell 5.1 empty-argument bugs for ssh-keygen -N ""), and evaluates the
// resulting script with $env:TUNN_KEYGEN_RETRY restored in finally.
func keylessBootstrapScriptPS1(pub Public, remoteCmd string) string {
	host := publicHost(pub)
	sshArgs := winArgQuote(host)
	if pub.Port != "22" && pub.Port != "" {
		sshArgs = "-p " + winArgQuote(pub.Port) + " " + winArgQuote(host)
	}
	diag := "Check ~/.ssh permissions or run: " + sshVerboseCmd(pub)
	return `# tunn.sh keyless bootstrapper (PowerShell) — generates an SSH key and re-runs the command
& {
$ErrorActionPreference = 'Stop'
if ($env:TUNN_KEYGEN_RETRY -eq '1') {
  [Console]::Error.WriteLine('tunn.sh: SSH client still did not offer a public key after key setup.')
  [Console]::Error.WriteLine(` + psq(diag) + `)
  throw 'tunn.sh: SSH client still did not offer a public key after key setup.'
}
$userHome = if ($env:USERPROFILE) { $env:USERPROFILE } else { [Environment]::GetFolderPath('UserProfile') }
if (-not $userHome) {
  [Console]::Error.WriteLine('tunn.sh: USERPROFILE is not set; cannot locate .ssh to generate a key')
  throw 'tunn.sh: USERPROFILE is not set; cannot locate .ssh to generate a key'
}
$sshDir = Join-Path $userHome '.ssh'
$hasDefault = $false
foreach ($cand in @('id_ed25519', 'id_ecdsa', 'id_rsa', 'id_ed25519_sk', 'id_ecdsa_sk', 'id_dsa')) {
  if (Test-Path -LiteralPath (Join-Path $sshDir $cand)) {
    $hasDefault = $true
    break
  }
}
$pinIdentity = $false
if (-not $hasDefault) {
  $key = Join-Path $sshDir 'id_ed25519'
} else {
  $key = Join-Path $sshDir 'tunn_ed25519'
  $pinIdentity = $true
}
$quotedKey = '"' + ($key -replace '(\\*)"', '$1$1\"' -replace '(\\+)$', '$1$1') + '"'
if (-not (Test-Path -LiteralPath $key)) {
  $keygenCmd = Get-Command ssh-keygen -ErrorAction SilentlyContinue
  if (-not $keygenCmd) {
    [Console]::Error.WriteLine('tunn.sh: ssh-keygen not found; install OpenSSH Client or create an SSH key manually, then re-run')
    throw 'tunn.sh: ssh-keygen not found'
  }
  if (-not (Test-Path -LiteralPath $sshDir)) {
    New-Item -ItemType Directory -Path $sshDir -Force | Out-Null
  }
  if ($pinIdentity) {
    [Console]::Error.WriteLine("tunn.sh: existing SSH key was not offered; generating $key")
  } else {
    [Console]::Error.WriteLine("tunn.sh: no SSH key found; generating $key")
  }
  $kgPsi = New-Object System.Diagnostics.ProcessStartInfo
  $kgPsi.FileName = $keygenCmd.Source
  $kgPsi.Arguments = '-q -t ed25519 -N "" -f ' + $quotedKey
  $kgPsi.UseShellExecute = $false
  $kgPsi.RedirectStandardInput = $true
  $kgPsi.CreateNoWindow = $true
  $kgProc = [System.Diagnostics.Process]::Start($kgPsi)
  try {
    $kgProc.StandardInput.Close()
    $kgProc.WaitForExit()
    if ($kgProc.ExitCode -ne 0) {
      [Console]::Error.WriteLine("tunn.sh: ssh-keygen failed (exit $($kgProc.ExitCode))")
      throw "tunn.sh: ssh-keygen failed (exit $($kgProc.ExitCode))"
    }
  } finally {
    $kgProc.Dispose()
  }
} else {
  [Console]::Error.WriteLine("tunn.sh: using existing SSH key $key")
}
$sshSpec = if ($env:TUNN_SSH -and $env:TUNN_SSH.Trim()) { $env:TUNN_SSH.Trim() } else { 'ssh' }
$sshParts = [regex]::Split($sshSpec, '\s+')
$sshExe = $sshParts[0]
$sshExtra = if ($sshParts.Length -gt 1) { ($sshParts[1..($sshParts.Length - 1)] -join ' ') + ' ' } else { '' }
$idArgs = if ($pinIdentity) { "-i $quotedKey -o IdentitiesOnly=yes " } else { "-i $quotedKey " }
$psi = New-Object System.Diagnostics.ProcessStartInfo
$psi.FileName = $sshExe
$psi.Arguments = "${sshExtra}${idArgs}" + ` + psq(sshArgs+" "+winArgQuote(remoteCmd)) + `
$psi.UseShellExecute = $false
$psi.RedirectStandardOutput = $true
$psi.RedirectStandardInput = $true
$psi.CreateNoWindow = $true
$proc = [System.Diagnostics.Process]::Start($psi)
$script = ''
$sshExit = 0
try {
  $proc.StandardInput.Close()
  $script = $proc.StandardOutput.ReadToEnd()
  $proc.WaitForExit()
  $sshExit = $proc.ExitCode
} finally {
  $proc.Dispose()
}
if ($sshExit -ne 0) {
  [Console]::Error.WriteLine("tunn.sh: ssh failed (exit $sshExit)")
  throw "tunn.sh: ssh failed (exit $sshExit)"
}
$prevRetry = $env:TUNN_KEYGEN_RETRY
$prevSSH = $env:TUNN_SSH
try {
  $env:TUNN_KEYGEN_RETRY = '1'
  if ($pinIdentity) {
    $env:TUNN_SSH = "$sshSpec -i $key -o IdentitiesOnly=yes"
  }
  if ($script) {
    Invoke-Expression $script
  }
} finally {
  $env:TUNN_KEYGEN_RETRY = $prevRetry
  $env:TUNN_SSH = $prevSSH
}
}
`
}
