package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublic(t *testing.T) {
	for in, want := range map[string][2]string{
		"tunn.sh":        {"tunn.sh", "ssh tunn.sh"},
		"tunn.sh:22":     {"tunn.sh", "ssh tunn.sh"},
		"localhost:2222": {"localhost:2222", "ssh -p 2222 localhost"},
	} {
		p := ParsePublic(in)
		if p.Jump() != want[0] || p.SSH() != want[1] {
			t.Errorf("%s: jump %q ssh %q", in, p.Jump(), p.SSH())
		}
	}
}

func TestBootstrapScript(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "tunn")
	os.WriteFile(bin, []byte("bin"), 0o755)
	c := &client{path: bin, platform: "linux/amd64"}
	s := bootstrapScript(ParsePublic("example.com:2222"), c, true)
	for _, want := range []string{
		`!= 'linux/amd64'`, "sum=" + c.sum(), "-p 2222 example.com download </dev/null",
		"--server 'example.com:2222' --daemon", `"$cache/tunn"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script missing %q:\n%s", want, s)
		}
	}
	missing := bootstrapScript(ParsePublic("tunn.sh"), &client{path: "/nonexistent"}, false)
	for _, script := range []string{s, missing, deniedScript(ParsePublic("tunn.sh"), "ssh-ed25519 AAAA")} {
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("sh -n: %v\n%s\n%s", err, out, script)
		}
	}
}
