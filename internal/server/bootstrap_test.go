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
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn-linux-amd64")
	os.WriteFile(bin, []byte("bin"), 0o755)
	cs := newClientSet()
	cs.add("linux/amd64", bin)
	s := bootstrapScript(ParsePublic("example.com:2222"), cs, true)
	for _, want := range []string{
		`'linux/amd64') sum=` + cs.byPlatform["linux/amd64"].sum(),
		`download "$platform" </dev/null`,
		"--server 'example.com:2222' --daemon", `"$cache/tunn"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script missing %q:\n%s", want, s)
		}
	}
	cs.add("darwin/arm64", bin)
	multi := bootstrapScript(ParsePublic("example.com:2222"), cs, false)
	for _, want := range []string{
		`'darwin/arm64') sum=`, `'linux/amd64') sum=`,
		`available: darwin/arm64, linux/amd64`, `download "$platform" </dev/null`,
	} {
		if !strings.Contains(multi, want) {
			t.Errorf("multi-platform script missing %q:\n%s", want, multi)
		}
	}
	missing := bootstrapScript(ParsePublic("tunn.sh"), newClientSet(), false)
	for _, script := range []string{s, multi, missing, deniedScript(ParsePublic("tunn.sh"), "ssh-ed25519 AAAA")} {
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("sh -n: %v\n%s\n%s", err, out, script)
		}
	}
}

func TestLoadClientSet(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"tunn-linux-amd64", "tunn-linux-arm64", "tunn-darwin-arm64",
		"SHA256SUMS", "tunn.sh-linux-amd64", "tunn-linux-amd64.sha256",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cs, err := loadClientSet("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cs.list(), "darwin/arm64, linux/amd64, linux/arm64"; got != want {
		t.Fatalf("platforms = %q, want %q", got, want)
	}
	if _, err := loadClientSet("", filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing clients dir should fail")
	}
}
