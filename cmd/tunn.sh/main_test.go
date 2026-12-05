package main

import (
	"bytes"
	"errors"
	"flag"
	"reflect"
	"strings"
	"testing"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/server"
)

func TestSplitList(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{name: "empty", in: "", want: nil},
		{name: "whitespace_and_commas", in: " ,  , \t ", want: nil},
		{name: "single", in: "https://app.tunn.sh", want: []string{"https://app.tunn.sh"}},
		{
			name: "multiple_trimmed",
			in:   " https://a.example , , https://b.example,https://c.example , ",
			want: []string{"https://a.example", "https://b.example", "https://c.example"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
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
	t.Run("flags_defaults", func(t *testing.T) {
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
		if cfg.SessionRate != mesh.DefaultSessionRate {
			t.Errorf("SessionRate = %d, want %d", cfg.SessionRate, mesh.DefaultSessionRate)
		}
	})

	t.Run("env_and_all_flags", func(t *testing.T) {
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
				"--edge-addr", "auto",
				"--edge-region", "sin",
				"--stun-addr", "203.0.113.7:3478",
				"--session-rate", "0",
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
		if cfg.SessionRate != 0 {
			t.Errorf("SessionRate = %d, want 0", cfg.SessionRate)
		}
	})

	t.Run("mixed_flag_and_env", func(t *testing.T) {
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
