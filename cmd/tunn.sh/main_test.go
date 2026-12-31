package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/server"
)

func TestSplitList(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{name: "empty", in: "", want: nil},
		{name: "whitespace_and_commas", in: " ,  , \t ", want: nil},
		{name: "single", in: "https://tunn.sh", want: []string{"https://tunn.sh"}},
		{
			name: "multiple_trimmed",
			in:   " https://a.example , , https://b.example,https://c.example , ",
			want: []string{"https://a.example", "https://b.example", "https://c.example"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := splitList(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("splitList(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestParseConfigValid(t *testing.T) {
	t.Parallel()
	t.Run("flags_defaults", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v (stderr: %s)", err, stderr.String())
		}
		if cfg.Addr != ":2222" {
			t.Errorf("Addr = %q, want :2222", cfg.Addr)
		}
		if cfg.Public != "127.0.0.1:2222" {
			t.Errorf("Public = %q, want 127.0.0.1:2222", cfg.Public)
		}
		if cfg.RoomsDir != "/tmp/rooms" || cfg.RedisURL != "" {
			t.Errorf("RoomsDir=%q RedisURL=%q, want /tmp/rooms and empty", cfg.RoomsDir, cfg.RedisURL)
		}
		if cfg.HostKeyPath != "/tmp/host_ed25519" || len(cfg.HostKeyPEM) != 0 {
			t.Errorf("HostKeyPath=%q len(HostKeyPEM)=%d, want /tmp/host_ed25519 and 0", cfg.HostKeyPath, len(cfg.HostKeyPEM))
		}
		if cfg.AppURL != server.DefaultAppURL {
			t.Errorf("AppURL = %q, want %q", cfg.AppURL, server.DefaultAppURL)
		}
		if cfg.RelayURL != server.DefaultRelayURL {
			t.Errorf("RelayURL = %q, want %q", cfg.RelayURL, server.DefaultRelayURL)
		}
		if cfg.NodeRate != mesh.DefaultNodeRate {
			t.Errorf("NodeRate = %d, want %d", cfg.NodeRate, mesh.DefaultNodeRate)
		}
		if cfg.SSHProxyProtocol {
			t.Errorf("SSHProxyProtocol = true, want false")
		}
	})

	t.Run("env_and_all_flags", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{
				"--addr", ":2200",
				"--public", "tunn.sh",
				"--clients", "/opt/tunn-bins",
				"--web-addr", ":8080",
				"--app-url", "https://app.example",
				"--relay-url", "wss://relay.example",
				"--web-origins", "https://app.example, https://preview.example",
				"--web-ip-header", "X-Real-IP",
				"--ssh-proxy-protocol",
				"--edge-addr", "auto",
				"--edge-region", "sin",
				"--stun-addr", "203.0.113.7:3478",
				"--node-rate", "0",
			},
			mapEnv(map[string]string{
				"TUNN_REDIS_URL": "redis://localhost:6379/0",
				"TUNN_HOST_KEY":  "INLINE-KEY-PEM",
			}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v (stderr: %s)", err, stderr.String())
		}
		if cfg.Addr != ":2200" || cfg.Public != "tunn.sh" {
			t.Errorf("Addr=%q Public=%q, want :2200 / tunn.sh", cfg.Addr, cfg.Public)
		}
		if cfg.RedisURL != "redis://localhost:6379/0" || cfg.RoomsDir != "" {
			t.Errorf("RedisURL=%q RoomsDir=%q", cfg.RedisURL, cfg.RoomsDir)
		}
		if string(cfg.HostKeyPEM) != "INLINE-KEY-PEM" || cfg.HostKeyPath != "" {
			t.Errorf("HostKeyPEM=%q HostKeyPath=%q", string(cfg.HostKeyPEM), cfg.HostKeyPath)
		}
		if cfg.ClientsDir != "/opt/tunn-bins" {
			t.Errorf("ClientsDir = %q, want /opt/tunn-bins", cfg.ClientsDir)
		}
		if cfg.WebAddr != ":8080" || cfg.WebIPHeader != "X-Real-IP" {
			t.Errorf("WebAddr=%q WebIPHeader=%q", cfg.WebAddr, cfg.WebIPHeader)
		}
		if !cfg.SSHProxyProtocol {
			t.Errorf("SSHProxyProtocol = false, want true")
		}
		if cfg.AppURL != "https://app.example" || cfg.RelayURL != "wss://relay.example" {
			t.Errorf("AppURL=%q RelayURL=%q", cfg.AppURL, cfg.RelayURL)
		}
		wantOrigins := []string{"https://app.example", "https://preview.example"}
		if !reflect.DeepEqual(cfg.WebOrigins, wantOrigins) {
			t.Errorf("WebOrigins = %#v, want %#v", cfg.WebOrigins, wantOrigins)
		}
		if cfg.EdgeAddr != "auto" || cfg.EdgeRegion != "sin" {
			t.Errorf("EdgeAddr=%q EdgeRegion=%q", cfg.EdgeAddr, cfg.EdgeRegion)
		}
		if cfg.STUNAddr != "203.0.113.7:3478" {
			t.Errorf("STUNAddr = %q", cfg.STUNAddr)
		}
		if cfg.NodeRate != 0 {
			t.Errorf("NodeRate = %d, want 0", cfg.NodeRate)
		}
	})

	t.Run("mixed_flag_and_env", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--addr", "0.0.0.0:2223"},
			mapEnv(map[string]string{"TUNN_HOST_KEY": "PEM"}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.Public != "127.0.0.1:2223" {
			t.Errorf("Public = %q, want 127.0.0.1:2223", cfg.Public)
		}
		if cfg.RoomsDir != "/tmp/rooms" || string(cfg.HostKeyPEM) != "PEM" {
			t.Errorf("RoomsDir=%q HostKeyPEM=%q", cfg.RoomsDir, string(cfg.HostKeyPEM))
		}
	})
}

func TestParseConfigErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantErr    error
		wantStderr string
	}{
		{
			name:       "missing_both",
			args:       nil,
			wantErr:    errUsage,
			wantStderr: "a room store and a host key are required",
		},
		{
			name:       "missing_key",
			args:       []string{"--rooms", "/tmp/rooms"},
			wantErr:    errUsage,
			wantStderr: "a room store and a host key are required",
		},
		{
			name:       "missing_rooms",
			args:       []string{"--key", "/tmp/key"},
			wantErr:    errUsage,
			wantStderr: "a room store and a host key are required",
		},
		{
			name:       "conflict_key_and_env",
			args:       []string{"--rooms", "/tmp/rooms", "--key", "/tmp/key"},
			env:        map[string]string{"TUNN_HOST_KEY": "PEM"},
			wantErr:    errUsage,
			wantStderr: "--key and TUNN_HOST_KEY are both set",
		},
		{
			name:       "conflict_rooms_and_env",
			args:       []string{"--rooms", "/tmp/rooms", "--key", "/tmp/key"},
			env:        map[string]string{"TUNN_REDIS_URL": "redis://localhost:6379/0"},
			wantErr:    errUsage,
			wantStderr: "--rooms and TUNN_REDIS_URL are both set",
		},
		{
			name:       "unknown_flag",
			args:       []string{"--no-such-flag"},
			wantErr:    errUsage,
			wantStderr: "flag provided but not defined",
		},
		{
			name:       "help_flag",
			args:       []string{"--help"},
			wantErr:    flag.ErrHelp,
			wantStderr: "usage: tunn.sh",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stderr bytes.Buffer
			_, err := parseConfig(tc.args, mapEnv(tc.env), &stderr)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("parseConfig() error = %v, want %v", err, tc.wantErr)
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
			}
		})
	}

	t.Run("invalid_addr_without_public", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		_, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/key", "--addr", "not-a-hostport"},
			mapEnv(nil),
			&stderr,
		)
		if err == nil {
			t.Fatal("parseConfig() succeeded with invalid --addr, want error")
		}
		if errors.Is(err, errUsage) {
			t.Fatalf("invalid --addr returned errUsage: %v", err)
		}
		if !strings.Contains(err.Error(), "--addr:") {
			t.Errorf("error = %q, want --addr: prefix", err.Error())
		}
	})
}

