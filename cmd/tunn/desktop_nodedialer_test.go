package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/knownhosts"
	"tunn.sh/internal/webproxy"
	"tunn.sh/internal/x/link/dial"
)

func testEd25519Signer(t *testing.T) (ssh.Signer, string, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	return signer, line, keyPath
}

// startInProcessNodeSSHD serves a minimal SSH server that authenticates
// callerPub and forwards direct-tcpip channels to loopback.
func startInProcessNodeSSHD(t *testing.T, hostSigner ssh.Signer, callerPub ssh.PublicKey) string {
	t.Helper()
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) != string(callerPub.Marshal()) {
				return nil, errors.New("unauthorized caller key")
			}
			return &ssh.Permissions{}, nil
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go func() {
					for req := range reqs {
						if req.WantReply {
							_ = req.Reply(req.Type == "keepalive@openssh.com", nil)
						}
					}
				}()
				for nc := range chans {
					if nc.ChannelType() != "direct-tcpip" {
						_ = nc.Reject(ssh.Prohibited, "unsupported")
						continue
					}
					var payload struct {
						Host     string
						Port     uint32
						OrigHost string
						OrigPort uint32
					}
					if err := ssh.Unmarshal(nc.ExtraData(), &payload); err != nil {
						_ = nc.Reject(ssh.ConnectionFailed, "bad payload")
						continue
					}
					target, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(payload.Port))), 2*time.Second)
					if err != nil {
						_ = nc.Reject(ssh.ConnectionFailed, "tunn: "+err.Error())
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						_ = target.Close()
						continue
					}
					go ssh.DiscardRequests(creqs)
					go func() {
						defer ch.Close()
						defer target.Close()
						go func() {
							_, _ = io.Copy(target, ch)
							if cw, ok := target.(interface{ CloseWrite() error }); ok {
								_ = cw.CloseWrite()
							}
						}()
						_, _ = io.Copy(ch, target)
					}()
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

type closeTrackConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeTrackConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func newTestDesktopNodeDialer(
	t *testing.T,
	dataDir, homeDir, callerKeyPath string,
	onSSHGHost func(host string),
	dialFn func(ctx context.Context, cfg dial.Config) (net.Conn, error),
) *desktopNodeDialer {
	t.Helper()
	return &desktopNodeDialer{
		relay:    "tunn.sh",
		logw:     io.Discard,
		dataDir:  func() string { return dataDir },
		cacheDir: func() string { return dataDir },
		stateDir: func() string { return dataDir },
		userHome: func() (string, error) { return homeDir, nil },
		signerDeps: exitSignerDeps{
			RunSSHG: func(_ context.Context, host string) ([]byte, error) {
				if onSSHGHost != nil {
					onSSHGHost(host)
				}
				return []byte(fmt.Sprintf("identityfile %s\nidentitiesonly yes\nidentityagent none\n", callerKeyPath)), nil
			},
			UserHome: func() (string, error) { return homeDir, nil },
			Getenv:   func(string) string { return "" },
		},
		buildDial: func(_ context.Context, target string) dial.Config {
			return dial.Config{Relay: "tunn.sh", Target: target, Port: "22"}
		},
		dialFn:   dialFn,
		ensureKH: knownhosts.Ensure,
		verifyKH: knownhosts.Verify,
	}
}

