package sshresolve

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	xknownhosts "golang.org/x/crypto/ssh/knownhosts"

	"tunn.sh/internal/ssh443"
)

func newTestEd25519Signer(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sg, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return sg
}

func newTestECDSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sg, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return sg
}

func newTestRSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	sg, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return sg
}

type miniSSHRelay struct {
	addr        string
	hostKey     ssh.Signer
	hostKeyMu   sync.RWMutex
	allowedPub  ssh.PublicKey
	replyKA     atomic.Bool
	kaCount     atomic.Int32
	onGlobalReq func(req *ssh.Request)
	closeServer func()
}

func startMiniSSHRelay(t *testing.T, hostKey ssh.Signer, allowedPub ssh.PublicKey) *miniSSHRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &miniSSHRelay{
		addr:       ln.Addr().String(),
		hostKey:    hostKey,
		allowedPub: allowedPub,
	}
	r.replyKA.Store(true)

	var (
		wg      sync.WaitGroup
		connsMu sync.Mutex
		conns   []net.Conn
	)
	r.closeServer = func() {
		_ = ln.Close()
		connsMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
		wg.Wait()
	}
	t.Cleanup(r.closeServer)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			conns = append(conns, c)
			connsMu.Unlock()
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				r.serveConn(conn)
			}(c)
		}
	}()
	return r
}

func (r *miniSSHRelay) setHostKey(hk ssh.Signer) {
	r.hostKeyMu.Lock()
	r.hostKey = hk
	r.hostKeyMu.Unlock()
}

func (r *miniSSHRelay) serveConn(conn net.Conn) {
	defer conn.Close()
	r.hostKeyMu.RLock()
	hk := r.hostKey
	r.hostKeyMu.RUnlock()

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if r.allowedPub == nil || bytes.Equal(key.Marshal(), r.allowedPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized key")
		},
	}
	srvCfg.AddHostKey(hk)
	sc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
	if err != nil {
		return
	}
	defer sc.Close()

	go func() {
		for req := range reqs {
			if req.Type == "keepalive@openssh.com" {
				r.kaCount.Add(1)
				if r.replyKA.Load() && req.WantReply {
					_ = req.Reply(true, nil)
				}
				continue
			}
			if r.onGlobalReq != nil {
				r.onGlobalReq(req)
				continue
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer ch.Close()
			for req := range creqs {
				switch req.Type {
				case "exec":
					if req.WantReply {
						_ = req.Reply(true, nil)
					}
					_, _ = io.WriteString(ch, "ok\n")
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
					return
				default:
					if req.WantReply {
						_ = req.Reply(false, nil)
					}
				}
			}
		}()
	}
}

func TestParseSSHGOutputExtendedAndTokenExpansion(t *testing.T) {
	t.Parallel()
	out := strings.Join([]string{
		"hostname 10.20.30.40",
		"port 2222",
		"stricthostkeychecking Accept-New",
		`userknownhostsfile "~/.ssh/known_hosts" "/Users/Alice Smith/.ssh/known_hosts_%h_%p" ~/.ssh/kh2`,
		"globalknownhostsfile /etc/ssh/ssh_known_hosts /etc/ssh/ssh_known_hosts2",
		"identityfile ~/.ssh/id_ed25519",
		"identitiesonly yes",
		"identityagent none",
	}, "\n")

	cfg := ssh443.ParseSSHGOutput(out)
	if cfg.HostName != "10.20.30.40" {
		t.Errorf("HostName = %q, want 10.20.30.40", cfg.HostName)
	}
	if cfg.Port != "2222" {
		t.Errorf("Port = %q, want 2222", cfg.Port)
	}
	if cfg.StrictHostKeyChecking != "accept-new" {
		t.Errorf("StrictHostKeyChecking = %q, want accept-new", cfg.StrictHostKeyChecking)
	}
	wantUserKH := []string{
		"~/.ssh/known_hosts",
		"/Users/Alice Smith/.ssh/known_hosts_%h_%p",
		"~/.ssh/kh2",
	}
	if !reflect.DeepEqual(cfg.UserKnownHostsFiles, wantUserKH) {
		t.Errorf("UserKnownHostsFiles = %#v, want %#v", cfg.UserKnownHostsFiles, wantUserKH)
	}
	wantGlobalKH := []string{"/etc/ssh/ssh_known_hosts", "/etc/ssh/ssh_known_hosts2"}
	if !reflect.DeepEqual(cfg.GlobalKnownHostsFiles, wantGlobalKH) {
		t.Errorf("GlobalKnownHostsFiles = %#v, want %#v", cfg.GlobalKnownHostsFiles, wantGlobalKH)
	}

	gotExpanded := ssh443.ExpandSSHPathTokens("~/.ssh/kh_%h_%p_%%literal", "/home/dev", "relay.example", "2222")
	wantExpanded := filepath.Join("/home/dev", ".ssh", "kh_relay.example_2222_%literal")
	if gotExpanded != wantExpanded {
		t.Errorf("ExpandSSHPathTokens = %q, want %q", gotExpanded, wantExpanded)
	}
	if got := ssh443.ExpandSSHPathTokens("%d/.ssh/known_hosts", "/home/dev", "tunn.sh", ""); got != "/home/dev/.ssh/known_hosts" {
		t.Errorf("ExpandSSHPathTokens(%%d) = %q, want /home/dev/.ssh/known_hosts", got)
	}
}