func TestVersionFlag(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{"--version", "-version"} {
		t.Run(arg, func(t *testing.T) {
			t.Parallel()
			var stderr bytes.Buffer
			_, err := parseConfig([]string{arg}, mapEnv(nil), &stderr)
			if !errors.Is(err, errVersion) {
				t.Fatalf("parseConfig(%q) err = %v, want errVersion", arg, err)
			}
			if stderr.Len() != 0 {
				t.Errorf("parseConfig(%q) stderr = %q, want empty", arg, stderr.String())
			}
		})
	}

	t.Run("help_lists_version", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		_, err := parseConfig([]string{"--help"}, mapEnv(nil), &stderr)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("parseConfig(--help) err = %v, want flag.ErrHelp", err)
		}
		out := stderr.String()
		for _, want := range []string{"tunn.sh --version", "  --version\n", "print build version and exit"} {
			if !strings.Contains(out, want) {
				t.Errorf("help stderr missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, `(default "false")`) {
			t.Errorf("help stderr should omit false default on bool flag:\n%s", out)
		}
	})

	t.Run("runVersion_format", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		runVersion(&out)
		got := out.String()
		if !strings.HasSuffix(got, "\n") || strings.Count(got, "\n") != 1 {
			t.Fatalf("runVersion() = %q, want single newline-terminated line", got)
		}
		line := strings.TrimSuffix(got, "\n")
		wantPrefix := fmt.Sprintf("tunn.sh %s/%s", runtime.GOOS, runtime.GOARCH)
		if line != wantPrefix && !strings.HasPrefix(line, wantPrefix+" (") {
			t.Errorf("runVersion() = %q, want prefix %q", got, wantPrefix)
		}
	})
}

