//go:build windows

package muxer

import (
	"encoding/base64"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestWindowsPowerShell51ShellJoinNoInjection executes shellJoinFor outputs
// verbatim inside live Windows PowerShell 5.1 to verify that apostrophes,
// Unicode smart quotes (U+2018..U+201B), command-injection payloads,
// leading-dash flags, commas, and multiline prompts never break out of quotes
// or execute injected commands, and deliver the exact argv bytes intact.
func TestWindowsPowerShell51ShellJoinNoInjection(t *testing.T) {
	t.Parallel()
	psExe, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skipf("powershell.exe not on PATH: %v", err)
	}

	cases := []struct {
		name    string
		harness string
		prompt  string
	}{
		{"benign_apostrophe", "claude", "it's broken"},
		{"ps51_rce_payload", "claude", "x'; Write-Output CANARY_PS51_RCE #"},
		{"smart_quote_u2018_rce", "claude", "x\u2018; Write-Output CANARY_SMART_RCE #"},
		{"smart_quote_u2019_rce", "claude", "x\u2019; Write-Output CANARY_SMART_RCE #"},
		{"smart_quote_u201a_rce", "claude", "x\u201a; Write-Output CANARY_SMART_RCE #"},
		{"smart_quote_u201b_rce", "claude", "x\u201b; Write-Output CANARY_SMART_RCE #"},
		{"subexpr_and_backtick", "claude", "$(Write-Output CANARY_SUBEXPR) `id` $env:USERNAME"},
		{"opencode_leading_dash", "opencode", "--help"},
		{"opencode_flag_with_comma_and_quotes", "opencode", "-p 'hello',world"},
		{"agy_equals_and_newline", "antigravity", "a=b c\nd"},
		{"multiline_prompt", "codex", "line 1\nline 2"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			argv, err := harnessCommand(tc.harness, tc.prompt)
			if err != nil {
				t.Fatalf("harnessCommand(%q, %q): %v", tc.harness, tc.prompt, err)
			}
			joined, err := shellJoinFor(argv, "powershell.exe")
			if err != nil {
				t.Fatalf("shellJoinFor(%#v, powershell.exe): %v", argv, err)
			}

			// Define a probe function matching argv[0] that emits JSON-encoded
			// Base64 strings for every received argument so stdout stays pure
			// ASCII regardless of console code page, and verify zero injected
			// lines appear outside the JSON payload.
			script := "[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)\n" +
				"function " + argv[0] + " {\n" +
				"  $enc = @($args | ForEach-Object { [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes([string]$_)) })\n" +
				"  Write-Output ('PROBE_JSON=' + (ConvertTo-Json -Compress -InputObject $enc))\n" +
				"}\n" +
				joined + "\n"

			b64 := base64.StdEncoding.EncodeToString([]byte(script))
			cmd := exec.Command(psExe, "-NoProfile", "-NonInteractive", "-Command",
				"[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('"+b64+"')) | Invoke-Expression")
			outBytes, err := cmd.CombinedOutput()
			out := string(outBytes)
			if err != nil {
				t.Fatalf("powershell.exe failed on %q: %v\noutput:\n%s", joined, err, out)
			}
			for _, canary := range []string{"CANARY_PS51_RCE", "CANARY_SMART_RCE", "CANARY_SUBEXPR"} {
				if strings.Contains(out, canary) {
					t.Fatalf("injected canary %q executed!\njoined=%q\noutput:\n%s", canary, joined, out)
				}
			}

			lines := strings.Split(strings.TrimSpace(out), "\n")
			if len(lines) != 1 || !strings.HasPrefix(strings.TrimSpace(lines[0]), "PROBE_JSON=") {
				t.Fatalf("unexpected stdout lines (possible extra executed command):\n%s", out)
			}
			rawJSON := strings.TrimPrefix(strings.TrimSpace(lines[0]), "PROBE_JSON=")
			var b64Args []string
			if err := json.Unmarshal([]byte(rawJSON), &b64Args); err != nil {
				t.Fatalf("unmarshal PROBE_JSON %q: %v", rawJSON, err)
			}
			gotArgs := make([]string, len(b64Args))
			for i, b := range b64Args {
				dec, err := base64.StdEncoding.DecodeString(b)
				if err != nil {
					t.Fatalf("decode arg[%d]: %v", i, err)
				}
				gotArgs[i] = string(dec)
			}
			wantArgs := argv[1:]
			if !slices.Equal(gotArgs, wantArgs) {
				t.Fatalf("received args = %#v, want %#v (joined=%q)", gotArgs, wantArgs, joined)
			}
		})
	}
}

// TestWindowsCmdExeShellJoinFailsClosedAndSafeBenign verifies that cmd.exe
// injection payloads fail closed in shellJoinFor and that benign quoted args
// execute without command injection in live cmd.exe.
func TestWindowsCmdExeShellJoinFailsClosedAndSafeBenign(t *testing.T) {
	t.Parallel()
	for _, payload := range []string{
		"fix build & echo CANARY_CMD_RCE",
		"fix build | echo CANARY_CMD_RCE",
		"check %COMSPEC%",
		"check !PATH!",
		`say "hi" & calc`,
		"line 1\n& echo CANARY_CMD_RCE",
	} {
		argv, err := harnessCommand("claude", payload)
		if err != nil {
			t.Fatalf("harnessCommand(%q): %v", payload, err)
		}
		if joined, err := shellJoinFor(argv, `C:\Windows\system32\cmd.exe`); err == nil {
			t.Errorf("shellJoinFor(%q, cmd.exe) unexpectedly succeeded as %q", payload, joined)
		}
	}

	argv, err := harnessCommand("claude", "it's broken")
	if err != nil {
		t.Fatal(err)
	}
	joined, err := shellJoinFor(argv, "cmd.exe")
	if err != nil {
		t.Fatalf("shellJoinFor(benign, cmd.exe): %v", err)
	}
	if joined != `claude -- "it's broken"` {
		t.Fatalf("joined = %q, want %q", joined, `claude -- "it's broken"`)
	}
}