// TestOptionAHostKeyPolicy covers every Acceptance Criterion 1 case for Option
// A relay host-key verification:
//
//	(a) existing matching ~/.ssh/known_hosts passes without creating relay_known_hosts
//	(b) existing mismatching key fails closed without overwriting
//	(c) unknown host under default/accept-new atomically pins to $DataDir/relay_known_hosts
//	    and fails closed if key changes on second connect (Ed25519, ECDSA, RSA + concurrency)
//	(d) StrictHostKeyChecking=yes rejects unknown host
//	(e) StrictHostKeyChecking=no/off allows without pinning
//	(f) zero-ssh environment (missing ssh binary) works cleanly using $DataDir/relay_known_hosts
//	(g) non-22 port formatting [host]:port
func TestOptionAHostKeyPolicy(t *testing.T) {
	t.Parallel()

	clientKey := newTestEd25519Signer(t)

	t.Run("a_existing_matching_user_known_hosts_passes_without_creating_relay_known_hosts", func(t *testing.T) {
		t.Parallel()
		hostKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())

		home := t.TempDir()
		dataDir := t.TempDir()
		userKH := filepath.Join(home, ".ssh", "known_hosts")
		if err := os.MkdirAll(filepath.Dir(userKH), 0o700); err != nil {
			t.Fatal(err)
		}
		// Pin under canonical port-22 hostname "tunn.sh".
		line := xknownhosts.Line([]string{"tunn.sh:22"}, hostKey.PublicKey()) + "\n"
		if err := os.WriteFile(userKH, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}

		cl, usedWS, err := DialRelaySSH(context.Background(), RelayDialOptions{
			Relay:   "tunn.sh",
			DataDir: dataDir,
			Signers: []ssh.Signer{clientKey},
			Mode:    "off",
			UserHome: func() (string, error) {
				return home, nil
			},
			RunSSHG: func(context.Context, []string, string) ([]byte, error) {
				return []byte("hostname tunn.sh\nport 22\nstricthostkeychecking ask\nuserknownhostsfile \"" + userKH + "\"\n"), nil
			},
			DialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
			},
		})
		if err != nil {
			t.Fatalf("DialRelaySSH: %v", err)
		}
		defer cl.Close()
		if usedWS {
			t.Fatal("usedWS = true, want false")
		}
		if _, err := os.Stat(RelayKnownHostsPath(dataDir)); !os.IsNotExist(err) {
			t.Fatalf("relay_known_hosts should NOT be created when ~/.ssh/known_hosts matched (stat err=%v)", err)
		}
	})

	t.Run("b_existing_mismatching_key_fails_closed_without_overwriting", func(t *testing.T) {
		t.Parallel()
		pinnedKey := newTestEd25519Signer(t)
		mitmKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, mitmKey, clientKey.PublicKey())

		home := t.TempDir()
		dataDir := t.TempDir()
		userKH := filepath.Join(home, ".ssh", "known_hosts")
		if err := os.MkdirAll(filepath.Dir(userKH), 0o700); err != nil {
			t.Fatal(err)
		}
		origContent := xknownhosts.Line([]string{"tunn.sh:22"}, pinnedKey.PublicKey()) + "\n"
		if err := os.WriteFile(userKH, []byte(origContent), 0o600); err != nil {
			t.Fatal(err)
		}

		_, _, err := DialRelaySSH(context.Background(), RelayDialOptions{
			Relay:   "tunn.sh",
			DataDir: dataDir,
			Signers: []ssh.Signer{clientKey},
			Mode:    "off",
			UserHome: func() (string, error) {
				return home, nil
			},
			RunSSHG: func(context.Context, []string, string) ([]byte, error) {
				return []byte("hostname tunn.sh\nport 22\nstricthostkeychecking accept-new\nuserknownhostsfile \"" + userKH + "\"\n"), nil
			},
			DialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
			},
		})
		if !errors.Is(err, ErrRelayHostKeyMismatch) {
			t.Fatalf("err = %v, want ErrRelayHostKeyMismatch", err)
		}
		after, err := os.ReadFile(userKH)
		if err != nil || string(after) != origContent {
			t.Fatalf("user known_hosts was mutated: got %q, want %q", string(after), origContent)
		}
		if _, err := os.Stat(RelayKnownHostsPath(dataDir)); !os.IsNotExist(err) {
			t.Fatalf("relay_known_hosts must not be created on mismatch")
		}
	})

	t.Run("c_unknown_host_pins_atomically_and_fails_closed_on_key_change_all_algos", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			mk   func(*testing.T) ssh.Signer
		}{
			{"ed25519", newTestEd25519Signer},
			{"ecdsa", newTestECDSASigner},
			{"rsa", newTestRSASigner},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				hostKey1 := tc.mk(t)
				hostKey2 := tc.mk(t)
				srv := startMiniSSHRelay(t, hostKey1, clientKey.PublicKey())

				home := t.TempDir()
				dataDir := t.TempDir()
				dial := func() (*ssh.Client, error) {
					cl, _, err := DialRelaySSH(context.Background(), RelayDialOptions{
						Relay:   "tunn.sh",
						DataDir: dataDir,
						Signers: []ssh.Signer{clientKey},
						Mode:    "off",
						UserHome: func() (string, error) {
							return home, nil
						},
						RunSSHG: func(context.Context, []string, string) ([]byte, error) {
							return []byte("hostname tunn.sh\nport 22\nstricthostkeychecking accept-new\n"), nil
						},
						DialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
							return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
						},
					})
					return cl, err
				}

				// First connect: TOFU pins to $DataDir/relay_known_hosts.
				cl1, err := dial()
				if err != nil {
					t.Fatalf("first connect (%s): %v", tc.name, err)
				}
				_ = cl1.Close()

				pinnedPath := RelayKnownHostsPath(dataDir)
				pinnedBefore, err := os.ReadFile(pinnedPath)
				if err != nil {
					t.Fatalf("read relay_known_hosts: %v", err)
				}
				wantLine := xknownhosts.Line([]string{"tunn.sh:22"}, hostKey1.PublicKey())
				if strings.TrimSpace(string(pinnedBefore)) != wantLine {
					t.Fatalf("relay_known_hosts = %q, want %q", strings.TrimSpace(string(pinnedBefore)), wantLine)
				}
				// User ~/.ssh/known_hosts must NEVER be mutated.
				if _, err := os.Stat(filepath.Join(home, ".ssh", "known_hosts")); !os.IsNotExist(err) {
					t.Fatal("~/.ssh/known_hosts was unexpectedly created")
				}

				// Second connect with same key: succeeds idempotently without duplicate line.
				cl2, err := dial()
				if err != nil {
					t.Fatalf("second connect (%s): %v", tc.name, err)
				}
				_ = cl2.Close()
				pinnedSame, _ := os.ReadFile(pinnedPath)
				if string(pinnedSame) != string(pinnedBefore) {
					t.Fatalf("relay_known_hosts changed on repeat connect:\n%s", string(pinnedSame))
				}

				// Third connect after host key rotates: MUST fail closed without overwriting.
				srv.setHostKey(hostKey2)
				if cl3, err := dial(); !errors.Is(err, ErrRelayHostKeyMismatch) {
					if cl3 != nil {
						_ = cl3.Close()
					}
					t.Fatalf("rotated key connect (%s) err = %v, want ErrRelayHostKeyMismatch", tc.name, err)
				}
				pinnedAfter, _ := os.ReadFile(pinnedPath)
				if string(pinnedAfter) != string(pinnedBefore) {
					t.Fatal("relay_known_hosts was overwritten on key mismatch")
				}
			})
		}
	})

	t.Run("c_concurrent_tofu_pins_single_line_without_corruption", func(t *testing.T) {
		t.Parallel()
		hostKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())
		home := t.TempDir()
		dataDir := t.TempDir()

		const N = 8
		var wg sync.WaitGroup
		errs := make(chan error, N)
		for range N {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cl, _, err := DialRelaySSH(context.Background(), RelayDialOptions{
					Relay:   "tunn.sh",
					DataDir: dataDir,
					Signers: []ssh.Signer{clientKey},
					Mode:    "off",
					UserHome: func() (string, error) {
						return home, nil
					},
					RunSSHG: func(context.Context, []string, string) ([]byte, error) {
						return nil, exec.ErrNotFound
					},
					DialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
						return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
					},
				})
				if cl != nil {
					_ = cl.Close()
				}
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent TOFU err: %v", err)
			}
		}
		b, err := os.ReadFile(RelayKnownHostsPath(dataDir))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(lines) != 1 {
			t.Fatalf("concurrent TOFU wrote %d lines, want 1:\n%s", len(lines), string(b))
		}
	})

	t.Run("d_strict_yes_rejects_unknown_host_without_pinning", func(t *testing.T) {
		t.Parallel()
		hostKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())
		home := t.TempDir()
		dataDir := t.TempDir()

		_, _, err := DialRelaySSH(context.Background(), RelayDialOptions{
			Relay:   "tunn.sh",
			DataDir: dataDir,
			Signers: []ssh.Signer{clientKey},
			Mode:    "off",
			UserHome: func() (string, error) {
				return home, nil
			},
			RunSSHG: func(context.Context, []string, string) ([]byte, error) {
				return []byte("hostname tunn.sh\nport 22\nstricthostkeychecking yes\nuserknownhostsfile /dev/null\n"), nil
			},
			DialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
			},
		})
		if !errors.Is(err, ErrRelayHostKeyUnknown) {
			t.Fatalf("StrictHostKeyChecking=yes err = %v, want ErrRelayHostKeyUnknown", err)
		}
		if _, err := os.Stat(RelayKnownHostsPath(dataDir)); !os.IsNotExist(err) {
			t.Fatal("StrictHostKeyChecking=yes must not create relay_known_hosts")
		}
	})

	t.Run("e_strict_no_and_off_allow_without_pinning", func(t *testing.T) {
		t.Parallel()
		for _, val := range []string{"no", "off"} {
			t.Run(val, func(t *testing.T) {
				t.Parallel()
				hostKey := newTestEd25519Signer(t)
				srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())
				home := t.TempDir()
				dataDir := t.TempDir()

				cl, _, err := DialRelaySSH(context.Background(), RelayDialOptions{
					Relay:   "tunn.sh",
					DataDir: dataDir,
					Signers: []ssh.Signer{clientKey},
					Mode:    "off",
					UserHome: func() (string, error) {
						return home, nil
					},
					RunSSHG: func(context.Context, []string, string) ([]byte, error) {
						return []byte("hostname tunn.sh\nport 22\nstricthostkeychecking " + val + "\nuserknownhostsfile /dev/null\n"), nil
					},
					DialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
						return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
					},
				})
				if err != nil {
					t.Fatalf("StrictHostKeyChecking=%s err = %v", val, err)
				}
				_ = cl.Close()
				if _, err := os.Stat(RelayKnownHostsPath(dataDir)); !os.IsNotExist(err) {
					t.Fatalf("StrictHostKeyChecking=%s must not create relay_known_hosts", val)
				}
			})
		}
	})

	t.Run("f_zero_ssh_environment_falls_back_to_raw_relay_and_relay_known_hosts", func(t *testing.T) {
		t.Parallel()
		hostKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())
		home := t.TempDir()
		dataDir := t.TempDir()

		cl, usedWS, err := DialRelaySSH(context.Background(), RelayDialOptions{
			Relay:   srv.addr,
			DataDir: dataDir,
			Signers: []ssh.Signer{clientKey},
			Mode:    "off",
			UserHome: func() (string, error) {
				return home, nil
			},
			RunSSHG: func(context.Context, []string, string) ([]byte, error) {
				return nil, exec.ErrNotFound
			},
		})
		if err != nil {
			t.Fatalf("zero-ssh DialRelaySSH: %v", err)
		}
		defer cl.Close()
		if usedWS {
			t.Fatal("usedWS = true, want false")
		}
		b, err := os.ReadFile(RelayKnownHostsPath(dataDir))
		if err != nil {
			t.Fatalf("read relay_known_hosts: %v", err)
		}
		want := xknownhosts.Line([]string{srv.addr}, hostKey.PublicKey())
		if strings.TrimSpace(string(b)) != want {
			t.Fatalf("relay_known_hosts = %q, want %q", strings.TrimSpace(string(b)), want)
		}
	})

	t.Run("g_non_22_port_formatted_as_bracketed_host_port", func(t *testing.T) {
		t.Parallel()
		hostKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())
		_, port, err := net.SplitHostPort(srv.addr)
		if err != nil {
			t.Fatal(err)
		}
		home := t.TempDir()
		dataDir := t.TempDir()

		cl, _, err := DialRelaySSH(context.Background(), RelayDialOptions{
			Relay:   "relay.example:" + port,
			DataDir: dataDir,
			Signers: []ssh.Signer{clientKey},
			Mode:    "off",
			UserHome: func() (string, error) {
				return home, nil
			},
			RunSSHG: func(context.Context, []string, string) ([]byte, error) {
				return nil, exec.ErrNotFound
			},
			DialTCP: func(ctx context.Context, addr string) (net.Conn, error) {
				if addr != "relay.example:"+port {
					t.Errorf("DialTCP addr = %q, want relay.example:%s", addr, port)
				}
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
			},
		})
		if err != nil {
			t.Fatalf("non-22 DialRelaySSH: %v", err)
		}
		_ = cl.Close()

		b, err := os.ReadFile(RelayKnownHostsPath(dataDir))
		if err != nil {
			t.Fatal(err)
		}
		wantPrefix := "[relay.example]:" + port + " "
		if !strings.HasPrefix(string(b), wantPrefix) {
			t.Fatalf("relay_known_hosts = %q, want prefix %q", string(b), wantPrefix)
		}
	})

	t.Run("h_cross_file_revoked_key_overrides_earlier_match", func(t *testing.T) {
		t.Parallel()
		hostKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())

		home := t.TempDir()
		dataDir := t.TempDir()
		userKH := filepath.Join(home, ".ssh", "known_hosts")
		globalKH := filepath.Join(home, "etc", "ssh_known_hosts")
		if err := os.MkdirAll(filepath.Dir(userKH), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(globalKH), 0o700); err != nil {
			t.Fatal(err)
		}
		matchedLine := xknownhosts.Line([]string{"tunn.sh:22"}, hostKey.PublicKey()) + "\n"
		if err := os.WriteFile(userKH, []byte(matchedLine), 0o600); err != nil {
			t.Fatal(err)
		}
		revokedLine := "@revoked " + matchedLine
		if err := os.WriteFile(globalKH, []byte(revokedLine), 0o600); err != nil {
			t.Fatal(err)
		}

		_, _, err := DialRelaySSH(context.Background(), RelayDialOptions{
			Relay:   "tunn.sh",
			DataDir: dataDir,
			Signers: []ssh.Signer{clientKey},
			Mode:    "off",
			UserHome: func() (string, error) {
				return home, nil
			},
			RunSSHG: func(context.Context, []string, string) ([]byte, error) {
				return []byte(
					"hostname tunn.sh\nport 22\nstricthostkeychecking ask\n" +
						"userknownhostsfile \"" + userKH + "\"\n" +
						"globalknownhostsfile \"" + globalKH + "\"\n",
				), nil
			},
			DialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
			},
		})
		if !errors.Is(err, ErrRelayHostKeyMismatch) {
			t.Fatalf("err = %v, want ErrRelayHostKeyMismatch", err)
		}
		if !strings.Contains(err.Error(), "revoked") {
			t.Fatalf("err = %v, want mention of revoked key", err)
		}
	})

	t.Run("i_readonly_dir_utf8_bom_global_known_hosts_verifies_without_eacces", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("directory chmod 0500 read-only check requires non-root POSIX")
		}
		hostKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())

		home := t.TempDir()
		dataDir := t.TempDir()
		etcDir := filepath.Join(home, "etc-ro")
		globalKH := filepath.Join(etcDir, "ssh_known_hosts")
		if err := os.MkdirAll(etcDir, 0o700); err != nil {
			t.Fatal(err)
		}
		line := xknownhosts.Line([]string{"tunn.sh:22"}, hostKey.PublicKey()) + "\n"
		bomContent := append([]byte{0xEF, 0xBB, 0xBF}, []byte(line)...)
		if err := os.WriteFile(globalKH, bomContent, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(etcDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(etcDir, 0o700) })

		cl, _, err := DialRelaySSH(context.Background(), RelayDialOptions{
			Relay:   "tunn.sh",
			DataDir: dataDir,
			Signers: []ssh.Signer{clientKey},
			Mode:    "off",
			UserHome: func() (string, error) {
				return home, nil
			},
			RunSSHG: func(context.Context, []string, string) ([]byte, error) {
				return []byte(
					"hostname tunn.sh\nport 22\nstricthostkeychecking yes\n" +
						"userknownhostsfile /dev/null\n" +
						"globalknownhostsfile \"" + globalKH + "\"\n",
				), nil
			},
			DialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
			},
		})
		if err != nil {
			t.Fatalf("DialRelaySSH(readonly BOM global known_hosts): %v", err)
		}
		_ = cl.Close()
	})
}

