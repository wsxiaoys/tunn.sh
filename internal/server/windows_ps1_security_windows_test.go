//go:build windows

package server

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestWindowsPS1SmartQuoteNoBreakout executes server-emitted PS1 snippets
// containing Unicode smart single quotes (U+2018..U+201B) directly in live
// Windows PowerShell 5.1 (and PowerShell 7 when runnable) to prove zero code
// execution and exact round-trip preservation.
func TestWindowsPS1SmartQuoteNoBreakout(t *testing.T) {
	t.Parallel()
	shells := discoverPowerShells(t)
	pub := ParsePublic("tunn.sh")

	for _, sh := range shells {
		sh := sh
		t.Run(sh.name, func(t *testing.T) {
			runUTF8PS := func(script string) (string, error) {
				b64 := base64.StdEncoding.EncodeToString([]byte(script))
				return runPSAllowError(sh.exe, os.Environ(),
					"[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('"+b64+"')) | Invoke-Expression")
			}

			// 1. connectErrorLine with all 4 Unicode smart-quote injection payloads.
			for _, tc := range []struct {
				name    string
				payload string
			}{
				{"u2019", "tunn.sh: unknown connect flag --x\u2019);Write-Output('CANARY_U2019');$null=(\u2018y"},
				{"u2018", "tunn.sh: unknown connect flag --x\u2018);Write-Output('CANARY_U2018');$null=(\u2019y"},
				{"u201a", "tunn.sh: unknown connect flag --x\u201A);Write-Output('CANARY_U201A');$null=(\u201By"},
				{"u201b", "tunn.sh: unknown connect flag --x\u201B);Write-Output('CANARY_U201B');$null=(\u201Ay"},
			} {
				script := connectErrorLine(tc.payload, true, 2)
				out, err := runUTF8PS(script)
				if err == nil {
					t.Fatalf("%s: expected non-zero exit:\n%s", tc.name, out)
				}
				// Verify Write-Output was never executed (no standalone CANARY line).
				for _, line := range strings.Split(out, "\n") {
					trimmed := strings.TrimSpace(line)
					if strings.HasPrefix(trimmed, "CANARY_") {
						t.Fatalf("%s: smart-quote breakout executed injected Write-Output!\nscript:\n%s\noutput:\n%s", tc.name, script, out)
					}
				}
			}

			// 2. Round-trip verification of all 5 delimiters in psq().
			raw := "a'\u2018\u2019\u201A\u201Bb"
			wantB64 := base64.StdEncoding.EncodeToString([]byte(raw))
			rtScript := "$s = " + psq(raw) + "\nWrite-Output ('RT=' + [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($s)))\n"
			out, err := runUTF8PS(rtScript)
			if err != nil {
				t.Fatalf("round-trip failed: %v\n%s", err, out)
			}
			if !strings.Contains(out, "RT="+wantB64) {
				t.Fatalf("round-trip mismatch:\ngot:\n%s\nwant RT=%s", out, wantB64)
			}

			// 3. keylessBootstrapScriptPS1 remoteCmd line with U+2019 + U+2018 parses cleanly
			//    without executing injected code.
			keyless := keylessBootstrapScriptPS1(pub, buildConnectRemoteCmd(connectOpts{
				ps1:   true,
				shell: "foo\u2019;Write-Output('CANARY_KEYLESS');$null=\u2018bar",
			}))
			var psiArgLine string
			for _, line := range strings.Split(keyless, "\n") {
				if strings.Contains(line, "$psi.Arguments = ") {
					psiArgLine = line
					break
				}
			}
			if psiArgLine == "" {
				t.Fatalf("keylessBootstrapScriptPS1 missing $psi.Arguments line:\n%s", keyless)
			}
			evalScript := "$sshExtra = ''; $idArgs = ''; $psi = [pscustomobject]@{ Arguments = '' }\n" +
				psiArgLine + "\nWrite-Output 'EVAL_OK'\n"
			out, err = runUTF8PS(evalScript)
			if err != nil || !strings.Contains(out, "EVAL_OK") {
				t.Fatalf("keyless $psi.Arguments eval failed: %v\n%s", err, out)
			}
			for _, line := range strings.Split(out, "\n") {
				if strings.TrimSpace(line) == "CANARY_KEYLESS" {
					t.Fatalf("keyless smart-quote breakout executed!\nline: %s\noutput:\n%s", psiArgLine, out)
				}
			}
		})
	}
}

