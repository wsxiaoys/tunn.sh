package server

import (
	"strings"
	"testing"
)

func TestPSQEscapesUnicodeSmartSingleQuotes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"ascii", "it's", "'it''s'"},
		{"left_u2018", "a\u2018b", "'a\u2018\u2018b'"},
		{"right_u2019", "a\u2019b", "'a\u2019\u2019b'"},
		{"low9_u201a", "a\u201Ab", "'a\u201A\u201Ab'"},
		{"highrev9_u201b", "a\u201Bb", "'a\u201B\u201Bb'"},
		{"mixed_payload", "x'\u2018\u2019\u201A\u201B);Write-Output 1337", "'x''\u2018\u2018\u2019\u2019\u201A\u201A\u201B\u201B);Write-Output 1337'"},
	}
	for _, tc := range cases {
		if got := psq(tc.in); got != tc.want {
			t.Errorf("psq(%s: %q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}

	pub := ParsePublic("tunn.sh")
	errLine := connectErrorLine("tunn.sh: unknown connect flag --x\u2019);Write-Output(1337)", true, 2)
	if !strings.Contains(errLine, "\u2019\u2019") {
		t.Errorf("connectErrorLine did not escape U+2019:\n%s", errLine)
	}
	keyless := keylessBootstrapScriptPS1(pub, buildConnectRemoteCmd(connectOpts{ps1: true, shell: "foo\u2019;Write-Output 42"}))
	if !strings.Contains(keyless, "\u2019\u2019") {
		t.Errorf("keylessBootstrapScriptPS1 did not escape U+2019:\n%s", keyless)
	}
}

func TestPS1WildcardHardeningStructure(t *testing.T) {
	t.Parallel()
	cs := newClientSet()
	cs.addSum("windows/amd64", "tunn-windows-amd64.exe", strings.Repeat("a", 64))
	pub := ParsePublic("tunn.sh")

	for name, script := range map[string]string{
		"bootstrap-https": bootstrapScriptPS1(pub, cs, "https://releases.example.com/v1", connectOpts{ps1: true}),
		"install-https":   installSnippetPS1(pub, cs, "https://releases.example.com/v1"),
		"install-http":    installSnippetHTTPPS1(pub, cs, "", "https://tunn.sh"),
	} {
		if strings.Contains(script, "Invoke-WebRequest") {
			t.Errorf("%s must not use Invoke-WebRequest -OutFile (PS 5.1 wildcard bug)", name)
		}
		assertContainsAll(t, name, script,
			"[Net.ServicePointManager]::SecurityProtocol",
			"New-Object System.Net.WebClient",
			"$wc.DownloadFile($url, $tmp)",
			"if ($null -ne $wc) { $wc.Dispose() }",
			"$PSVersionTable.PSVersion.Major -lt 6",
			"[Management.Automation.WildcardPattern]::Escape($bin)",
			"& $runBin ",
		)
	}
}
