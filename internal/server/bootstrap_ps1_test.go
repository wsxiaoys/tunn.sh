package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPS1UpgradeScriptStructure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	amd64Bin := filepath.Join(dir, "tunn-windows-amd64.exe")
	arm64Bin := filepath.Join(dir, "tunn-windows-arm64.exe")
	for _, p := range []string{amd64Bin, arm64Bin} {
		if err := os.WriteFile(p, []byte("bin-"+filepath.Base(p)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cs := newClientSet()
	cs.add("windows/amd64", amd64Bin)
	cs.add("windows/arm64", arm64Bin)

	pub := ParsePublic("example.com:2222")
	cases := []struct {
		name   string
		script string
	}{
		{
			name:   "bootstrap-ssh",
			script: bootstrapScriptPS1(pub, cs, "", connectOpts{ps1: true}),
		},
		{
			name:   "bootstrap-https",
			script: bootstrapScriptPS1(pub, cs, "https://releases.example.com/v1", connectOpts{ps1: true}),
		},
		{
			name:   "install-ssh",
			script: installSnippetPS1(pub, cs, ""),
		},
		{
			name:   "install-https",
			script: installSnippetPS1(pub, cs, "https://releases.example.com/v1"),
		},
		{
			name:   "install-http-endpoint",
			script: installSnippetHTTPPS1(pub, cs, "", "https://tunn.sh"),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			s := tc.script

			// Must never use the fixed "$bin.old" backup target.
			if strings.Contains(s, `$bak = "$bin.old"`) {
				t.Errorf("%s contains fixed backup assignment $bak = \"$bin.old\":\n%s", tc.name, s)
			}

			// Must use per-PID unique backup target and best-effort .old* cleanup.
			for _, want := range []string{
				`$bak = "$bin.old.$PID"`,
				"could not move locked $bin aside:",
				"could not move new binary into ${bin}:",
				".old*",
				"could not replace tunn.exe",
				"could not fetch the tunn client",
				"$got = Get-TunnSha256 $tmp",
				"$need = $false",
				"failed to upgrade tunn.exe",
				"checksum mismatch for tunn client; $fallbackMsg",
			} {
				if !strings.Contains(s, want) {
					t.Errorf("%s missing %q:\n%s", tc.name, want, s)
				}
			}

			// Verify+install block must be outside the fetch try/catch:
			// fetch error handling appears BEFORE the verify+install block,
			// and replace error handling appears AFTER it.
			fetchErrIdx := strings.Index(s, "could not fetch the tunn client")
			installIdx := strings.Index(s, "$got = Get-TunnSha256 $tmp")
			replaceErrIdx := strings.Index(s, "could not replace tunn.exe")
			if !(fetchErrIdx >= 0 && installIdx > fetchErrIdx && replaceErrIdx > installIdx) {
				t.Errorf("%s ordering invalid: fetchErrIdx=%d installIdx=%d replaceErrIdx=%d\n%s",
					tc.name, fetchErrIdx, installIdx, replaceErrIdx, s)
			}

			// Stale-binary upgrade guard must appear before invoking & $bin.
			guardIdx := strings.Index(s, "failed to upgrade tunn.exe")
			execIdx := strings.Index(s, "& $bin ")
			if !(guardIdx >= 0 && execIdx > guardIdx) {
				t.Errorf("%s upgrade guard must precede & $bin execution: guardIdx=%d execIdx=%d\n%s",
					tc.name, guardIdx, execIdx, s)
			}
		})
	}
}
