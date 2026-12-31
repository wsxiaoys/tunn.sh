//go:build windows

package node

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

type winShellCandidate struct {
	path         string
	isPowerShell bool
	isMSIX       bool
}

// isMSIXShellPath reports whether p points to a Microsoft Store / MSIX app
// execution alias or WindowsApps package path (e.g.
// %LOCALAPPDATA%\Microsoft\WindowsApps\pwsh.exe). MSIX pwsh.exe launches its
// real host outside the caller's Job Object, so descendants escape
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
func isMSIXShellPath(p string) bool {
	if p == "" {
		return false
	}
	norm := strings.ToLower(strings.ReplaceAll(p, "/", `\`))
	return strings.HasPrefix(norm, `windowsapps\`) || strings.Contains(norm, `\windowsapps\`)
}

// isPwshPath reports whether p refers to PowerShell 7 (pwsh / pwsh.exe).
func isPwshPath(p string) bool {
	if p == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(p, "/", `\`)))
	return base == "pwsh.exe" || base == "pwsh"
}

func sameWinPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// lookPathAll returns every existing non-directory file named exe across PATH,
// preserving PATH order and deduplicating case-insensitively.
func lookPathAll(exe string) []string {
	pathEnv := os.Getenv("PATH")
	if pathEnv == "" {
		return nil
	}
	var results []string
	seen := make(map[string]bool)
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		full := filepath.Join(dir, exe)
		fi, err := os.Stat(full)
		if err != nil || fi.IsDir() {
			continue
		}
		key := strings.ToLower(filepath.Clean(full))
		if seen[key] {
			continue
		}
		seen[key] = true
		results = append(results, full)
	}
	return results
}

// windowsShellCandidates returns the ordered fallback chain of default Windows
// shells:
//  1. Non-MSIX PowerShell 7 (e.g. C:\Program Files\PowerShell\7\pwsh.exe)
//  2. Windows PowerShell 5.1 (powershell.exe)
//  3. MSIX/Store PowerShell 7 (WindowsApps\pwsh.exe), demoted below
//     powershell.exe because MSIX children escape Job Objects
//  4. COMSPEC / cmd.exe
func windowsShellCandidates() []winShellCandidate {
	var nonMSIXPwsh, msixPwsh []string
	for _, p := range lookPathAll("pwsh.exe") {
		if isMSIXShellPath(p) {
			msixPwsh = append(msixPwsh, p)
		} else {
			nonMSIXPwsh = append(nonMSIXPwsh, p)
		}
	}

	var nonMSIXPS, msixPS []string
	for _, p := range lookPathAll("powershell.exe") {
		if isMSIXShellPath(p) {
			msixPS = append(msixPS, p)
		} else {
			nonMSIXPS = append(nonMSIXPS, p)
		}
	}

	seen := make(map[string]bool)
	var out []winShellCandidate
	add := func(p string, isPS bool) {
		if p == "" {
			return
		}
		key := strings.ToLower(filepath.Clean(p))
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, winShellCandidate{
			path:         p,
			isPowerShell: isPS,
			isMSIX:       isMSIXShellPath(p),
		})
	}

	for _, p := range nonMSIXPwsh {
		add(p, true)
	}
	for _, p := range nonMSIXPS {
		add(p, true)
	}
	for _, p := range msixPwsh {
		add(p, true)
	}
	for _, p := range msixPS {
		add(p, true)
	}

	if comspec := strings.TrimSpace(os.Getenv("COMSPEC")); comspec != "" {
		if fi, err := os.Stat(comspec); err == nil && !fi.IsDir() {
			add(comspec, false)
		}
	}
	for _, p := range lookPathAll("cmd.exe") {
		add(p, false)
	}
	if len(out) == 0 {
		out = append(out, winShellCandidate{path: "cmd.exe", isPowerShell: false})
	}
	return out
}

// resolveWindowsShell resolves the preferred default Windows shell.
func resolveWindowsShell() (path string, isPowerShell bool) {
	cands := windowsShellCandidates()
	return cands[0].path, cands[0].isPowerShell
}

func userShell() string {
	sh, _ := resolveWindowsShell()
	return sh
}

// powerShellExecTrailer runs inside the decoded scriptblock immediately after
// the user's command so PowerShell's automatic $? reflects the final statement
// (invoking a scriptblock resets $? to $true upon return). Tracking
// $global:__tunn_e0 distinguishes a PowerShell cmdlet error (which increments
// $Error.Count without updating $LASTEXITCODE) from a failing external process
// so stale $LASTEXITCODE values do not leak into subsequent cmdlet errors.
const powerShellExecTrailer = "if (-not $?) { if ($Error.Count -gt $global:__tunn_e0) { exit 1 } elseif ($LASTEXITCODE) { exit $LASTEXITCODE } else { exit 1 } } else { exit 0 }"

// powerShellExecCommand builds an ASCII-only -Command argument that configures
// BOM-free UTF-8 I/O and initializes exit-code tracking outside the user's
// scriptblock, then decodes and invokes the UTF-8 Base64 user command plus
// powerShellExecTrailer via [scriptblock]::Create.
//
// Using -Command instead of -EncodedCommand avoids Windows PowerShell 5.1's
// unconditional `#< CLIXML` serialization onto redirected stderr, halves inline
// command encoding overhead (UTF-8 vs UTF-16LE), and keeps the preamble out of
// the user's scriptblock so leading `using namespace` / `using module` /
// `param(...)` statements parse cleanly.
func powerShellExecCommand(c string) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(c + "\n" + powerShellExecTrailer))
	return "[Console]::InputEncoding=[Console]::OutputEncoding=$OutputEncoding=[System.Text.UTF8Encoding]::new($false); " +
		"$global:LASTEXITCODE=0; $global:__tunn_e0=$Error.Count; " +
		"& ([scriptblock]::Create([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('" + b64 + "'))))"
}

func cmdExeCommand(sh, c string) *exec.Cmd {
	cmd := exec.Command(sh, "/C", c)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: windows.EscapeArg(sh) + ` /S /C "` + c + `"`,
	}
	return cmd
}

