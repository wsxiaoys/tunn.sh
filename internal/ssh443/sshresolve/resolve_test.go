package sshresolve

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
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

func TestTargetIdentityHost(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", DefaultTargetProbeHost},
		{"  ", DefaultTargetProbeHost},
		{"gpu.tunn", "gpu.tunn"},
		{"gpu.tunn.", "gpu.tunn"},
		{"GPU.TUNN", "GPU.TUNN"},
		{"gpu", "gpu.tunn"},
		{"tunn.sh", DefaultTargetProbeHost},
		{"tunn.sh:22", DefaultTargetProbeHost},
		{"127.0.0.1", DefaultTargetProbeHost},
	} {
		if got := TargetIdentityHost(tc.in); got != tc.want {
			t.Errorf("TargetIdentityHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFormatSSHIdentityArgs(t *testing.T) {
	cases := []struct {
		name string
		cfg  ssh443.SSHGConfig
		want []string
	}{
		{
			name: "default OpenSSH files omitted",
			cfg: ssh443.SSHGConfig{
				IdentityFiles: []string{
					"~/.ssh/id_rsa",
					"~/.ssh/id_ecdsa",
					"~/.ssh/id_ecdsa_sk",
					"~/.ssh/id_ed25519",
					"~/.ssh/id_ed25519_sk",
					"~/.ssh/id_xmss",
					"~/.ssh/id_dsa",
				},
			},
			want: nil,
		},
		{
			name: "tunn connect isolated host_ed25519",
			cfg: ssh443.SSHGConfig{
				IdentityFiles:    []string{"/Users/dev/.local/share/tunn.sh/host_ed25519"},
				IdentitiesOnly:   true,
				IdentityAgentSet: true,
				IdentityAgent:    "none",
			},
			want: []string{
				"-i", "/Users/dev/.local/share/tunn.sh/host_ed25519",
				"-o", "IdentitiesOnly=yes",
				"-o", "IdentityAgent=none",
			},
		},
		{
			name: "pure caller pinned pub with spaced agent socket",
			cfg: ssh443.SSHGConfig{
				IdentityFiles:    []string{"~/.ssh/silent.pub"},
				IdentitiesOnly:   true,
				IdentityAgentSet: true,
				IdentityAgent:    "/Users/dev/Library/Group Containers/agent.sock",
			},
			want: []string{
				"-i", "~/.ssh/silent.pub",
				"-o", "IdentitiesOnly=yes",
				"-o", `IdentityAgent="/Users/dev/Library/Group Containers/agent.sock"`,
			},
		},
		{
			name: "explicit IdentityFile without IdentityAgent sets SSH_AUTH_SOCK",
			cfg: ssh443.SSHGConfig{
				IdentityFiles:  []string{"~/.ssh/silent_ed25519"},
				IdentitiesOnly: true,
			},
			want: []string{
				"-i", "~/.ssh/silent_ed25519",
				"-o", "IdentitiesOnly=yes",
				"-o", "IdentityAgent=SSH_AUTH_SOCK",
			},
		},
		{
			name: "agent-only Host *.tunn emits IdentitiesOnly=no",
			cfg: ssh443.SSHGConfig{
				IdentityFiles: []string{
					"~/.ssh/id_rsa",
					"~/.ssh/id_ecdsa",
					"~/.ssh/id_ed25519",
				},
				IdentitiesOnly:   false,
				IdentityAgentSet: true,
				IdentityAgent:    "/tmp/silent.sock",
			},
			want: []string{
				"-o", "IdentitiesOnly=no",
				"-o", "IdentityAgent=/tmp/silent.sock",
			},
		},
		{
			name: "explicit IdentityFile without IdentitiesOnly emits IdentitiesOnly=no and SSH_AUTH_SOCK",
			cfg: ssh443.SSHGConfig{
				IdentityFiles:  []string{"~/.ssh/silent_ed25519"},
				IdentitiesOnly: false,
			},
			want: []string{
				"-i", "~/.ssh/silent_ed25519",
				"-o", "IdentitiesOnly=no",
				"-o", "IdentityAgent=SSH_AUTH_SOCK",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatSSHIdentityArgs(tc.cfg)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("FormatSSHIdentityArgs() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestResolveTargetSSH(t *testing.T) {
	t.Run("propagates Host *.tunn identity", func(t *testing.T) {
		var gotHost string
		got := resolveTargetSSHWith(context.Background(), nil, "gpu.tunn", func(_ context.Context, _ []string, host string) ([]byte, error) {
			gotHost = host
			return []byte("identityfile /data/host_ed25519\nidentitiesonly yes\nidentityagent none\n"), nil
		})
		if gotHost != "gpu.tunn" {
			t.Fatalf("ssh -G host = %q, want gpu.tunn", gotHost)
		}
		want := []string{"ssh", "-i", "/data/host_ed25519", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ResolveTargetSSH = %#v, want %#v", got, want)
		}
	})

	t.Run("empty target probes DefaultTargetProbeHost", func(t *testing.T) {
		var gotHost string
		_ = resolveTargetSSHWith(context.Background(), []string{"ssh", "-F", "/tmp/cfg"}, "", func(_ context.Context, _ []string, host string) ([]byte, error) {
			gotHost = host
			return []byte("identityfile ~/.ssh/silent.pub\nidentitiesonly yes\nidentityagent /tmp/agent.sock\n"), nil
		})
		if gotHost != DefaultTargetProbeHost {
			t.Fatalf("ssh -G host = %q, want %q", gotHost, DefaultTargetProbeHost)
		}
	})

	t.Run("respects explicit TUNN_SSH identity overrides", func(t *testing.T) {
		for _, base := range [][]string{
			{"ssh", "-i", "/custom/key"},
			{"ssh", "-i/custom/key"},
			{"ssh", "-o", "IdentityFile=/custom/key"},
			{"ssh", "-o", "IdentityAgent=/custom/agent.sock"},
			{"ssh", "-oIdentitiesOnly=yes"},
		} {
			called := false
			got := resolveTargetSSHWith(context.Background(), base, "gpu.tunn", func(_ context.Context, _ []string, _ string) ([]byte, error) {
				called = true
				return nil, nil
			})
			if called {
				t.Errorf("base=%v invoked ssh -G despite explicit identity override", base)
			}
			if !reflect.DeepEqual(got, base) {
				t.Errorf("ResolveTargetSSH(%v) = %v, want unchanged", base, got)
			}
		}
	})
}

func TestResolveTargetSSHDoesNotLeakRelayIdentitiesOnly(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh binary not on PATH")
	}

	t.Run("agent-only Host *.tunn overrides Host tunn.sh IdentitiesOnly yes", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "ssh_config")
		content := "Host tunn.sh\n" +
			"  IdentityAgent /tmp/touchid.sock\n" +
			"  IdentityFile /tmp/touchid.pub\n" +
			"  IdentitiesOnly yes\n\n" +
			"Host *.tunn\n" +
			"  IdentityAgent /tmp/silent.sock\n"
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		resolved := ResolveTargetSSH(context.Background(), []string{"ssh", "-F", cfgPath}, "")
		out, err := RunSSHG(context.Background(), resolved, "tunn.sh")
		if err != nil {
			t.Fatalf("RunSSHG(%v, tunn.sh): %v", resolved, err)
		}
		got := ssh443.ParseSSHGOutput(string(out))
		if got.IdentitiesOnly {
			t.Fatalf("resolved tunn.sh IdentitiesOnly = true (leaked from Host tunn.sh); resolved=%v", resolved)
		}
		if !got.IdentityAgentSet || got.IdentityAgent != "/tmp/silent.sock" {
			t.Fatalf("resolved tunn.sh IdentityAgent = (%q, %v), want (/tmp/silent.sock, true); resolved=%v",
				got.IdentityAgent, got.IdentityAgentSet, resolved)
		}
	})

	t.Run("IdentityFile without IdentitiesOnly overrides Host tunn.sh IdentitiesOnly yes", func(t *testing.T) {
		dir := t.TempDir()
		silentKey := filepath.Join(dir, "silent_ed25519")
		if err := os.WriteFile(silentKey, []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(dir, "ssh_config")
		content := "Host tunn.sh\n" +
			"  IdentityAgent /tmp/touchid.sock\n" +
			"  IdentityFile /tmp/touchid.pub\n" +
			"  IdentitiesOnly yes\n\n" +
			"Host *.tunn\n" +
			"  IdentityFile " + silentKey + "\n"
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		resolved := ResolveTargetSSH(context.Background(), []string{"ssh", "-F", cfgPath}, "gpu.tunn")
		out, err := RunSSHG(context.Background(), resolved, "tunn.sh")
		if err != nil {
			t.Fatalf("RunSSHG(%v, tunn.sh): %v", resolved, err)
		}
		got := ssh443.ParseSSHGOutput(string(out))
		if got.IdentitiesOnly {
			t.Fatalf("resolved tunn.sh IdentitiesOnly = true (leaked from Host tunn.sh); resolved=%v", resolved)
		}
		if len(got.IdentityFiles) == 0 || got.IdentityFiles[0] != silentKey {
			t.Fatalf("resolved tunn.sh IdentityFiles = %v, want %s first; resolved=%v",
				got.IdentityFiles, silentKey, resolved)
		}
		if got.IdentityAgent == "/tmp/touchid.sock" {
			t.Fatalf("resolved tunn.sh IdentityAgent leaked Host tunn.sh agent: %q; resolved=%v",
				got.IdentityAgent, resolved)
		}
	})
}

func TestFormatSSHIdentityArgsWindowsNamedPipeAndPaths(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		goos string
		cfg  ssh443.SSHGConfig
		want []string
	}{
		{
			name: "windows double-backslash named pipe normalized to forward slashes",
			goos: "windows",
			cfg: ssh443.SSHGConfig{
				IdentityAgentSet: true,
				IdentityAgent:    `\\.\pipe\openssh-ssh-agent`,
			},
			want: []string{"-o", "IdentitiesOnly=no", "-o", "IdentityAgent=//./pipe/openssh-ssh-agent"},
		},
		{
			name: "windows single-backslash named pipe from ssh -G restored and normalized",
			goos: "windows",
			cfg: ssh443.SSHGConfig{
				IdentityAgentSet: true,
				IdentityAgent:    `\.\pipe\openssh-ssh-agent`,
			},
			want: []string{"-o", "IdentitiesOnly=no", "-o", "IdentityAgent=//./pipe/openssh-ssh-agent"},
		},
		{
			name: "windows single-backslash extended pipe prefix normalized",
			goos: "windows",
			cfg: ssh443.SSHGConfig{
				IdentityAgentSet: true,
				IdentityAgent:    `\?\pipe\custom-agent`,
			},
			want: []string{"-o", "IdentitiesOnly=no", "-o", "IdentityAgent=//?/pipe/custom-agent"},
		},
		{
			name: "windows named pipe with spaces normalized before quoting",
			goos: "windows",
			cfg: ssh443.SSHGConfig{
				IdentityAgentSet: true,
				IdentityAgent:    `\\.\pipe\my custom agent`,
			},
			want: []string{"-o", "IdentitiesOnly=no", "-o", `IdentityAgent="//./pipe/my custom agent"`},
		},
		{
			name: "windows single-slash forward pipe restored to double slash",
			goos: "windows",
			cfg: ssh443.SSHGConfig{
				IdentityAgentSet: true,
				IdentityAgent:    `/./pipe/custom-agent`,
			},
			want: []string{"-o", "IdentitiesOnly=no", "-o", "IdentityAgent=//./pipe/custom-agent"},
		},
		{
			name: "windows AF_UNIX socket path with spaces normalized to forward slashes",
			goos: "windows",
			cfg: ssh443.SSHGConfig{
				IdentityAgentSet: true,
				IdentityAgent:    `C:\Users\Alice Smith\.ssh\agent.sock`,
			},
			want: []string{"-o", "IdentitiesOnly=no", "-o", `IdentityAgent="C:/Users/Alice Smith/.ssh/agent.sock"`},
		},
		{
			name: "linux preserves literal backslash in POSIX socket path",
			goos: "linux",
			cfg: ssh443.SSHGConfig{
				IdentityAgentSet: true,
				IdentityAgent:    `/tmp/foo\bar.sock`,
			},
			want: []string{"-o", "IdentitiesOnly=no", "-o", `IdentityAgent=/tmp/foo\bar.sock`},
		},
		{
			name: "linux preserves forward-slash POSIX path even under /./pipe/",
			goos: "linux",
			cfg: ssh443.SSHGConfig{
				IdentityAgentSet: true,
				IdentityAgent:    `/./pipe/custom`,
			},
			want: []string{"-o", "IdentitiesOnly=no", "-o", "IdentityAgent=/./pipe/custom"},
		},
		{
			name: "explicit backslash named pipe still normalized on non-windows",
			goos: "linux",
			cfg: ssh443.SSHGConfig{
				IdentityAgentSet: true,
				IdentityAgent:    `\\.\pipe\openssh-ssh-agent`,
			},
			want: []string{"-o", "IdentitiesOnly=no", "-o", "IdentityAgent=//./pipe/openssh-ssh-agent"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatSSHIdentityArgsFor(tc.goos, tc.cfg)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("formatSSHIdentityArgsFor(%q) = %#v, want %#v", tc.goos, got, tc.want)
			}
		})
	}
}

func TestResolveTargetSSHWindowsNamedPipeRoundTrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Win32-OpenSSH backslash unescaping test runs on Windows")
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh binary not on PATH")
	}

	cases := []struct {
		name       string
		configLine string
		wantAgent  string
		wantCanon  string
	}{
		{
			name:       "double_escaped_backslash_pipe",
			configLine: `IdentityAgent \\\\.\pipe\openssh-ssh-agent`,
			wantAgent:  "//./pipe/openssh-ssh-agent",
			wantCanon:  `\\.\pipe\openssh-ssh-agent`,
		},
		{
			name:       "standard_documented_backslash_pipe",
			configLine: `IdentityAgent \\.\pipe\openssh-ssh-agent`,
			wantAgent:  "//./pipe/openssh-ssh-agent",
			wantCanon:  `\\.\pipe\openssh-ssh-agent`,
		},
		{
			name:       "spaced_backslash_pipe",
			configLine: `IdentityAgent "\\.\pipe\my custom agent"`,
			wantAgent:  "//./pipe/my custom agent",
			wantCanon:  `\\.\pipe\my custom agent`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "ssh_config")
			content := "Host tunn.sh\n" +
				"  IdentityAgent //./pipe/wrong-agent\n\n" +
				"Host *.tunn\n" +
				"  " + tc.configLine + "\n"
			if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			resolved := ResolveTargetSSH(context.Background(), []string{"ssh", "-F", cfgPath}, "gpu.tunn")
			out, err := RunSSHG(context.Background(), resolved, "tunn.sh")
			if err != nil {
				t.Fatalf("RunSSHG(%v, tunn.sh): %v", resolved, err)
			}
			got := ssh443.ParseSSHGOutput(string(out))
			if !got.IdentityAgentSet || got.IdentityAgent != tc.wantAgent {
				t.Fatalf("round-tripped IdentityAgent = (%q, %v), want (%q, true); resolved=%v",
					got.IdentityAgent, got.IdentityAgentSet, tc.wantAgent, resolved)
			}
			canon, ok := ssh443.NormalizeWindowsNamedPipe(got.IdentityAgent)
			if !ok || canon != tc.wantCanon {
				t.Fatalf("NormalizeWindowsNamedPipe(%q) = (%q, %v), want (%q, true)",
					got.IdentityAgent, canon, ok, tc.wantCanon)
			}
		})
	}
}