func TestDialRelaySSH443ParityHappyEyeballsAndKeepAlive(t *testing.T) {
	t.Parallel()

	clientKey := newTestEd25519Signer(t)

	t.Run("443_runs_same_option_a_host_key_check_and_rejects_mismatch", func(t *testing.T) {
		t.Parallel()
		hostKey1 := newTestEd25519Signer(t)
		hostKey2 := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey1, clientKey.PublicKey())
		home := t.TempDir()
		dataDir := t.TempDir()

		dial443 := func() (*ssh.Client, bool, error) {
			return DialRelaySSH(context.Background(), RelayDialOptions{
				Relay:   "tunn.sh",
				DataDir: dataDir,
				Signers: []ssh.Signer{clientKey},
				Mode:    "always",
				UserHome: func() (string, error) {
					return home, nil
				},
				RunSSHG: func(context.Context, []string, string) ([]byte, error) {
					return nil, exec.ErrNotFound
				},
				WSURLFn: func(string) (string, bool) {
					return "ws://mock-443", true
				},
				DialWS: func(ctx context.Context, _ string, _ ssh.Signer) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
				},
			})
		}

		// First connect over :443 pins hostKey1.
		cl, usedWS, err := dial443()
		if err != nil {
			t.Fatalf("first :443 dial: %v", err)
		}
		_ = cl.Close()
		if !usedWS {
			t.Fatal("usedWS = false, want true")
		}

		// Second connect after hostKey changes MUST fail closed even on :443.
		srv.setHostKey(hostKey2)
		if cl2, _, err := dial443(); !errors.Is(err, ErrRelayHostKeyMismatch) {
			if cl2 != nil {
				_ = cl2.Close()
			}
			t.Fatalf(":443 rotated key err = %v, want ErrRelayHostKeyMismatch", err)
		}
	})

	t.Run("happy_eyeballs_auto_blackhole_22_wins_on_443", func(t *testing.T) {
		t.Parallel()
		hostKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())
		dataDir := t.TempDir()

		cl, usedWS, err := DialRelaySSH(context.Background(), RelayDialOptions{
			Relay:   "tunn.sh",
			DataDir: dataDir,
			Signers: []ssh.Signer{clientKey},
			Mode:    "auto",
			UserHome: func() (string, error) {
				return t.TempDir(), nil
			},
			RunSSHG: func(context.Context, []string, string) ([]byte, error) {
				return nil, exec.ErrNotFound
			},
			WSURLFn: func(string) (string, bool) {
				return "ws://mock-443", true
			},
			DialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
			DialWS: func(ctx context.Context, _ string, _ ssh.Signer) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
			},
		})
		if err != nil {
			t.Fatalf("auto Happy Eyeballs dial: %v", err)
		}
		defer cl.Close()
		if !usedWS {
			t.Fatal("usedWS = false, want true when :22 is blackholed")
		}
	})

	t.Run("keepalive_closes_unresponsive_client", func(t *testing.T) {
		t.Parallel()
		hostKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())
		srv.replyKA.Store(false)

		cl, _, err := DialRelaySSH(context.Background(), RelayDialOptions{
			Relay:              "tunn.sh",
			DataDir:            t.TempDir(),
			Signers:            []ssh.Signer{clientKey},
			Mode:               "off",
			KeepAliveInterval:  30 * time.Millisecond,
			KeepAliveMaxMisses: 2,
			UserHome: func() (string, error) {
				return t.TempDir(), nil
			},
			RunSSHG: func(context.Context, []string, string) ([]byte, error) {
				return nil, exec.ErrNotFound
			},
			DialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.addr)
			},
		})
		if err != nil {
			t.Fatalf("DialRelaySSH: %v", err)
		}
		defer cl.Close()

		waitDone := make(chan error, 1)
		go func() { waitDone <- cl.Wait() }()
		select {
		case <-waitDone:
		case <-time.After(3 * time.Second):
			t.Fatal("keepalive did not close unresponsive ssh.Client")
		}
		if srv.kaCount.Load() == 0 {
			t.Fatal("server never received keepalive@openssh.com request")
		}
	})

	t.Run("ssh_g_hostname_and_port_override_routes_tcp", func(t *testing.T) {
		t.Parallel()
		hostKey := newTestEd25519Signer(t)
		srv := startMiniSSHRelay(t, hostKey, clientKey.PublicKey())
		h, p, err := net.SplitHostPort(srv.addr)
		if err != nil {
			t.Fatal(err)
		}
		cl, usedWS, err := DialRelaySSH(context.Background(), RelayDialOptions{
			Relay:   "tunnsrv",
			DataDir: t.TempDir(),
			Signers: []ssh.Signer{clientKey},
			Mode:    "auto",
			UserHome: func() (string, error) {
				return t.TempDir(), nil
			},
			Getenv: func(string) string { return "" },
			RunSSHG: func(context.Context, []string, string) ([]byte, error) {
				return []byte("hostname " + h + "\nport " + p + "\nstricthostkeychecking no\nuserknownhostsfile /dev/null\n"), nil
			},
		})
		if err != nil {
			t.Fatalf("DialRelaySSH(alias): %v", err)
		}
		defer cl.Close()
		if usedWS {
			t.Fatal("usedWS = true, want false for custom-port ssh -G alias")
		}
	})
}

