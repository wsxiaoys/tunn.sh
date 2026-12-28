// The agent skill (M12) is served by the server and installed on every
// connect; these tests prove the installed skill still describes the real
// CLI, that a non-node admin key is served the same skill, and that the
// managed ssh-config block makes the short form work.
package integration

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestSkillAndInstallers checks the agent skill (M12), the skill and ssh-config
// installers, and the managed ssh-config block (M8) against one shared mesh.
func TestSkillAndInstallers(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	m.connect("gpu")
	m.connect("mac")

	// Parses the shell commands out of the served skill and runs them against
	// the throwaway room: a renamed or removed command fails CI instead of
	// leaving the skill wrong (M12).
	t.Run("agent_skill", func(t *testing.T) {
		home := filepath.Join(m.dir, "home-mac")
		skillPath := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")
		b, err := os.ReadFile(skillPath)
		if err != nil {
			t.Fatalf("skill not installed at %s: %v", skillPath, err)
		}
		skill := string(b)
		if !strings.Contains(skill, "test-room-01") {
			t.Errorf("skill does not name the room:\n%s", skill)
		}
		if !strings.Contains(skill, "metadata:\n  managed-by: tunn.sh") {
			t.Errorf("skill has no managed-by marker:\n%s", skill)
		}
		// A fresh HOME has no ~/.claude, so connect must not create one.
		if _, err := os.Stat(filepath.Join(home, ".claude")); err == nil {
			t.Error("connect created ~/.claude in a fresh home")
		}

		cmds := skillCommands(skill)
		if len(cmds) < 6 {
			t.Fatalf("parsed %d skill commands: %v", len(cmds), cmds)
		}
		for _, c := range cmds {
			m.runSkillCommand(t, "mac", home, c)
		}
	})

	// A machine that is not a node (no tunn binary, so `connect` never runs)
	// copies the room's agent skill from the server over SFTP/SCP:
	// `mkdir -p ~/.agents/skills && scp -r skills@tunn.sh:tunn ~/.agents/skills/`.
	// A node installs the same skill locally from its room ID, so its copy
	// matches the served one byte for byte (M12).
	t.Run("skill_scp", func(t *testing.T) {
		// 1. Default scp -r (SFTP mode) as admin (room device, not a node).
		r := m.runHome("admin", "sh", "", "-c", "mkdir -p ~/.agents/skills && scp -r skills@tunn.sh:tunn ~/.agents/skills/")
		if r.code != 0 {
			t.Fatalf("scp -r skill: %+v", r)
		}
		served, err := os.ReadFile(filepath.Join(m.dir, "home-admin", ".agents", "skills", "tunn", "SKILL.md"))
		if err != nil {
			t.Fatalf("served skill not copied: %v", err)
		}
		if !strings.Contains(string(served), "test-room-01") {
			t.Errorf("served skill does not name the room:\n%s", served)
		}
		installed, err := os.ReadFile(filepath.Join(m.dir, "home-mac", ".agents", "skills", "tunn", "SKILL.md"))
		if err != nil {
			t.Fatalf("node skill not installed: %v", err)
		}
		if string(installed) != string(served) {
			t.Errorf("node's installed skill differs from the served one:\n--- node ---\n%s\n--- served ---\n%s", installed, served)
		}

		// 2. Idempotent re-run into existing ~/.agents/skills/.
		r = m.runHome("admin", "sh", "", "-c", "scp -r skills@tunn.sh:tunn ~/.agents/skills/")
		if r.code != 0 {
			t.Fatalf("idempotent scp -r re-run: %+v", r)
		}
		again, err := os.ReadFile(filepath.Join(m.dir, "home-admin", ".agents", "skills", "tunn", "SKILL.md"))
		if err != nil || string(again) != string(served) {
			t.Fatalf("idempotent re-run corrupted SKILL.md: err=%v", err)
		}

		// 3. Legacy SCP protocol mode (`scp -O -r`).
		r = m.runHome("admin", "sh", "", "-c", "mkdir -p ~/.agents/skills-legacy && scp -O -r skills@tunn.sh:tunn ~/.agents/skills-legacy/")
		if r.code != 0 {
			t.Fatalf("scp -O -r skill: %+v", r)
		}
		legacy, err := os.ReadFile(filepath.Join(m.dir, "home-admin", ".agents", "skills-legacy", "tunn", "SKILL.md"))
		if err != nil {
			t.Fatalf("legacy scp skill not copied: %v", err)
		}
		if string(legacy) != string(served) {
			t.Errorf("legacy scp skill differs from SFTP copy")
		}

		// 4. Non-room key (stranger) is refused.
		r = m.runHome("stranger", "sh", "", "-c", "mkdir -p ~/.agents/skills && scp -r skills@tunn.sh:tunn ~/.agents/skills/")
		if r.code == 0 || !strings.Contains(r.stderr, "not in a room") {
			t.Errorf("stranger scp = %+v, want non-zero with 'not in a room'", r)
		}

		// 5. Paired app key (browser) can also copy the read-only skill.
		browserSkills := filepath.Join(m.dir, "home-browser", ".agents", "skills")
		if err := os.RemoveAll(browserSkills); err != nil {
			t.Fatalf("clean browser skills dir: %v", err)
		}
		r = m.runHome("browser", "sh", "", "-c", "mkdir -p ~/.agents/skills && scp -r skills@tunn.sh:tunn ~/.agents/skills/")
		if r.code != 0 || r.stderr != "" {
			t.Fatalf("paired app scp = %+v, want exit 0 with empty stderr", r)
		}
		appSkill, err := os.ReadFile(filepath.Join(browserSkills, "tunn", "SKILL.md"))
		if err != nil {
			t.Fatalf("paired app skill not copied: %v", err)
		}
		if string(appSkill) != string(served) {
			t.Errorf("paired app skill differs from SFTP copy")
		}
	})

	// A machine that is not a node (no tunn binary, so `connect` never runs)
	// installs the same block from the server: `ssh tunn.sh install | sh`,
	// after which the short form works from the block alone.
	t.Run("ssh_config_installer", func(t *testing.T) {
		// A fresh identity with its own HOME, no managed block, no tunn binary.
		home := filepath.Join(m.dir, "home-fresh")
		if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(home, "bin"), 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(home, ".ssh", "config")
		os.WriteFile(cfg, []byte(fmt.Sprintf(`Host tunn.sh
  HostName 127.0.0.1
  Port %d
Host *
  IdentityFile %s
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  BatchMode yes
`, m.port, filepath.Join(m.dir, "admin"))), 0o600)
		real, err := exec.LookPath("ssh")
		if err != nil {
			t.Fatal(err)
		}
		wrapper := "#!/bin/sh\nexec " + real + " -F '" + cfg + "' \"$@\"\n"
		if err := os.WriteFile(filepath.Join(home, "bin", "ssh"), []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}

		// Install the block with the served snippet, run by the caller's shell.
		r := m.runHome("fresh", "sh", "", "-c", "ssh tunn.sh install | sh")
		if r.code != 0 || !strings.Contains(r.stderr, "installed tunn") {
			t.Fatalf("install: %+v", r)
		}
		b, _ := os.ReadFile(cfg)
		if !strings.Contains(string(b), "Include ") || !strings.Contains(string(b), "config.d/tunn.conf") {
			t.Fatalf("installer did not add Include line:\n%s", string(b))
		}
		incPath := filepath.Join(home, ".ssh", "config.d", "tunn.conf")
		ib, err := os.ReadFile(incPath)
		if err != nil {
			t.Fatalf("read include file: %v", err)
		}
		got := string(ib)
		for _, want := range []string{"# >>> tunn.sh connect (managed) >>>", "Host *.tunn", "ProxyCommand ~/.local/bin/tunn dial -- %h %p"} {
			if !strings.Contains(got, want) {
				t.Fatalf("installer did not write %q:\n%s", want, got)
			}
		}
		// The included file must not pin an identity (Host * in ~/.ssh/config does).
		if strings.Contains(got, "IdentityFile") {
			t.Errorf("installer pinned an identity in the managed config:\n%s", got)
		}
		// The installer also puts the fetched client on PATH: ~/.local/bin/tunn
		// points at the stable cache path.
		cache := filepath.Join(home, ".cache", "tunn.sh", "tunn")
		if target, err := os.Readlink(filepath.Join(home, ".local", "bin", "tunn")); err != nil || target != cache {
			t.Fatalf("installer did not link tunn on PATH: %q, %v; want -> %s", target, err, cache)
		}
		// The short form now works from the block alone, including ssh:// URIs.
		if r := m.runHome("fresh", "sh", "", "-c", "ssh gpu.tunn 'echo fresh-ok'"); r.code != 0 || !strings.Contains(r.stdout, "fresh-ok") {
			t.Fatalf("ssh gpu.tunn after install: %+v", r)
		}
		if r := m.runHome("fresh", "sh", "", "-c", "ssh ssh://gpu.tunn 'echo uri-ok'"); r.code != 0 || !strings.Contains(r.stdout, "uri-ok") {
			t.Fatalf("ssh ssh://gpu.tunn after install: %+v", r)
		}
	})

	// Checks the managed block `tunn connect` writes: it pins the node's
	// identity, backs the file up, is idempotent, and makes the short
	// `ssh <name>.tunn` form work from ~/.ssh/config alone (M8).
	t.Run("identity_ssh_config", func(t *testing.T) {
		cfgPath := filepath.Join(m.dir, "home-mac", ".ssh", "config")
		b, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "Include ") || !strings.Contains(string(b), "config.d/tunn.conf") {
			t.Errorf("~/.ssh/config missing Include line:\n%s", b)
		}
		incPath := filepath.Join(m.dir, "home-mac", ".ssh", "config.d", "tunn.conf")
		ib, err := os.ReadFile(incPath)
		if err != nil {
			t.Fatal(err)
		}
		inc := string(ib)
		for _, want := range []string{
			">>> tunn.sh connect (managed) >>>",
			"Host *.tunn",
			"ProxyCommand ~/.local/bin/tunn dial -- %h %p",
			"  IdentityFile " + filepath.Join(m.dir, "mac"),
		} {
			if !strings.Contains(inc, want) {
				t.Errorf("managed config missing %q:\n%s", want, inc)
			}
		}
		if _, err := os.Stat(cfgPath + ".tunn.bak"); err != nil {
			t.Errorf("no backup of the original config: %v", err)
		}
		// The short form works with only ~/.ssh/config (no -J, no -F).
		if r := m.runHome("mac", "sh", "", "-c", "ssh gpu.tunn 'echo alias-ok'"); r.code != 0 || !strings.Contains(r.stdout, "alias-ok") {
			t.Fatalf("ssh gpu.tunn: %+v", r)
		}
		// Idempotent, and harmless while the node is up: a reconnect is refused by
		// the running node's single-instance lock (exit 0, reported on stderr) but
		// still rewrites the managed config — exactly one Include, and the node is
		// left running.
		res, output := m.refusedConnect("mac")
		if res.code != connectDeclined {
			t.Fatalf("reconnect: code %d, want %d:\n%s", res.code, connectDeclined, output)
		}
		b2, _ := os.ReadFile(cfgPath)
		if n := strings.Count(string(b2), "config.d/tunn.conf"); n != 1 {
			t.Fatalf("%d Include lines after a refused reconnect:\n%s", n, b2)
		}
		ib2, _ := os.ReadFile(incPath)
		if n := strings.Count(string(ib2), ">>> tunn.sh connect (managed) >>>"); n != 1 {
			t.Fatalf("%d managed blocks after a refused reconnect:\n%s", n, ib2)
		}
		if r := m.runHome("mac", "sh", "", "-c", "ssh gpu.tunn 'echo alias-ok'"); r.code != 0 || !strings.Contains(r.stdout, "alias-ok") {
			t.Fatalf("ssh gpu.tunn after a refused reconnect: %+v", r)
		}
	})
}

