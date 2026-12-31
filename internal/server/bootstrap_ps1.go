package server

import (
	"fmt"
	"strings"
)

// psq single-quotes s for PowerShell.
func psq(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// ps1PathSetup idempotently adds $cache to the Windows User PATH (preserving
// existing REG_SZ when no %VAR% references exist, otherwise using REG_EXPAND_SZ
// and keeping unexpanded %VAR% entries via DoNotExpandEnvironmentNames) and the
// current PowerShell session PATH when $bin exists. The WM_SETTINGCHANGE
// broadcast runs only when HKCU\Environment\Path is modified. Registry writes
// are best-effort so read-only/GPO-locked HKCU\Environment still updates the
// session PATH and runs tunn.exe; cache paths containing ';' or '%VAR%' tokens
// are skipped with a warning to avoid splitting or expanding PATH entries.
const ps1PathSetup = `if (Test-Path -LiteralPath $bin) {
  if ($cache.Contains(';') -or ($cache -match '%[^%]+%')) {
    [Console]::Error.WriteLine("tunn.sh: warning: skipping PATH update because cache directory contains ';' or '%VAR%': $cache")
  } else {
    $normCache = $cache.Trim().Trim('"').Replace('/', '\').TrimEnd('\')
    $envKey = $null
    try {
      $envKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
      if ($null -eq $envKey) { $envKey = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment') }
      $hasUserPath = @($envKey.GetValueNames()) -contains 'Path'
      $userPathKind = if ($hasUserPath) { $envKey.GetValueKind('Path') } else { [Microsoft.Win32.RegistryValueKind]::ExpandString }
      $rawUserPath = $envKey.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
      $userPathStr = if ($rawUserPath -is [string]) { $rawUserPath } else { '' }
      $userEntries = @(if ($userPathStr) { $userPathStr -split ';' | Where-Object { $_.Trim() -ne '' } })
      $inUserPath = $false
      foreach ($e in $userEntries) {
        $clean = $e.Trim().Trim('"')
        $normE = $clean.Replace('/', '\').TrimEnd('\')
        $exp = [Environment]::ExpandEnvironmentVariables($clean).Trim().Trim('"').Replace('/', '\').TrimEnd('\')
        if ($normE.Equals($normCache, [StringComparison]::OrdinalIgnoreCase) -or $exp.Equals($normCache, [StringComparison]::OrdinalIgnoreCase)) {
          $inUserPath = $true
          break
        }
      }
      if (-not $inUserPath) {
        $trimmedUserPath = $userPathStr.TrimEnd(';')
        $newUserPath = if ($trimmedUserPath.Trim()) { $trimmedUserPath + ';' + $cache } else { $cache }
        $targetKind = if ($hasUserPath -and $userPathKind -eq [Microsoft.Win32.RegistryValueKind]::String -and ($userPathStr -notmatch '%[^%]+%')) {
          [Microsoft.Win32.RegistryValueKind]::String
        } else {
          [Microsoft.Win32.RegistryValueKind]::ExpandString
        }
        $envKey.SetValue('Path', $newUserPath, $targetKind)
        try {
          if (-not ('TunnNative.User32' -as [type])) {
            Add-Type -Namespace 'TunnNative' -Name 'User32' -MemberDefinition '[DllImport("user32.dll", SetLastError=true, CharSet=CharSet.Unicode)] public static extern IntPtr SendMessageTimeoutW(IntPtr hWnd, uint Msg, UIntPtr wParam, string lParam, uint fuFlags, uint uTimeout, out UIntPtr lpdwResult);'
          }
          $res = [UIntPtr]::Zero
          $null = [TunnNative.User32]::SendMessageTimeoutW([IntPtr]0xffff, 0x001A, [UIntPtr]::Zero, 'Environment', 2, 5000, [ref]$res)
        } catch {}
      }
    } catch {
      [Console]::Error.WriteLine("tunn.sh: warning: could not update User PATH ($($_.Exception.Message))")
    } finally {
      if ($null -ne $envKey) { $envKey.Dispose() }
    }
    $sessEntries = @(if ($env:Path) { $env:Path -split ';' | Where-Object { $_.Trim() -ne '' } })
    $inSessPath = $false
    foreach ($e in $sessEntries) {
      if ($e.Trim().Trim('"').Replace('/', '\').TrimEnd('\').Equals($normCache, [StringComparison]::OrdinalIgnoreCase)) { $inSessPath = $true; break }
    }
    if (-not $inSessPath) {
      $trimmedSessPath = if ($env:Path) { $env:Path.TrimEnd(';') } else { '' }
      $env:Path = if ($trimmedSessPath.Trim()) { $trimmedSessPath + ';' + $cache } else { $cache }
    }
  }
}
`

const ps1DetectAndSha256 = `$rawArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
$rawArchUpper = if ($rawArch) { $rawArch.ToUpperInvariant() } else { '' }
$arch = switch ($rawArchUpper) {
  'AMD64' { 'amd64' }
  'ARM64' { 'arm64' }
  default { '' }
}
$platform = if ($arch) { "windows/$arch" } else { '' }
$cache = if ($env:TUNN_CACHE) { $env:TUNN_CACHE } else { Join-Path $env:USERPROFILE '.cache\tunn.sh' }
$cache = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($cache)
$bin = Join-Path $cache 'tunn.exe'
function Get-TunnSha256([string]$Path) {
  $sha = [System.Security.Cryptography.SHA256]::Create()
  try {
    $s = [IO.File]::OpenRead($Path)
    try {
      return ([BitConverter]::ToString($sha.ComputeHash($s)) -replace '-', '').ToLowerInvariant()
    } finally {
      $s.Dispose()
    }
  } finally {
    $sha.Dispose()
  }
}
`

func ps1PlatformSums(clients *clientSet) string {
	var sums strings.Builder
	if clients == nil {
		return ""
	}
	for _, platform := range clients.platforms {
		if !strings.HasPrefix(platform, "windows/") {
			continue
		}
		sum := clients.byPlatform[platform].sum()
		if sum == "" {
			continue
		}
		fmt.Fprintf(&sums, "  %s = %s\n", psq(platform), psq(sum))
	}
	return sums.String()
}

// ps1VerifyAndInstall returns the PowerShell SHA-256 verification and atomic
// install block (with per-PID .old swap fallback for locked binaries and
// best-effort cleanup of stale .old* backups), indented by ind.
func ps1VerifyAndInstall(ind string) string {
	return ind + `$got = Get-TunnSha256 $tmp` + "\n" +
		ind + `if ($got -eq $sum) {` + "\n" +
		ind + `  try {` + "\n" +
		ind + `    Move-Item -LiteralPath $tmp -Destination $bin -Force` + "\n" +
		ind + `  } catch {` + "\n" +
		ind + `    $bak = "$bin.old.$PID"` + "\n" +
		ind + `    try {` + "\n" +
		ind + `      Move-Item -LiteralPath $bin -Destination $bak -Force` + "\n" +
		ind + `    } catch {` + "\n" +
		ind + `      throw "could not move locked $bin aside: $($_.Exception.Message)"` + "\n" +
		ind + `    }` + "\n" +
		ind + `    try {` + "\n" +
		ind + `      Move-Item -LiteralPath $tmp -Destination $bin -Force` + "\n" +
		ind + `    } catch {` + "\n" +
		ind + `      try { Move-Item -LiteralPath $bak -Destination $bin -Force } catch {}` + "\n" +
		ind + `      throw "could not move new binary into ${bin}: $($_.Exception.Message)"` + "\n" +
		ind + `    }` + "\n" +
		ind + `  }` + "\n" +
		ind + `  $oldFilter = [IO.Path]::GetFileName($bin) + '.old*'` + "\n" +
		ind + `  Get-ChildItem -LiteralPath $cache -Filter $oldFilter -File -ErrorAction SilentlyContinue | ForEach-Object {` + "\n" +
		ind + `    try { Remove-Item -LiteralPath $_.FullName -Force -ErrorAction SilentlyContinue } catch {}` + "\n" +
		ind + `  }` + "\n" +
		ind + `} else {` + "\n" +
		ind + `  [Console]::Error.WriteLine("tunn.sh: checksum mismatch for tunn client; $fallbackMsg")` + "\n" +
		ind + `}` + "\n"
}

// ps1UpgradeGuard returns the PowerShell guard that aborts before running a
// stale $bin when an upgrade was required ($need) but the on-disk binary still
// does not match $sum.
func ps1UpgradeGuard(ind string) string {
	return ind + `if ($need) {` + "\n" +
		ind + `  $curAfter = ''` + "\n" +
		ind + `  try { $curAfter = Get-TunnSha256 $bin } catch {}` + "\n" +
		ind + `  if ($curAfter -ne $sum) {` + "\n" +
		ind + `    throw "tunn.sh: failed to upgrade tunn.exe; stop tunn (tunn down) and retry"` + "\n" +
		ind + `  }` + "\n" +
		ind + `}` + "\n"
}

// ps1RunClient invokes `& $bin <args>` with TUNN_CACHE, TUNN_SSH, and
// ErrorActionPreference scoped to a try/finally block.
func ps1RunClient(indent, args, verb string) string {
	return indent + `$prevCache = $env:TUNN_CACHE` + "\n" +
		indent + `$prevSSH = $env:TUNN_SSH` + "\n" +
		indent + `$prevEAP = $ErrorActionPreference` + "\n" +
		indent + `$env:TUNN_CACHE = $cache` + "\n" +
		indent + `$env:TUNN_SSH = $sshSpec` + "\n" +
		indent + `$ErrorActionPreference = 'Continue'` + "\n" +
		indent + `try {` + "\n" +
		indent + `  & $bin ` + args + "\n" +
		indent + `  if ($LASTEXITCODE -ne 0) { throw "tunn.exe ` + verb + ` failed (exit $LASTEXITCODE)" }` + "\n" +
		indent + `} finally {` + "\n" +
		indent + `  $env:TUNN_CACHE = $prevCache` + "\n" +
		indent + `  $env:TUNN_SSH = $prevSSH` + "\n" +
		indent + `  $ErrorActionPreference = $prevEAP` + "\n" +
		indent + `}` + "\n"
}

func ps1BuildInstallScript(clients *clientSet, sshExtraInit, fetchBody string) string {
	return ps1DetectAndSha256 + `$sums = @{
` + ps1PlatformSums(clients) + `}
$sum = if ($platform -and $sums.ContainsKey($platform)) { $sums[$platform] } else { '' }
$sshSpec = if ($env:TUNN_SSH -and $env:TUNN_SSH.Trim()) { $env:TUNN_SSH.Trim() } else { 'ssh' }
` + sshExtraInit + `$fallbackMsg = if (Test-Path -LiteralPath $bin) { 'keeping existing tunn.exe' } else { 'falling back to ProxyJump' }
$need = $false
if (-not $sum) {
  [Console]::Error.WriteLine("tunn.sh: no tunn client for $platform; $fallbackMsg")
} else {
  $need = $true
  if (Test-Path -LiteralPath $bin) {
    try {
      $cur = Get-TunnSha256 $bin
      if ($cur -eq $sum) { $need = $false }
    } catch {}
  }
  if ($need) {
    if (-not (Test-Path -LiteralPath $cache)) {
      New-Item -ItemType Directory -Path $cache -Force | Out-Null
    }
    $tmp = "$bin.tmp.$PID.exe"
` + fetchBody + `    if ($fetched -and (Test-Path -LiteralPath $tmp)) {
      try {
` + ps1VerifyAndInstall("        ") + `      } catch {
        [Console]::Error.WriteLine("tunn.sh: could not replace tunn.exe ($($_.Exception.Message)); stop tunn (tunn down) and retry")
      } finally {
        if (Test-Path -LiteralPath $tmp) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
      }
    }
  }
}
` + ps1PathSetup
}

// clientInstallScriptPS1 builds the Windows PowerShell (5.1 and 7+) bootstrap
// preamble that detects windows/amd64 or windows/arm64, fetches tunn.exe (over
// HTTPS when dlBaseURL is configured, else over SSH download for local dev/tests),
// verifies its SHA-256 digest, installs it at $cache\tunn.exe (moving a locked
// binary aside to .old.<PID>), and idempotently adds $cache to the User PATH
// and current session PATH.
func clientInstallScriptPS1(pub Public, clients *clientSet, dlBaseURL string) string {
	if dlBaseURL != "" {
		return clientInstallScriptHTTPPS1(clients, dlBaseURL, "")
	}
	sshArgs := pub.Host
	if pub.Port != "22" && pub.Port != "" {
		sshArgs = "-p " + pub.Port + " " + pub.Host
	}
	sshExtraInit := `$sshParts = [regex]::Split($sshSpec, '\s+')
$sshExe = $sshParts[0]
$sshExtra = if ($sshParts.Length -gt 1) { ($sshParts[1..($sshParts.Length - 1)] -join ' ') + ' ' } else { '' }
`
	fetchBody := `    $proc = $null
    $fetched = $false
    [Console]::Error.WriteLine("tunn.sh: fetching tunn client ($platform)")
    try {
      $psi = New-Object System.Diagnostics.ProcessStartInfo
      $psi.FileName = $sshExe
      $psi.Arguments = "${sshExtra}` + sshArgs + ` download $platform"
      $psi.UseShellExecute = $false
      $psi.RedirectStandardOutput = $true
      $psi.RedirectStandardError = $true
      $psi.RedirectStandardInput = $true
      $psi.CreateNoWindow = $true
      $proc = [System.Diagnostics.Process]::Start($psi)
      $proc.StandardInput.Close()
      $errTask = $proc.StandardError.ReadToEndAsync()
      $fs = [IO.File]::Create($tmp)
      try {
        $proc.StandardOutput.BaseStream.CopyTo($fs)
      } finally {
        $fs.Dispose()
      }
      $proc.WaitForExit()
      $null = $errTask.GetAwaiter().GetResult()
      if ($proc.ExitCode -eq 0) {
        $fetched = $true
      } else {
        [Console]::Error.WriteLine("tunn.sh: could not fetch the tunn client; $fallbackMsg")
      }
    } catch {
      [Console]::Error.WriteLine("tunn.sh: could not fetch the tunn client ($($_.Exception.Message)); $fallbackMsg")
    } finally {
      if ($null -ne $proc) { $proc.Dispose() }
      if (-not $fetched -and (Test-Path -LiteralPath $tmp)) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
    }
`
	return ps1BuildInstallScript(clients, sshExtraInit, fetchBody)
}

// clientInstallScriptHTTPPS1 builds the Windows PowerShell (5.1 and 7+) HTTPS
// fetch preamble for `GET /install.ps1` (and `ssh tunn.sh install --ps1` when
// dlBaseURL is configured): detects windows/amd64 or windows/arm64, downloads
// `<dlBaseURL>/tunn-windows-$arch.exe` (or `<reqBaseURL>/dl/windows/$arch`
// when dlBaseURL is empty) via Invoke-WebRequest -UseBasicParsing, verifies
// SHA-256, installs at $cache\tunn.exe (moving a locked binary aside to
// .old.<PID>), and idempotently adds $cache to User PATH and session PATH.
func clientInstallScriptHTTPPS1(clients *clientSet, dlBaseURL, reqBaseURL string) string {
	dlBaseURL = strings.TrimRight(dlBaseURL, "/")
	reqBaseURL = strings.TrimRight(reqBaseURL, "/")
	urlExpr := psq(reqBaseURL) + ` + "/dl/windows/$arch"`
	if dlBaseURL != "" {
		urlExpr = psq(dlBaseURL) + ` + "/tunn-windows-$arch.exe"`
	}
	fetchBody := `    $url = ` + urlExpr + `
    $fetched = $false
    [Console]::Error.WriteLine("tunn.sh: fetching tunn client ($platform)")
    try {
      try {
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
      } catch {}
      Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $tmp
      $fetched = $true
    } catch {
      [Console]::Error.WriteLine("tunn.sh: could not fetch the tunn client ($($_.Exception.Message)); $fallbackMsg")
    } finally {
      if (-not $fetched -and (Test-Path -LiteralPath $tmp)) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
    }
`
	return ps1BuildInstallScript(clients, "", fetchBody)
}

const noClientScriptPS1 = `& {
[Console]::Error.WriteLine('tunn.sh: this server has no Windows tunn client binary to hand out')
throw 'tunn.sh: this server has no Windows tunn client binary to hand out'
}
`

// bootstrapScriptPS1 is the Windows PowerShell (5.1 and 7+) bootstrapper
// printed by `ssh tunn.sh connect --ps1`. It downloads and SHA-256-verifies
// tunn.exe into $cache\tunn.exe, updates User PATH and session PATH, and
// invokes `& $bin connect --relay <relay> ...` forwarding --foreground,
// --shell, --system, and --session. Wrapped in `& { ... }` so local variables
// and $ErrorActionPreference stay isolated from the caller's session when piped
// to `Out-String | iex`.
func bootstrapScriptPS1(pub Public, clients *clientSet, dlBaseURL string, opts connectOpts) string {
	if ps1PlatformSums(clients) == "" {
		return noClientScriptPS1
	}
	fetch := clientInstallScriptPS1(pub, clients, dlBaseURL)
	progress := ""
	if dlBaseURL != "" {
		progress = "$ProgressPreference = 'SilentlyContinue'\n"
	}
	var args []string
	args = append(args, "connect", "--relay", psq(pub.Jump()))
	if opts.foreground {
		args = append(args, "--foreground")
	}
	if opts.code != "" {
		args = append(args, "--code", psq(formatConnectCode(opts.code)))
	}
	if opts.oidc != "" {
		args = append(args, "--oidc", psq(opts.oidc))
	}
	if opts.name != "" {
		args = append(args, "--name", psq(opts.name))
	}
	if opts.shell != "" {
		args = append(args, "--shell", psq(opts.shell))
	}
	if opts.system {
		args = append(args, "--system")
	}
	if opts.session {
		args = append(args, "--session")
	}
	return `# tunn.sh bootstrapper (PowerShell) — run:  ` + pub.SSH() + ` connect --ps1 | Out-String | iex
& {
$ErrorActionPreference = 'Stop'
` + progress + fetch + `if (-not (Test-Path -LiteralPath $bin)) {
  throw "tunn.sh: failed to install tunn.exe for $platform"
}
` + ps1UpgradeGuard("") + ps1RunClient("", strings.Join(args, " "), "connect") + `}
`
}

func deniedScriptPS1(pub Public, _ string) string {
	return inviteErrorScriptPS1(pub, "this machine's SSH key is not authorized as a node.")
}

func inviteErrorScriptPS1(pub Public, reason string) string {
	msg := "tunn.sh: " + reason + "\n" +
		"Mint an invite code in the room's TUI (a device key, " + pub.SSH() + ", [1] nodes -> i), then run:\n\n" +
		"  " + pub.SSH() + " connect --ps1 --code <code> | Out-String | iex\n"
	return "& {\n[Console]::Error.WriteLine(" + psq(msg) + ")\nthrow " + psq("tunn.sh: "+reason) + "\n}\n"
}

func alreadyNodeScriptPS1(pub Public, roomID, nodeName string) string {
	nodeDesc := "a node"
	removeTarget := "this node"
	if nodeName != "" {
		nodeDesc = "node " + nodeName
		removeTarget = "node " + nodeName
	}
	msg := "tunn.sh: this machine's SSH key is already enrolled as " + nodeDesc + " in room " + roomID + ".\n" +
		"An SSH key can only belong to one room, so --code was not used.\n\n" +
		"To reinstall or reconnect it in room " + roomID + ", run:\n\n" +
		"  " + pub.SSH() + " connect --ps1 | Out-String | iex\n\n" +
		"To move it to a different room, remove " + removeTarget + " (or close room " + roomID + ") in room " + roomID + "'s TUI first, then re-run the invite command.\n"
	summary := "tunn.sh: this machine's SSH key is already enrolled as " + nodeDesc + " in room " + roomID
	return "& {\n[Console]::Error.WriteLine(" + psq(msg) + ")\nthrow " + psq(summary) + "\n}\n"
}