func TestPinRelayHostKeyRevokedAndMismatch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	khPath := RelayKnownHostsPath(dir)
	key1 := newTestEd25519Signer(t).PublicKey()
	key2 := newTestEd25519Signer(t).PublicKey()

	// Existing @revoked entry in relay_known_hosts -> ErrRelayHostKeyMismatch ("revoked"), file untouched.
	revokedContent := "@revoked " + xknownhosts.Line([]string{"tunn.sh:22"}, key1) + "\n"
	if err := os.WriteFile(khPath, []byte(revokedContent), 0o600); err != nil {
		t.Fatal(err)
	}
	err := pinRelayHostKey(khPath, "tunn.sh:22", key1)
	if !errors.Is(err, ErrRelayHostKeyMismatch) || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("pinRelayHostKey(revoked) = %v, want ErrRelayHostKeyMismatch mentioning revoked", err)
	}
	if got, err := os.ReadFile(khPath); err != nil || string(got) != revokedContent {
		t.Fatalf("pinRelayHostKey(revoked) mutated file: got %q", string(got))
	}

	// Existing different key in relay_known_hosts -> rich ErrRelayHostKeyMismatch with expected fingerprint, file untouched.
	pinnedPath := filepath.Join(t.TempDir(), RelayKnownHostsFileName)
	pinnedContent := xknownhosts.Line([]string{"tunn.sh:22"}, key1) + "\n"
	if err := os.WriteFile(pinnedPath, []byte(pinnedContent), 0o600); err != nil {
		t.Fatal(err)
	}
	err = pinRelayHostKey(pinnedPath, "tunn.sh:22", key2)
	if !errors.Is(err, ErrRelayHostKeyMismatch) || !strings.Contains(err.Error(), ssh.FingerprintSHA256(key1)) {
		t.Fatalf("pinRelayHostKey(mismatch) = %v, want ErrRelayHostKeyMismatch with expected fingerprint", err)
	}
	if got, err := os.ReadFile(pinnedPath); err != nil || string(got) != pinnedContent {
		t.Fatalf("pinRelayHostKey(mismatch) mutated file: got %q", string(got))
	}
}