// skillCommands extracts the commands from the ```sh blocks of the skill.
func skillCommands(md string) []string {
	var cmds []string
	inFence := false
	for _, line := range strings.Split(md, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") {
			if inFence {
				inFence = false
			} else if strings.TrimSpace(t[3:]) == "sh" {
				inFence = true
			}
			continue
		}
		if inFence && t != "" && !strings.HasPrefix(t, "#") {
			cmds = append(cmds, t)
		}
	}
	return cmds
}

// runSkillCommand substitutes the skill's placeholders with this room's and
// runs the command exactly as written.
func (m *mesh) runSkillCommand(t *testing.T, id, home, line string) {
	t.Helper()
	switch {
	case strings.HasPrefix(line, "ssh tunn.sh info"):
		r := m.runHome(id, "sh", "", "-c", line)
		if r.code != 0 || !strings.Contains(r.stdout, "test-room-01") || !strings.Contains(r.stdout, "gpu: training") {
			t.Errorf("skill %q: %+v", line, r)
		}
	case strings.HasPrefix(line, "ssh <name>.tunn") && strings.Contains(line, "<cmd>"):
		run := strings.ReplaceAll(line, "<name>.tunn", "gpu.tunn")
		run = strings.ReplaceAll(run, "<cmd>", "echo tunn-skill-ok")
		if r := m.runHome(id, "sh", "", "-c", run); r.code != 0 || !strings.Contains(r.stdout, "tunn-skill-ok") {
			t.Errorf("skill %q: %+v", line, r)
		}
	case strings.HasPrefix(line, "ssh <name>.tunn '"):
		run := strings.ReplaceAll(line, "<name>.tunn", "gpu.tunn")
		if r := m.runHome(id, "sh", "", "-c", run); r.code != 0 || !strings.Contains(r.stdout, "gpu: training") {
			t.Errorf("skill %q: %+v", line, r)
		}
	case strings.HasPrefix(line, "ssh <name>.tunn"):
		run := strings.ReplaceAll(line, "<name>.tunn", "gpu.tunn") + " -tt"
		if r := m.runHome(id, "sh", "echo tunn-login-ok\nexit\n", "-c", run); r.code != 0 || !strings.Contains(r.stdout, "tunn-login-ok") {
			t.Errorf("skill %q: %+v", line, r)
		}
	case strings.HasPrefix(line, "scp"):
		src := filepath.Join(m.dir, "skill-src")
		if err := os.WriteFile(src, []byte("skill"), 0o600); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(home, "work")
		if err := os.MkdirAll(dst, 0o700); err != nil {
			t.Fatal(err)
		}
		run := strings.Replace(line, "./file", src, 1)
		run = strings.Replace(run, "<name>.tunn:~/work/", "gpu.tunn:"+dst+"/", 1)
		if r := m.runHome(id, "sh", "", "-c", run); r.code != 0 {
			t.Fatalf("skill %q: %+v", line, r)
		}
		if b, _ := os.ReadFile(filepath.Join(dst, "skill-src")); string(b) != "skill" {
			t.Errorf("skill %q did not copy the file", line)
		}
	case strings.HasPrefix(line, "rsync"):
		if _, err := exec.LookPath("rsync"); err != nil {
			return
		}
		src := filepath.Join(m.dir, "skill-tree")
		if err := os.MkdirAll(src, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "f"), []byte("r"), 0o600); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(home, "tree")
		// rsync can stall on a prompt or a half-open connection; bound its I/O
		// and force the ssh transport non-interactive. The harness PATH wrapper
		// supplies -F <cfg>, so the managed block under test is unchanged.
		run := strings.Replace(line, "rsync ",
			"rsync --timeout=30 -e 'ssh -o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10' ", 1)
		run = strings.Replace(run, "./dir/", src+"/", 1)
		run = strings.Replace(run, "<name>.tunn:~/work/dir/", "gpu.tunn:"+dst+"/", 1)
		if r := m.runHome(id, "sh", "", "-c", run); r.code != 0 {
			t.Fatalf("skill %q: %+v", line, r)
		}
		if b, _ := os.ReadFile(filepath.Join(dst, "f")); string(b) != "r" {
			t.Errorf("skill %q did not sync the dir", line)
		}
	case strings.Contains(line, "-N -L"):
		m.runSkillForward(t, id, home, line)
	default:
		t.Errorf("unhandled skill command %q", line)
	}
}