func TestNewLogger(t *testing.T) {
	t.Parallel()
	t.Run("defaults_text_info", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		logger, err := newLogger(mapEnv(nil), &buf)
		if err != nil {
			t.Fatalf("newLogger() unexpected error: %v", err)
		}
		logger.Debug("hidden debug")
		logger.Info("hello", "k", "v")
		out := buf.String()
		if strings.Contains(out, "hidden debug") {
			t.Errorf("default level logged debug: %q", out)
		}
		if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "msg=hello") || !strings.Contains(out, "k=v") {
			t.Errorf("text output = %q, want level=INFO msg=hello k=v", out)
		}
	})

	t.Run("json_debug_case_insensitive_trimmed", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		logger, err := newLogger(mapEnv(map[string]string{
			"TUNN_LOG_FORMAT": "  JSON ",
			"TUNN_LOG_LEVEL":  " DeBuG\t",
		}), &buf)
		if err != nil {
			t.Fatalf("newLogger() unexpected error: %v", err)
		}
		logger.Debug("trace", "count", 3)
		var rec map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &rec); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", buf.String(), err)
		}
		if rec["level"] != "DEBUG" || rec["msg"] != "trace" || rec["count"] != float64(3) {
			t.Errorf("json record = %#v, want level=DEBUG msg=trace count=3", rec)
		}
	})

	t.Run("levels_filter", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			level    string
			wantInfo bool
			wantWarn bool
			wantErr  bool
		}{
			{level: "text_info_default", wantInfo: true, wantWarn: true, wantErr: true},
			{level: "warn", wantInfo: false, wantWarn: true, wantErr: true},
			{level: "ERROR", wantInfo: false, wantWarn: false, wantErr: true},
		}
		for _, tc := range cases {
			t.Run(tc.level, func(t *testing.T) {
				t.Parallel()
				env := map[string]string{"TUNN_LOG_FORMAT": " TEXT "}
				if tc.level != "text_info_default" {
					env["TUNN_LOG_LEVEL"] = tc.level
				}
				var buf bytes.Buffer
				logger, err := newLogger(mapEnv(env), &buf)
				if err != nil {
					t.Fatalf("newLogger() unexpected error: %v", err)
				}
				logger.Info("i-msg")
				logger.Warn("w-msg")
				logger.Error("e-msg")
				out := buf.String()
				if got := strings.Contains(out, "i-msg"); got != tc.wantInfo {
					t.Errorf("info present=%v, want %v (out=%q)", got, tc.wantInfo, out)
				}
				if got := strings.Contains(out, "w-msg"); got != tc.wantWarn {
					t.Errorf("warn present=%v, want %v (out=%q)", got, tc.wantWarn, out)
				}
				if got := strings.Contains(out, "e-msg"); got != tc.wantErr {
					t.Errorf("error present=%v, want %v (out=%q)", got, tc.wantErr, out)
				}
			})
		}
	})

	t.Run("invalid_format", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		_, err := newLogger(mapEnv(map[string]string{"TUNN_LOG_FORMAT": "yaml"}), &buf)
		if err == nil || !strings.Contains(err.Error(), "TUNN_LOG_FORMAT") {
			t.Fatalf("newLogger(yaml) err = %v, want TUNN_LOG_FORMAT error", err)
		}
	})

	t.Run("invalid_level", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		_, err := newLogger(mapEnv(map[string]string{"TUNN_LOG_LEVEL": "verbose"}), &buf)
		if err == nil || !strings.Contains(err.Error(), "TUNN_LOG_LEVEL") {
			t.Fatalf("newLogger(verbose) err = %v, want TUNN_LOG_LEVEL error", err)
		}
	})

	t.Run("valid_slog_levels", func(t *testing.T) {
		t.Parallel()
		for _, lvl := range []string{"debug", "info", "warn", "error"} {
			var buf bytes.Buffer
			l, err := newLogger(mapEnv(map[string]string{"TUNN_LOG_LEVEL": lvl}), &buf)
			if err != nil || l == nil {
				t.Fatalf("newLogger(level=%q) = (%v, %v), want non-nil logger and nil error", lvl, l, err)
			}
		}
	})
}

