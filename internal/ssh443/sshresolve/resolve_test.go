package sshresolve

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"tunn.sh/internal/ssh443"
)

func TestExpandHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	if got, want := expandHome("~"), home; got != want {
		t.Errorf("expandHome(~) = %q, want %q", got, want)
	}
	if got, want := expandHome("~/.ssh/id_ed25519"), filepath.Join(home, ".ssh", "id_ed25519"); got != want {
		t.Errorf("expandHome(~/.ssh/id_ed25519) = %q, want %q", got, want)
	}
	if got, want := expandHome(`~\.ssh\id_ed25519`), filepath.Join(home, ".ssh", "id_ed25519"); got != want {
		t.Errorf(`expandHome(~\.ssh\id_ed25519) = %q, want %q`, got, want)
	}
	if got, want := expandHome("/abs/key"), "/abs/key"; got != want {
		t.Errorf("expandHome(/abs/key) = %q, want %q", got, want)
	}
}

func TestBuildSSHGArgs(t *testing.T) {
	cases := []struct {
		name     string
		sshCmd   []string
		relay    string
		wantBin  string
		wantArgs []string
	}{
		{
			name:     "default ssh bare host",
			sshCmd:   nil,
			relay:    "tunn.sh",
			wantBin:  "ssh",
			wantArgs: []string{"-G", "tunn.sh"},
		},
		{
			name:     "host with default port 22 omits -p",
			sshCmd:   nil,
			relay:    "tunn.sh:22",
			wantBin:  "ssh",
			wantArgs: []string{"-G", "tunn.sh"},
		},
		{
			name:     "host with custom port passes -p",
			sshCmd:   nil,
			relay:    "relay.example.com:2222",
			wantBin:  "ssh",
			wantArgs: []string{"-G", "-p", "2222", "relay.example.com"},
		},
		{
			name:     "multi-token sshCmd with host:port",
			sshCmd:   []string{"/usr/bin/ssh", "-F", "/tmp/custom_config", "-o", "LogLevel=ERROR"},
			relay:    "127.0.0.1:2202",
			wantBin:  "/usr/bin/ssh",
			wantArgs: []string{"-F", "/tmp/custom_config", "-o", "LogLevel=ERROR", "-G", "-p", "2202", "127.0.0.1"},
		},
		{
			name:     "bracketed IPv6 host",
			sshCmd:   nil,
			relay:    "[::1]:2222",
			wantBin:  "ssh",
			wantArgs: []string{"-G", "-p", "2222", "::1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotBin, gotArgs := BuildSSHGArgs(tc.sshCmd, tc.relay)
			if gotBin != tc.wantBin || !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Fatalf("BuildSSHGArgs(%v, %q) = (%q, %v), want (%q, %v)",
					tc.sshCmd, tc.relay, gotBin, gotArgs, tc.wantBin, tc.wantArgs)
			}
		})
	}
}

func TestRunSSHGConfigFile(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh binary not on PATH")
	}
	cfgPath := filepath.Join(t.TempDir(), "ssh_config")
	content := "Host tunn.sh\n" +
		"  IdentityAgent /tmp/custom-secretive.sock\n" +
		"  IdentitiesOnly yes\n" +
		"  IdentityFile /tmp/id_ed25519_sk\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := RunSSHG(context.Background(), []string{"ssh", "-F", cfgPath}, "tunn.sh")
	if err != nil {
		t.Fatalf("RunSSHG: %v", err)
	}
	cfg := ssh443.ParseSSHGOutput(string(out))
	if !cfg.IdentityAgentSet || cfg.IdentityAgent != "/tmp/custom-secretive.sock" {
		t.Fatalf("IdentityAgent = (%q, %v), want (/tmp/custom-secretive.sock, true)", cfg.IdentityAgent, cfg.IdentityAgentSet)
	}
	if !cfg.IdentitiesOnly {
		t.Fatal("IdentitiesOnly = false, want true")
	}
	if len(cfg.IdentityFiles) == 0 || cfg.IdentityFiles[0] != "/tmp/id_ed25519_sk" {
		t.Fatalf("IdentityFiles = %v, want [/tmp/id_ed25519_sk ...]", cfg.IdentityFiles)
	}
}
