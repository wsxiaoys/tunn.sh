package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/server"
)

// TestKnownHosts verifies end-to-end automatic managed known_hosts pinning
// with a real OpenSSH client running under StrictHostKeyChecking=yes and
// BatchMode=yes:
//
//  1. On first connect with a fresh empty TUNN_DATA (no pre-populated
//     known_hosts), `tunn dial` learns gpu.tunn's Ed25519 host key over
//     authenticated signaling and pins it in $TUNN_DATA/known_hosts before
//     OpenSSH reads the SSH banner, so ssh succeeds without prompting.
//  2. If $TUNN_DATA/known_hosts already pins a different Ed25519 key for
//     gpu.tunn, `tunn dial` refuses to overwrite it and OpenSSH fails closed
//     with "Host key verification failed".
func TestKnownHosts(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	home := filepath.Join(m.dir, "kh-caller")
	dataDir := filepath.Join(m.dir, "kh-data")
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	khPath := filepath.Join(dataDir, "known_hosts")
	cfgPath := filepath.Join(home, ".ssh", "config")
	cfg := fmt.Sprintf(`Host tunn.sh
  HostName 127.0.0.1
  Port %d
  IdentityFile %s
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  BatchMode yes
Host *.tunn
  ProxyCommand %s dial --relay tunn.sh -- %%h %%p
  ServerAliveInterval 0
  UserKnownHostsFile %s
  IdentityFile %s
  IdentitiesOnly yes
  StrictHostKeyChecking yes
  BatchMode yes
`, m.callerPort, m.adminKey, clientBin, khPath, m.adminKey)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	realSSH, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nexec " + realSSH + " -F '" + cfgPath + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(home, "bin", "ssh"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}

	runSSH := func() result {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		c := boundedCmd(ctx, realSSH, "-F", cfgPath, "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "gpu.tunn", "echo", "ok")
		c.Env = append(os.Environ(),
			"HOME="+home,
			"PATH="+filepath.Join(home, "bin")+":"+os.Getenv("PATH"),
			"TUNN_DATA="+dataDir,
			"TUNN_CACHE=",
			"XDG_RUNTIME_DIR="+m.runtimeDir(),
			"TUNN_SIGNAL_IDLE=60s",
			"TUNN_SSH_443=off",
			"TUNN_STUN=off",
			"TUNN_STUN_SECONDARY=off",
		)
		var out, errb bytes.Buffer
		c.Stdout, c.Stderr = &out, &errb
		return finish(t, c, "ssh", []string{"gpu.tunn", "echo", "ok"}, &out, &errb)
	}

	// 1. First connect with no known_hosts file succeeds without prompting.
	if _, err := os.Stat(khPath); !os.IsNotExist(err) {
		t.Fatalf("known_hosts already exists before first connect: %v", err)
	}
	r1 := runSSH()
	if r1.code != 0 || strings.TrimSpace(r1.stdout) != "ok" {
		t.Fatalf("first connect failed: %+v", r1)
	}
	khBytes, err := os.ReadFile(khPath)
	if err != nil {
		t.Fatalf("read known_hosts after first connect: %v", err)
	}
	if !strings.Contains(string(khBytes), "gpu.tunn ssh-ed25519 ") {
		t.Fatalf("known_hosts missing gpu.tunn ed25519 pin:\n%s", string(khBytes))
	}

	// 2. Replace known_hosts with a different Ed25519 key for gpu.tunn and
	// verify ssh fails closed and does NOT overwrite the pinned key.
	wrongPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wrongSSHPub, err := ssh.NewPublicKey(wrongPub)
	if err != nil {
		t.Fatal(err)
	}
	wrongContent := "gpu.tunn " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(wrongSSHPub))) + "\n"
	if err := os.WriteFile(khPath, []byte(wrongContent), 0o600); err != nil {
		t.Fatal(err)
	}

	r2 := runSSH()
	if r2.code == 0 {
		t.Fatalf("expected mismatch connect to fail, got success: %+v", r2)
	}
	if !strings.Contains(r2.stderr, "Host key verification failed") {
		t.Fatalf("expected Host key verification failed in stderr, got:\n%s", r2.stderr)
	}
	afterBytes, err := os.ReadFile(khPath)
	if err != nil {
		t.Fatalf("read known_hosts after mismatch: %v", err)
	}
	if string(afterBytes) != wrongContent {
		t.Fatalf("known_hosts was modified on mismatch:\ngot:  %q\nwant: %q", string(afterBytes), wrongContent)
	}
}