func TestParseConfigDownloadBaseURL(t *testing.T) {
	t.Parallel()
	t.Run("env_default", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(map[string]string{"TUNN_DL_BASE_URL": "https://env.example/dl"}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.DownloadBaseURL != "https://env.example/dl" {
			t.Errorf("DownloadBaseURL = %q, want https://env.example/dl", cfg.DownloadBaseURL)
		}
	})

	t.Run("flag_overrides_env", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519", "--dl-base-url", "https://flag.example/dl"},
			mapEnv(map[string]string{"TUNN_DL_BASE_URL": "https://env.example/dl"}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.DownloadBaseURL != "https://flag.example/dl" {
			t.Errorf("DownloadBaseURL = %q, want https://flag.example/dl", cfg.DownloadBaseURL)
		}
	})
}

func TestParseConfigMetricsAddr(t *testing.T) {
	t.Parallel()
	t.Run("default_empty", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.MetricsAddr != "" {
			t.Errorf("MetricsAddr = %q, want empty", cfg.MetricsAddr)
		}
	})

	t.Run("env_default", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(map[string]string{"TUNN_METRICS_ADDR": ":9091"}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.MetricsAddr != ":9091" {
			t.Errorf("MetricsAddr = %q, want :9091", cfg.MetricsAddr)
		}
	})

	t.Run("flag_overrides_env", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519", "--metrics-addr", "127.0.0.1:9100"},
			mapEnv(map[string]string{"TUNN_METRICS_ADDR": ":9091"}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.MetricsAddr != "127.0.0.1:9100" {
			t.Errorf("MetricsAddr = %q, want 127.0.0.1:9100", cfg.MetricsAddr)
		}
	})
}