// runSkillForward runs the skill's `-L` command and checks the forward
// really reaches a loopback service on the node.
func (m *mesh) runSkillForward(t *testing.T, id, home, line string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			io.WriteString(c, "skill-forward-ok")
			c.Close()
		}
	}()
	remotePort := ln.Addr().(*net.TCPAddr).Port
	localPort := freePort(t)
	run := strings.ReplaceAll(line, "<name>.tunn", "gpu.tunn")
	// The skill uses the same port on both ends; give the local side its own
	// so it does not clash with the listener standing in for the node.
	run = strings.Replace(run, "<port>", strconv.Itoa(localPort), 1)
	run = strings.Replace(run, "<port>", strconv.Itoa(remotePort), 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := boundedCmd(ctx, "sh", "-c", run)
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+filepath.Join(home, "bin")+":"+os.Getenv("PATH"))
	var errb syncBuf
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()

	var lastErr error
	tryForward := func() bool {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", localPort))
		lastErr = err
		if err == nil {
			b, _ := io.ReadAll(c)
			c.Close()
			if strings.Contains(string(b), "skill-forward-ok") {
				return true
			}
		}
		return false
	}
	if tryForward() {
		return
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if tryForward() {
				return
			}
		case <-timer.C:
			if tryForward() {
				return
			}
			t.Fatalf("skill %q: forward never worked: %v\n%s", line, lastErr, errb.String())
		}
	}
}
