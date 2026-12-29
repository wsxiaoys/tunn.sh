package main

import (
	"bytes"
	"context"
	"io"
	"slices"
	"testing"

	"tunn.sh/internal/ssh443"
)

func TestRunSSH443BridgeUnifiedAutoCodepathAndTUNNSSH(t *testing.T) {
	type autoCall struct {
		tcpAddr string
		wsURL   string
		opts    ssh443.DialOptions
	}
	type directCall struct {
		wsURL string
		opts  ssh443.DialOptions
	}

	var (
		autoCalls   []autoCall
		directCalls []directCall
	)
	origAuto := ssh443ProxyAutoFn
	origDirect := ssh443ProxyDirectFn
	ssh443ProxyAutoFn = func(_ context.Context, tcpAddr, wsURL string, opts ssh443.DialOptions, _ io.Reader, _ io.Writer) error {
		autoCalls = append(autoCalls, autoCall{tcpAddr: tcpAddr, wsURL: wsURL, opts: opts})
		return nil
	}
	ssh443ProxyDirectFn = func(_ context.Context, wsURL string, opts ssh443.DialOptions, _ io.Reader, _ io.Writer) error {
		directCalls = append(directCalls, directCall{wsURL: wsURL, opts: opts})
		return nil
	}
	t.Cleanup(func() {
		ssh443ProxyAutoFn = origAuto
		ssh443ProxyDirectFn = origDirect
	})

	t.Setenv("TUNN_SSH", "ssh -F /tmp/custom_ssh_config")
	wantSSH := []string{"ssh", "-F", "/tmp/custom_ssh_config"}

	t.Run("tcp_host_with_relay_uses_ProxyAutoWithOptions_and_propagates_TUNN_SSH", func(t *testing.T) {
		autoCalls = nil
		directCalls = nil
		var stderr bytes.Buffer
		code := runSSH443Bridge([]string{
			"--tcp-host", "203.0.113.10",
			"--tcp-port", "2222",
			"--relay", "tunn.sh",
			"--ssh-host", "gpu.tunn",
			"-i", "/keys/one",
			"wss://tunn.sh:443",
		}, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d (stderr=%q), want 0", code, stderr.String())
		}
		if len(autoCalls) != 1 || len(directCalls) != 0 {
			t.Fatalf("autoCalls=%d directCalls=%d, want 1/0", len(autoCalls), len(directCalls))
		}
		c := autoCalls[0]
		if c.tcpAddr != "203.0.113.10:2222" || c.wsURL != "wss://tunn.sh:443" {
			t.Fatalf("got tcpAddr=%q wsURL=%q", c.tcpAddr, c.wsURL)
		}
		if c.opts.Relay != "tunn.sh" || c.opts.ConfigHost != "gpu.tunn" {
			t.Fatalf("got Relay=%q ConfigHost=%q", c.opts.Relay, c.opts.ConfigHost)
		}
		if !slices.Equal(c.opts.Identities, []string{"/keys/one"}) {
			t.Fatalf("Identities = %v, want [/keys/one]", c.opts.Identities)
		}
		if !slices.Equal(c.opts.SSH, wantSSH) {
			t.Fatalf("SSH = %v, want %v", c.opts.SSH, wantSSH)
		}
	})

	t.Run("tcp_host_without_relay_uses_same_ProxyAutoWithOptions_and_propagates_TUNN_SSH", func(t *testing.T) {
		autoCalls = nil
		directCalls = nil
		var stderr bytes.Buffer
		code := runSSH443Bridge([]string{
			"--tcp-host", "203.0.113.10",
			"--ssh-host", "probe.tunn",
			"wss://tunn.sh:443",
		}, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d (stderr=%q), want 0", code, stderr.String())
		}
		if len(autoCalls) != 1 || len(directCalls) != 0 {
			t.Fatalf("autoCalls=%d directCalls=%d, want 1/0", len(autoCalls), len(directCalls))
		}
		c := autoCalls[0]
		if c.tcpAddr != "203.0.113.10:22" || c.wsURL != "wss://tunn.sh:443" {
			t.Fatalf("got tcpAddr=%q wsURL=%q, want 203.0.113.10:22 / wss://tunn.sh:443", c.tcpAddr, c.wsURL)
		}
		if c.opts.Relay != "" || c.opts.ConfigHost != "probe.tunn" {
			t.Fatalf("got Relay=%q ConfigHost=%q", c.opts.Relay, c.opts.ConfigHost)
		}
		if !slices.Equal(c.opts.SSH, wantSSH) {
			t.Fatalf("SSH = %v, want %v (TUNN_SSH must propagate when --relay is empty)", c.opts.SSH, wantSSH)
		}
	})

	t.Run("direct_443_without_tcp_host_uses_ProxyWithOptions", func(t *testing.T) {
		autoCalls = nil
		directCalls = nil
		var stderr bytes.Buffer
		code := runSSH443Bridge([]string{
			"--relay", "tunn.sh",
			"wss://tunn.sh:443",
		}, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d (stderr=%q), want 0", code, stderr.String())
		}
		if len(autoCalls) != 0 || len(directCalls) != 1 {
			t.Fatalf("autoCalls=%d directCalls=%d, want 0/1", len(autoCalls), len(directCalls))
		}
		if !slices.Equal(directCalls[0].opts.SSH, wantSSH) {
			t.Fatalf("direct SSH = %v, want %v", directCalls[0].opts.SSH, wantSSH)
		}
	})
}