func TestParseConfigExecUpstreams(t *testing.T) {
	t.Parallel()
	t.Run("default_empty", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.ExecUpstreams != nil {
			t.Errorf("ExecUpstreams = %#v, want nil", cfg.ExecUpstreams)
		}
	})

	t.Run("whitespace_only_disabled", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(map[string]string{
				"TUNN_EXEC_UPSTREAMS": "   \t\n  ",
			}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.ExecUpstreams != nil {
			t.Errorf("ExecUpstreams = %#v, want nil", cfg.ExecUpstreams)
		}
	})

	t.Run("empty_object_disabled", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519", "--exec-upstreams", "{}"},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.ExecUpstreams != nil {
			t.Errorf("ExecUpstreams = %#v, want nil", cfg.ExecUpstreams)
		}
	})

	t.Run("env_default_single", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(map[string]string{
				"TUNN_EXEC_UPSTREAMS": `{"ops":"https://ops-env.example"}`,
			}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		want := map[string]server.ExecUpstreamSpec{
			"ops": {
				URL:  "https://ops-env.example",
				Caps: []string{server.ExecCapOIDC, server.ExecCapTouch},
			},
		}
		if !reflect.DeepEqual(cfg.ExecUpstreams, want) {
			t.Errorf("ExecUpstreams = %#v, want %#v", cfg.ExecUpstreams, want)
		}
	})

	t.Run("flag_overrides_env_multi", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{
				"--rooms", "/tmp/rooms",
				"--key", "/tmp/host_ed25519",
				"--exec-upstreams", `{"alpha":"http://127.0.0.1:8090","beta":"https://beta.example"}`,
			},
			mapEnv(map[string]string{
				"TUNN_EXEC_UPSTREAMS": `{"ops":"https://ops-env.example"}`,
			}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		want := map[string]server.ExecUpstreamSpec{
			"alpha": {
				URL:  "http://127.0.0.1:8090",
				Caps: []string{server.ExecCapOIDC, server.ExecCapTouch},
			},
			"beta": {
				URL:  "https://beta.example",
				Caps: []string{server.ExecCapOIDC, server.ExecCapTouch},
			},
		}
		if !reflect.DeepEqual(cfg.ExecUpstreams, want) {
			t.Errorf("ExecUpstreams = %#v, want %#v", cfg.ExecUpstreams, want)
		}
	})

	t.Run("object_no_caps", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{
				"--rooms", "/tmp/rooms",
				"--key", "/tmp/host_ed25519",
				"--exec-upstreams", `{"cmd":{"url":"http://127.0.0.1:8091"}}`,
			},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		want := map[string]server.ExecUpstreamSpec{
			"cmd": {
				URL:  "http://127.0.0.1:8091",
				Caps: nil,
			},
		}
		if !reflect.DeepEqual(cfg.ExecUpstreams, want) {
			t.Errorf("ExecUpstreams = %#v, want %#v", cfg.ExecUpstreams, want)
		}
	})

	t.Run("object_with_amp_only", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{
				"--rooms", "/tmp/rooms",
				"--key", "/tmp/host_ed25519",
				"--exec-upstreams", `{"amp":{"url":"https://amp.example","caps":["amp"]}}`,
			},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		want := map[string]server.ExecUpstreamSpec{
			"amp": {
				URL:  "https://amp.example",
				Caps: []string{server.ExecCapAmp},
			},
		}
		if !reflect.DeepEqual(cfg.ExecUpstreams, want) {
			t.Errorf("ExecUpstreams = %#v, want %#v", cfg.ExecUpstreams, want)
		}
	})

	t.Run("object_empty_caps", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{
				"--rooms", "/tmp/rooms",
				"--key", "/tmp/host_ed25519",
				"--exec-upstreams", `{"cmd":{"url":"http://127.0.0.1:8091","caps":[]}}`,
			},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		want := map[string]server.ExecUpstreamSpec{
			"cmd": {
				URL:  "http://127.0.0.1:8091",
				Caps: nil,
			},
		}
		if !reflect.DeepEqual(cfg.ExecUpstreams, want) {
			t.Errorf("ExecUpstreams = %#v, want %#v", cfg.ExecUpstreams, want)
		}
	})

	t.Run("object_oidc_with_touch_and_issuer", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{
				"--rooms", "/tmp/rooms",
				"--key", "/tmp/host_ed25519",
				"--exec-upstreams", `{"now":{"url":"http://127.0.0.1:8092/","caps":["oidc","touch"],"issuer":"https://now.example/"}}`,
			},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		want := map[string]server.ExecUpstreamSpec{
			"now": {
				URL:    "http://127.0.0.1:8092",
				Caps:   []string{server.ExecCapOIDC, server.ExecCapTouch},
				Issuer: "https://now.example",
			},
		}
		if !reflect.DeepEqual(cfg.ExecUpstreams, want) {
			t.Errorf("ExecUpstreams = %#v, want %#v", cfg.ExecUpstreams, want)
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "issuer_without_oidc_cap", raw: `{"now":{"url":"https://now.example","caps":["amp"],"issuer":"https://now.tunn.sh"}}`},
		{name: "issuer_http_non_loopback", raw: `{"now":{"url":"https://now.example","caps":["oidc"],"issuer":"http://now.tunn.sh"}}`},
		{name: "issuer_with_query", raw: `{"now":{"url":"https://now.example","caps":["oidc"],"issuer":"https://now.tunn.sh?a=1"}}`},
		{name: "issuer_with_fragment", raw: `{"now":{"url":"https://now.example","caps":["oidc"],"issuer":"https://now.tunn.sh#frag"}}`},
		{name: "malformed_json", raw: `{ops:http://127.0.0.1:8090}`},
		{name: "truncated_json", raw: `{"ops":`},
		{name: "json_array", raw: `["http://127.0.0.1:8090"]`},
		{name: "json_string", raw: `"http://127.0.0.1:8090"`},
		{name: "json_null", raw: `null`},
		{name: "non_string_value", raw: `{"ops":8090}`},
		{name: "null_value", raw: `{"ops":null}`},
		{name: "bool_value", raw: `{"ops":true}`},
		{name: "array_value", raw: `{"ops":["http://127.0.0.1:8090"]}`},
		{name: "trailing_garbage", raw: `{"ops":"http://127.0.0.1:8090"} extra`},
		{name: "removed_ticket_field", raw: `{"ops":{"url":"https://ops.example","ticket":true}}`},
		{name: "unknown_object_field", raw: `{"ops":{"url":"https://ops.example","tickets":true}}`},
		{name: "unknown_cap", raw: `{"ops":{"url":"https://ops.example","caps":["bogus"]}}`},
		{name: "removed_relays_cap", raw: `{"ops":{"url":"https://ops.example","caps":["relays"]}}`},
		{name: "duplicate_cap", raw: `{"ops":{"url":"https://ops.example","caps":["oidc","oidc"]}}`},
		{name: "touch_without_oidc", raw: `{"ops":{"url":"https://ops.example","caps":["touch"]}}`},
		{name: "touch_and_amp_without_oidc", raw: `{"ops":{"url":"https://ops.example","caps":["touch","amp"]}}`},
		{name: "empty_url_object", raw: `{"ops":{"url":""}}`},
		{name: "missing_url_object", raw: `{"ops":{}}`},
		{name: "empty_url_shorthand", raw: `{"ops":""}`},
		{name: "invalid_user_uppercase", raw: `{"Ops":"https://ops.example"}`},
		{name: "invalid_user_dot", raw: `{"bad.dot":"https://ops.example"}`},
		{name: "reserved_user_skills", raw: `{"skills":"https://ops.example"}`},
		{name: "reserved_user_expose", raw: `{"expose":"https://ops.example"}`},
		{name: "bad_url_scheme", raw: `{"ops":"ftp://ops.example"}`},
		{name: "bad_url_path", raw: `{"ops":"https://ops.example/prefix"}`},
		{name: "bad_url_query", raw: `{"ops":"https://ops.example?a=1"}`},
	} {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			t.Parallel()
			var stderr bytes.Buffer
			_, err := parseConfig(
				[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519", "--exec-upstreams", tc.raw},
				mapEnv(nil),
				&stderr,
			)
			if err == nil {
				t.Fatalf("parseConfig(%q) succeeded, want error", tc.raw)
			}
			if errors.Is(err, errUsage) {
				t.Fatalf("parseConfig(%q) returned errUsage: %v", tc.raw, err)
			}
			if !strings.Contains(err.Error(), "--exec-upstreams") {
				t.Errorf("parseConfig(%q) error = %q, want --exec-upstreams context", tc.raw, err.Error())
			}
		})
	}
}

