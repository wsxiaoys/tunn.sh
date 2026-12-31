//go:build unix

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/usersvc"
)

// TestUnifiedDaemonUpgradeStopsExposeSSHBeforeExec verifies on Unix that active
// in-process exposeSupervisor SSH sessions are cleanly torn down (cancelling
// tcpip-forward and closing the SSH connection) and daemon locks/sockets are
// released before ExecSelf is invoked.
func TestUnifiedDaemonUpgradeStopsExposeSSHBeforeExec(t *testing.T) {
	_, stateDir := statusEnv(t)
	withAppDeps(t)

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}

	var connActive atomic.Bool
	var connStarted atomic.Bool
	var cancelForwardSeen atomic.Bool

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized")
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
				ssc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				connActive.Store(true)
				defer func() {
					connActive.Store(false)
					_ = ssc.Close()
				}()
				go func() {
					for req := range reqs {
						switch req.Type {
						case "tcpip-forward":
							if req.WantReply {
								_ = req.Reply(true, ssh.Marshal(&struct{ Port uint32 }{Port: 80}))
							}
						case "cancel-tcpip-forward":
							cancelForwardSeen.Store(true)
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
						default:
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
						}
					}
				}()
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for req := range chReqs {
							if req.Type == "shell" || req.Type == "exec" {
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
								_, _ = io.WriteString(ch, "tunn.sh expose active:\n  https://web.expose.example.com\n")
								connStarted.Store(true)
								_ = ssc.Wait()
								return
							} else if req.WantReply {
								_ = req.Reply(false, nil)
							}
						}
					}()
				}
			}(c)
		}
	}()

	p := prefs.Default()
	p.Relay = ln.Addr().String()
	p.Node.Enabled = true
	p.Device.Enabled = false
	p.Expose = []prefs.ExposeRule{
		{Name: "web", Target: "127.0.0.1:8080"},
	}
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

	triggerUpgrade := make(chan struct{})
	var execCalled atomic.Bool
	var execErr atomic.Pointer[string]
	newBin := filepath.Join(env.CacheDir(), selfupdate.BinaryName())
	sockPath := daemonSockPath()

	supCfg := daemonSupervisorConfig{
		Mode:    daemonModeUnified,
		NoPanel: true,
		Deps: daemonDeps{
			NodeStopTimeout: 5 * time.Second,
			FetchRoomInfo:   func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
			ExposeNetmon:    func(context.Context) (<-chan netmon.Change, func()) { return nil, func() {} },
			ExposeStart: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
				spec.Mode = "off"
				return startSSHExposeProcessWithDial(ctx, spec, func(dctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
					opts.Signers = []ssh.Signer{clientSigner}
					opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
					opts.UserHome = func() (string, error) { return env.DataDir(), nil }
					return sshresolve.DialRelaySSH(dctx, opts)
				})
			},
			RunNode: func(ctx context.Context, cfg node.Config) error {
				select {
				case <-triggerUpgrade:
				case <-ctx.Done():
					return nil
				}
				if err := cfg.OnUpgradeReady(newBin); err != nil {
					return err
				}
				<-ctx.Done()
				return nil
			},
			RefreshInstall: func(node.Config, usersvc.Spec) {},
			ExecSelf: func(string, []string, []string) error {
				execCalled.Store(true)
				var errs []string
				deadline := time.Now().Add(2 * time.Second)
				for connActive.Load() && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if connActive.Load() {
					errs = append(errs, "expose in-process SSH connection survived ExecSelf")
				}
				if node.DaemonRunning(stateDir) {
					errs = append(errs, "daemon.pid lock still held at ExecSelf")
				}
				if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
					errs = append(errs, fmt.Sprintf("daemon.sock still exists at ExecSelf (err=%v)", err))
				}
				if len(errs) > 0 {
					s := strings.Join(errs, "; ")
					execErr.Store(&s)
				}
				return nil
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- runUnifiedDaemon(ctx, supCfg, io.Discard)
	}()

	waitForCond(t, 5*time.Second, "expose in-process SSH session connected", func() bool {
		return connStarted.Load() && connActive.Load()
	})

	close(triggerUpgrade)

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("runUnifiedDaemon exit = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runUnifiedDaemon hung waiting for upgrade handoff")
	}
	if !execCalled.Load() {
		t.Fatal("ExecSelf was not called")
	}
	if msg := execErr.Load(); msg != nil {
		t.Fatal(*msg)
	}
	if !cancelForwardSeen.Load() {
		t.Fatal("expected cancel-tcpip-forward before ExecSelf")
	}
}