func loginShellForCandidate(cand winShellCandidate) *exec.Cmd {
	return exec.Command(cand.path)
}

func shellCommandForCandidate(cand winShellCandidate, c string) *exec.Cmd {
	if cand.isPowerShell {
		return exec.Command(cand.path, "-NoProfile", "-NonInteractive", "-Command", powerShellExecCommand(c))
	}
	return cmdExeCommand(cand.path, c)
}

// The shells below back interactive/PTY sessions that the user is meant to see.
// They intentionally do NOT go through winconsole.HideWindow; only background
// daemon subprocesses are hidden.

// loginShell spawns the resolved Windows shell (PowerShell or cmd.exe) directly
// without Unix argv[0] login-shell conventions.
func loginShell() *exec.Cmd {
	cands := windowsShellCandidates()
	return loginShellForCandidate(cands[0])
}

// customShell runs the node's --shell value on Windows. If c directly names an
// executable on PATH or disk (e.g. pwsh.exe, cmd.exe), it is launched directly;
// otherwise it is executed via the default Windows shell.
func customShell(c string) *exec.Cmd {
	c = strings.TrimSpace(c)
	if c == "" {
		return loginShell()
	}
	if !strings.ContainsAny(c, " \t&|<>^;") {
		if p, err := exec.LookPath(c); err == nil {
			return exec.Command(p)
		}
	}
	sh, isPS := resolveWindowsShell()
	if isPS {
		return exec.Command(sh, "-NoProfile", "-Command", c)
	}
	return cmdExeCommand(sh, c)
}

// shellCommand runs a non-interactive SSH exec command via the resolved
// PowerShell (-NoProfile -NonInteractive -Command <wrapper>), or
// cmd.exe /C <cmd> when PowerShell is unavailable.
func shellCommand(c string) *exec.Cmd {
	cands := windowsShellCandidates()
	return shellCommandForCandidate(cands[0], c)
}