func TestParseConfigExposeDomain(t *testing.T) {
	t.Parallel()

	t.Run("default_empty", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.ExposeDomain != "" {
			t.Errorf("ExposeDomain = %q, want empty", cfg.ExposeDomain)
		}
	})

	t.Run("from_env_normalized", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(map[string]string{"TUNN_EXPOSE_DOMAIN": "  .Expose.Example.COM.  "}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.ExposeDomain != "expose.example.com" {
			t.Errorf("ExposeDomain = %q, want expose.example.com", cfg.ExposeDomain)
		}
	})

	t.Run("flag_overrides_env", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519", "--expose-domain", ".Web.Example.Org"},
			mapEnv(map[string]string{"TUNN_EXPOSE_DOMAIN": "expose.example.com"}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.ExposeDomain != "web.example.org" {
			t.Errorf("ExposeDomain = %q, want web.example.org", cfg.ExposeDomain)
		}
	})
}

func TestParseConfigOIDCIssuers(t *testing.T) {
	t.Parallel()

	t.Run("default_empty", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if len(cfg.OIDCIssuers) != 0 {
			t.Errorf("OIDCIssuers = %#v, want empty", cfg.OIDCIssuers)
		}
	})

	t.Run("empty_object", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519", "--oidc-issuers", "{}"},
			mapEnv(nil),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		if cfg.OIDCIssuers != nil {
			t.Errorf("OIDCIssuers = %#v, want nil", cfg.OIDCIssuers)
		}
	})

	t.Run("github_actions_from_env_default_ttl", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		raw := `{"https://token.actions.githubusercontent.com/":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":["repository"]}}`
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519"},
			mapEnv(map[string]string{"TUNN_OIDC_ISSUERS": raw}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		want := map[string]server.ExternalOIDCIssuerSpec{
			"https://token.actions.githubusercontent.com": {
				JWKSURI:        "https://token.actions.githubusercontent.com/.well-known/jwks",
				RequiredClaims: []string{"repository"},
				TTL:            "4h",
			},
		}
		if !reflect.DeepEqual(cfg.OIDCIssuers, want) {
			t.Errorf("OIDCIssuers = %#v, want %#v", cfg.OIDCIssuers, want)
		}
	})

	t.Run("flag_overrides_env_and_custom_ttl", func(t *testing.T) {
		t.Parallel()
		var stderr bytes.Buffer
		rawFlag := `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":["repository","ref"],"ttl":"2h"}}`
		cfg, err := parseConfig(
			[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519", "--oidc-issuers", rawFlag},
			mapEnv(map[string]string{"TUNN_OIDC_ISSUERS": `{"https://other.example":{"jwks_uri":"https://other.example/jwks"}}`}),
			&stderr,
		)
		if err != nil {
			t.Fatalf("parseConfig() unexpected error: %v", err)
		}
		want := map[string]server.ExternalOIDCIssuerSpec{
			"https://token.actions.githubusercontent.com": {
				JWKSURI:        "https://token.actions.githubusercontent.com/.well-known/jwks",
				RequiredClaims: []string{"repository", "ref"},
				TTL:            "2h",
			},
		}
		if !reflect.DeepEqual(cfg.OIDCIssuers, want) {
			t.Errorf("OIDCIssuers = %#v, want %#v", cfg.OIDCIssuers, want)
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "malformed_json", raw: `{bad`},
		{name: "json_array", raw: `[]`},
		{name: "json_null", raw: `null`},
		{name: "null_value", raw: `{"https://token.actions.githubusercontent.com":null}`},
		{name: "string_value", raw: `{"https://token.actions.githubusercontent.com":"https://token.actions.githubusercontent.com/.well-known/jwks"}`},
		{name: "unknown_field", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","bogus":true}}`},
		{name: "non_https_issuer", raw: `{"http://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks"}}`},
		{name: "issuer_with_query", raw: `{"https://token.actions.githubusercontent.com?a=1":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks"}}`},
		{name: "duplicate_canonical_issuer", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks"},"https://token.actions.githubusercontent.com/":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks"}}`},
		{name: "missing_jwks_uri", raw: `{"https://token.actions.githubusercontent.com":{}}`},
		{name: "non_https_jwks_uri", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"http://token.actions.githubusercontent.com/.well-known/jwks"}}`},
		{name: "jwks_uri_with_query", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks?v=1"}}`},
		{name: "jwks_uri_with_fragment", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks#k"}}`},
		{name: "jwks_uri_with_userinfo", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://u:p@token.actions.githubusercontent.com/.well-known/jwks"}}`},
		{name: "empty_required_claim", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":[" "]}}`},
		{name: "duplicate_required_claim", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":["repository","repository"]}}`},
		{name: "reserved_claim_iss", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":["iss"]}}`},
		{name: "reserved_claim_aud", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":["aud"]}}`},
		{name: "reserved_claim_exp", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":["exp"]}}`},
		{name: "reserved_claim_nbf", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":["nbf"]}}`},
		{name: "reserved_claim_iat", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":["iat"]}}`},
		{name: "reserved_claim_jti", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":["jti"]}}`},
		{name: "invalid_ttl", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","ttl":"forever"}}`},
		{name: "zero_ttl", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","ttl":"0s"}}`},
		{name: "negative_ttl", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","ttl":"-1h"}}`},
		{name: "over_max_ttl", raw: `{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","ttl":"24h1s"}}`},
	} {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			t.Parallel()
			var stderr bytes.Buffer
			_, err := parseConfig(
				[]string{"--rooms", "/tmp/rooms", "--key", "/tmp/host_ed25519", "--oidc-issuers", tc.raw},
				mapEnv(nil),
				&stderr,
			)
			if err == nil {
				t.Fatalf("parseConfig(%q) succeeded, want error", tc.raw)
			}
			if errors.Is(err, errUsage) {
				t.Fatalf("parseConfig(%q) returned errUsage: %v", tc.raw, err)
			}
			if !strings.Contains(err.Error(), "--oidc-issuers") {
				t.Errorf("parseConfig(%q) error = %q, want --oidc-issuers context", tc.raw, err.Error())
			}
		})
	}
}