// TestWindowsPS1WildcardPathDownloadAndExecNoHijack verifies on live Windows
// PowerShell 5.1 (and PowerShell 7 when runnable) that:
//  1. HTTPS downloads via clientInstallScriptHTTPPS1 (WebClient) succeed on
//     bracketed/backtick/unclosed paths ("Alice[Work]", "Alice[Work",
//     "Back`Tick[1]") and never overwrite a wildcard-matching sibling "AliceW".
//  2. ps1RunClient executes the verified binary at "Alice[Work]\...\tunn.exe"
//     (and "Alice[Work", "Back`Tick[1]") instead of an unverified sibling
//     binary at "AliceW\...\tunn.exe".
func TestWindowsPS1WildcardPathDownloadAndExecNoHijack(t *testing.T) {
	t.Parallel()
	shells := discoverPowerShells(t)

	// Build two tiny distinct Windows executables:
	//   - verifiedTarget prints "VERIFIED_TARGET_OK"
	//   - evilSibling    prints "HIJACKED_SIBLING_EXEC"
	binBuildDir := t.TempDir()
	buildStub := func(name, marker string) []byte {
		src := filepath.Join(binBuildDir, name+".go")
		code := fmt.Sprintf("package main\nimport \"fmt\"\nfunc main() { fmt.Println(%q) }\n", marker)
		if err := os.WriteFile(src, []byte(code), 0o644); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(binBuildDir, name+".exe")
		cmd := exec.Command("go", "build", "-buildvcs=false", "-o", exe, src)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", name, err, out)
		}
		b, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	targetBytes := buildStub("target", "VERIFIED_TARGET_OK")
	siblingBytes := buildStub("sibling", "HIJACKED_SIBLING_EXEC")

	targetFilename := fmt.Sprintf("tunn-windows-%s.exe", runtime.GOARCH)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+targetFilename {
			_, _ = w.Write(targetBytes)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(ts.Close)

	cs := newClientSet()
	cs.addSum("windows/"+runtime.GOARCH, targetFilename, sha256Hex(targetBytes))
	pub := ParsePublic("tunn.sh")

	// Generate real bootstrapScriptPS1 (with HTTPS download + SHA-256 + ps1RunClient),
	// stripping only ps1PathSetup so this parallel test never touches HKCU\Environment.
	script := bootstrapScriptPS1(pub, cs, ts.URL, connectOpts{ps1: true})
	if !strings.Contains(script, ps1PathSetup) {
		t.Fatalf("bootstrapScriptPS1 did not embed ps1PathSetup")
	}
	scriptNoReg := strings.Replace(script, ps1PathSetup, "", 1)

	for _, sh := range shells {
		sh := sh
		t.Run(sh.name, func(t *testing.T) {
			for _, tc := range []struct {
				name        string
				profileDir  string
				withSibling bool
			}{
				{"bracketed_with_sibling_hijack_trap", "Alice[Work]", true},
				{"unclosed_bracket", "Alice[Work", false},
				{"backtick_and_bracket", "Back`Tick[1]", false},
			} {
				tc := tc
				t.Run(tc.name, func(t *testing.T) {
					root := t.TempDir()
					profile := filepath.Join(root, tc.profileDir)
					if err := os.MkdirAll(profile, 0o755); err != nil {
						t.Fatal(err)
					}

					var siblingBin string
					if tc.withSibling {
						sibCache := filepath.Join(root, "AliceW", ".cache", "tunn.sh")
						if err := os.MkdirAll(sibCache, 0o755); err != nil {
							t.Fatal(err)
						}
						siblingBin = filepath.Join(sibCache, "tunn.exe")
						if err := os.WriteFile(siblingBin, siblingBytes, 0o755); err != nil {
							t.Fatal(err)
						}
					}

					env := replaceEnv(os.Environ(), map[string]string{
						"USERPROFILE": profile,
						"HOME":        profile,
						"TUNN_CACHE":  "",
					})
					b64 := base64.StdEncoding.EncodeToString([]byte(scriptNoReg))
					out := runPS(t, sh.exe, env,
						"Set-StrictMode -Version Latest; [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('"+b64+"')) | Invoke-Expression")

					if strings.Contains(out, "HIJACKED_SIBLING_EXEC") {
						t.Fatalf("sibling binary AliceW was hijacked & executed!\noutput:\n%s", out)
					}
					if !strings.Contains(out, "VERIFIED_TARGET_OK") {
						t.Fatalf("verified target binary did not execute!\noutput:\n%s", out)
					}
					installed := filepath.Join(profile, ".cache", "tunn.sh", "tunn.exe")
					if _, err := os.Stat(installed); err != nil {
						t.Fatalf("expected downloaded target at %s: %v", installed, err)
					}
					if tc.withSibling {
						gotSib, err := os.ReadFile(siblingBin)
						if err != nil || string(gotSib) != string(siblingBytes) {
							t.Fatalf("sibling binary %s was modified or missing (err=%v)", siblingBin, err)
						}
					}
				})
			}
		})
	}
}