func TestDesktopNodeDialerColdPinAndForward(t *testing.T) {
	t.Parallel()
	hostSigner, hostKeyLine, _ := testEd25519Signer(t)
	callerSigner, _, callerKeyPath := testEd25519Signer(t)

	sshdAddr := startInProcessNodeSSHD(t, hostSigner, callerSigner.PublicKey())
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello-from-inprocess-node")
	}))
	defer backend.Close()
	u, _ := url.Parse(backend.URL)
	backendPort, _ := strconv.Atoi(u.Port())

	dataDir := t.TempDir()
	homeDir := t.TempDir()
	var gotSSHGHost atomic.Value

	nd := newTestDesktopNodeDialer(t, dataDir, homeDir, callerKeyPath, func(host string) {
		gotSSHGHost.Store(host)
	}, func(ctx context.Context, cfg dial.Config) (net.Conn, error) {
		if cfg.OnHostKey != nil {
			cfg.OnHostKey(hostKeyLine)
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", sshdAddr)
	})

	h, err := webproxy.NewHandler(webproxy.Config{
		Addr:              "127.0.0.1:0",
		Dialer:            nd,
		KeepaliveInterval: -1,
	}, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer h.Close()

	conn, err := h.DialNode(context.Background(), "laptop", backendPort)
	if err != nil {
		t.Fatalf("DialNode: %v", err)
	}
	defer conn.Close()

	if _, err := io.WriteString(conn, fmt.Sprintf("GET / HTTP/1.1\r\nHost: localhost:%d\r\nConnection: close\r\n\r\n", backendPort)); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "hello-from-inprocess-node") {
		t.Fatalf("response = %q, want hello-from-inprocess-node", string(raw))
	}

	// Verify per-node ConfigHost was resolved via ssh -G.
	if got, _ := gotSSHGHost.Load().(string); got != "laptop.tunn" {
		t.Fatalf("ssh -G ConfigHost = %q, want laptop.tunn", got)
	}

	// Verify known_hosts was pinned on first connect.
	if err := knownhosts.Verify(knownhosts.Path(dataDir), "laptop.tunn", "22", hostSigner.PublicKey()); err != nil {
		t.Fatalf("knownhosts.Verify after cold connect = %v, want nil", err)
	}
}

func TestDesktopNodeDialerOnHostKeyMismatchFailsClosed(t *testing.T) {
	t.Parallel()
	_, hostKey1Line, _ := testEd25519Signer(t)
	hostSigner2, hostKey2Line, _ := testEd25519Signer(t)
	callerSigner, _, callerKeyPath := testEd25519Signer(t)

	sshdAddr := startInProcessNodeSSHD(t, hostSigner2, callerSigner.PublicKey())
	dataDir := t.TempDir()
	homeDir := t.TempDir()
	khPath := knownhosts.Path(dataDir)
	if err := knownhosts.Ensure(khPath, "laptop.tunn", "22", hostKey1Line); err != nil {
		t.Fatalf("seed known_hosts: %v", err)
	}

	var tracked *closeTrackConn
	nd := newTestDesktopNodeDialer(t, dataDir, homeDir, callerKeyPath, nil, func(ctx context.Context, cfg dial.Config) (net.Conn, error) {
		if cfg.OnHostKey != nil {
			cfg.OnHostKey(hostKey2Line)
		}
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", sshdAddr)
		if err != nil {
			return nil, err
		}
		tracked = &closeTrackConn{Conn: c}
		return tracked, nil
	})

	h, err := webproxy.NewHandler(webproxy.Config{
		Addr:              "127.0.0.1:0",
		Dialer:            nd,
		KeepaliveInterval: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	_, err = h.DialNode(context.Background(), "laptop", 3000)
	if !errors.Is(err, knownhosts.ErrHostKeyMismatch) {
		t.Fatalf("DialNode err = %v, want ErrHostKeyMismatch", err)
	}
	if tracked == nil || !tracked.closed.Load() {
		t.Fatal("transport conn was not closed after host-key mismatch")
	}

	status, _, body := h.FormatDialError("laptop", 3000, err)
	if status != http.StatusBadGateway || !strings.Contains(body, "Host key verification failed") {
		t.Fatalf("FormatDialError = (%d, %q), want 502 Host key verification failed", status, body)
	}
}

func TestDesktopNodeDialerInnerSSHHostKeyMismatchFailsClosed(t *testing.T) {
	t.Parallel()
	_, hostKey1Line, _ := testEd25519Signer(t)
	hostSigner2, _, _ := testEd25519Signer(t) // server presents key2 while relay authenticated key1
	callerSigner, _, callerKeyPath := testEd25519Signer(t)

	sshdAddr := startInProcessNodeSSHD(t, hostSigner2, callerSigner.PublicKey())
	dataDir := t.TempDir()
	homeDir := t.TempDir()

	var tracked *closeTrackConn
	nd := newTestDesktopNodeDialer(t, dataDir, homeDir, callerKeyPath, nil, func(ctx context.Context, cfg dial.Config) (net.Conn, error) {
		if cfg.OnHostKey != nil {
			cfg.OnHostKey(hostKey1Line)
		}
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", sshdAddr)
		if err != nil {
			return nil, err
		}
		tracked = &closeTrackConn{Conn: c}
		return tracked, nil
	})

	h, err := webproxy.NewHandler(webproxy.Config{
		Addr:              "127.0.0.1:0",
		Dialer:            nd,
		KeepaliveInterval: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	_, err = h.DialNode(context.Background(), "laptop", 3000)
	if !errors.Is(err, knownhosts.ErrHostKeyMismatch) {
		t.Fatalf("DialNode err = %v, want ErrHostKeyMismatch", err)
	}
	if tracked == nil || !tracked.closed.Load() {
		t.Fatal("transport conn was not closed after inner SSH host-key mismatch")
	}

	status, _, body := h.FormatDialError("laptop", 3000, err)
	if status != http.StatusBadGateway || !strings.Contains(body, "Host key verification failed") {
		t.Fatalf("FormatDialError = (%d, %q), want 502 Host key verification failed", status, body)
	}
}

func TestDesktopNodeDialerPureRelayFallbackKnownHosts(t *testing.T) {
	t.Parallel()
	hostSigner1, hostKey1Line, _ := testEd25519Signer(t)
	hostSigner2, hostKey2Line, _ := testEd25519Signer(t)
	callerSigner, _, callerKeyPath := testEd25519Signer(t)

	sshd1 := startInProcessNodeSSHD(t, hostSigner1, callerSigner.PublicKey())
	sshd2 := startInProcessNodeSSHD(t, hostSigner2, callerSigner.PublicKey())

	dialNoOnHostKey := func(addr string) func(context.Context, dial.Config) (net.Conn, error) {
		return func(ctx context.Context, _ dial.Config) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}
	}

	t.Run("managed_known_hosts_match", func(t *testing.T) {
		t.Parallel()
		dataDir, homeDir := t.TempDir(), t.TempDir()
		if err := knownhosts.Ensure(knownhosts.Path(dataDir), "laptop.tunn", "22", hostKey1Line); err != nil {
			t.Fatal(err)
		}
		nd := newTestDesktopNodeDialer(t, dataDir, homeDir, callerKeyPath, nil, dialNoOnHostKey(sshd1))
		cl, rel, err := nd.Dial(context.Background(), "laptop", nil)
		if err != nil {
			t.Fatalf("Dial(managed match) = %v, want nil", err)
		}
		_ = cl.Close()
		rel()
	})

	t.Run("managed_mismatch_blocks_user_fallback", func(t *testing.T) {
		t.Parallel()
		dataDir, homeDir := t.TempDir(), t.TempDir()
		if err := knownhosts.Ensure(knownhosts.Path(dataDir), "laptop.tunn", "22", hostKey1Line); err != nil {
			t.Fatal(err)
		}
		userKH := filepath.Join(homeDir, ".ssh", "known_hosts")
		if err := knownhosts.Ensure(userKH, "laptop.tunn", "22", hostKey2Line); err != nil {
			t.Fatal(err)
		}
		nd := newTestDesktopNodeDialer(t, dataDir, homeDir, callerKeyPath, nil, dialNoOnHostKey(sshd2))
		_, _, err := nd.Dial(context.Background(), "laptop", nil)
		if !errors.Is(err, knownhosts.ErrHostKeyMismatch) {
			t.Fatalf("Dial(managed mismatch) = %v, want ErrHostKeyMismatch", err)
		}
	})

	t.Run("user_known_hosts_fallback_when_absent_from_managed", func(t *testing.T) {
		t.Parallel()
		dataDir, homeDir := t.TempDir(), t.TempDir()
		userKH := filepath.Join(homeDir, ".ssh", "known_hosts")
		if err := knownhosts.Ensure(userKH, "laptop.tunn", "22", hostKey1Line); err != nil {
			t.Fatal(err)
		}
		nd := newTestDesktopNodeDialer(t, dataDir, homeDir, callerKeyPath, nil, dialNoOnHostKey(sshd1))
		cl, rel, err := nd.Dial(context.Background(), "laptop", nil)
		if err != nil {
			t.Fatalf("Dial(user known_hosts fallback) = %v, want nil", err)
		}
		_ = cl.Close()
		rel()
	})

	t.Run("unknown_in_both_fails_closed", func(t *testing.T) {
		t.Parallel()
		dataDir, homeDir := t.TempDir(), t.TempDir()
		nd := newTestDesktopNodeDialer(t, dataDir, homeDir, callerKeyPath, nil, dialNoOnHostKey(sshd1))
		_, _, err := nd.Dial(context.Background(), "laptop", nil)
		if !errors.Is(err, knownhosts.ErrHostKeyUnknown) {
			t.Fatalf("Dial(unknown) = %v, want ErrHostKeyUnknown", err)
		}
	})
}
