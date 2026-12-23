package link_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/listener"
)

type sshChanConn struct {
	ssh.Channel
}

func (c sshChanConn) LocalAddr() net.Addr                { return dummyAddr("ssh-local") }
func (c sshChanConn) RemoteAddr() net.Addr               { return dummyAddr("ssh-remote") }
func (c sshChanConn) SetDeadline(t time.Time) error      { return nil }
func (c sshChanConn) SetReadDeadline(t time.Time) error  { return nil }
func (c sshChanConn) SetWriteDeadline(t time.Time) error { return nil }

// TestFastRedialRecoversFromBlackholedPooledRelayConnAfterDetach reproduces the
// mobile fastRedial/relaySetupTimeout collision:
//   - Session establishes over pooled SSH relay connection #1.
//   - Connection #1 drops, detaching the session and latching detachAt.
//   - Redial retires #1 and dials pooled SSH connection #2 (createdAt > detachAt),
//     whose TCP/SSH handshake succeeds but whose direct-tcpip OpenChannel is
//     silently blackholed.
//   - Because fastRedialRelayTimeout > relaySetupTimeout, relayssh.setup's
//     5s bound expires while the caller context is still alive, retires #2,
//     and withRelay immediately dials connection #3 and recovers in one redial
//     (instead of looping forever on the dead #2 until 30s keepalive fires).
func TestFastRedialRecoversFromBlackholedPooledRelayConnAfterDetach(t *testing.T) {
	t.Parallel()

	ln, err := listener.New(listener.Config{
		HostKey:     genEd25519(t),
		StunPrimary: "off",
		DisableMDNS: true,
		OnStream: func(_ context.Context, c net.Conn) {
			defer c.Close()
			_, _ = io.Copy(c, c)
		},
	})
	if err != nil {
		t.Fatalf("listener.New: %v", err)
	}
	lnCtx, lnCancel := context.WithCancel(context.Background())
	go ln.Start(lnCtx)
	t.Cleanup(func() {
		lnCancel()
		_ = ln.Close()
	})

	serverSigner, err := ssh.NewSignerFromKey(genEd25519(t))
	if err != nil {
		t.Fatalf("server signer: %v", err)
	}
	clientSigner, err := ssh.NewSignerFromKey(genEd25519(t))
	if err != nil {
		t.Fatalf("client signer: %v", err)
	}

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return nil, nil
		},
	}
	srvCfg.AddHostKey(serverSigner)

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen relay: %v", err)
	}
	t.Cleanup(func() { _ = tcpLn.Close() })

	var (
		connNum   atomic.Int32
		conn1Mu   sync.Mutex
		conn1Raw  net.Conn
		conn2Hit  = make(chan struct{})
		conn2Once sync.Once
		stopCh    = make(chan struct{})
	)
	t.Cleanup(func() { close(stopCh) })

	go func() {
		for {
			raw, err := tcpLn.Accept()
			if err != nil {
				return
			}
			n := connNum.Add(1)
			if n == 1 {
				conn1Mu.Lock()
				conn1Raw = raw
				conn1Mu.Unlock()
			}
			go func(raw net.Conn, n int32) {
				defer raw.Close()
				sc, chans, reqs, err := ssh.NewServerConn(raw, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)

				for nc := range chans {
					switch nc.ChannelType() {
					case "direct-tcpip":
						if n == 2 {
							// Silently blackhole OpenChannel on pooled conn #2
							// (which was created AFTER detachAt).
							conn2Once.Do(func() { close(conn2Hit) })
							<-stopCh
							return
						}
						ch, dreqs, err := nc.Accept()
						if err != nil {
							return
						}
						go ssh.DiscardRequests(dreqs)
						go ln.ServeResume(sshChanConn{Channel: ch})
					case "session":
						ch, sreqs, err := nc.Accept()
						if err != nil {
							return
						}
						go func(ch ssh.Channel, sreqs <-chan *ssh.Request) {
							defer ch.Close()
							for r := range sreqs {
								if r.Type != "exec" {
									if r.WantReply {
										_ = r.Reply(false, nil)
									}
									continue
								}
								var p struct{ Command string }
								_ = ssh.Unmarshal(r.Payload, &p)
								if p.Command != "signal" {
									_ = r.Reply(false, nil)
									return
								}
								_ = r.Reply(true, nil)
								scanner := bufio.NewScanner(ch)
								enc := json.NewEncoder(ch)
								for scanner.Scan() {
									var req proto.SignalReq
									if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
										return
									}
									switch req.Op {
									case proto.SignalOpPunch:
										var preq link.PunchReq
										_ = json.Unmarshal(req.Payload, &preq)
										// Model a relay-only node: drop the caller's candidates before
										// HandlePunch so the listener does not spray punch probes at
										// them. A spray reveals this node's UDP endpoint to the caller,
										// which then races a direct QUIC link to it; when that direct leg
										// wins the initial dial race (seen on Windows runners), the
										// session never rides pooled relay conn #1 and severing conn #1
										// cannot detach it. Stripping the candidates leaves the relay as
										// the only reachable path.
										preq.Candidates = nil
										presp := ln.HandlePunch(lnCtx, preq)
										presp.Candidates = nil
										rawPayload, _ := json.Marshal(presp)
										_ = enc.Encode(proto.SignalResp{
											ID:      req.ID,
											OK:      true,
											Payload: rawPayload,
										})
									default:
										_ = enc.Encode(proto.SignalResp{
											ID:    req.ID,
											OK:    false,
											Error: "unsupported op",
										})
									}
								}
								return
							}
						}(ch, sreqs)
					default:
						_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
					}
				}
			}(raw, n)
		}
	}()

	pool := &relayssh.RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })

	rc := relayssh.NewRelayClient(relayssh.RelayClientConfig{
		Relay:      tcpLn.Addr().String(),
		User:       "tunn",
		Target:     "node.tunn",
		Port:       "22",
		Signer:     clientSigner,
		HostKey:    ssh.FixedHostKey(serverSigner.PublicKey()),
		HostKeyPin: ssh.FingerprintSHA256(serverSigner.PublicKey()),
		Pool:       pool,
	})

	linkEvents := make(chan bool, 16)
	var dialAttempts atomic.Int32
	var (
		routeMu   sync.Mutex
		routeKind string
	)
	routeNow := func() string {
		routeMu.Lock()
		defer routeMu.Unlock()
		return routeKind
	}
	// requireRelayRoute asserts the live path is the central relay. The test
	// severs pooled relay conn #1 to trigger the detach, so a link that came
	// up on any other path (e.g. a direct QUIC leg learned from the punch
	// spray) would silently make the detach untestable.
	requireRelayRoute := func(phase string) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			if got := routeNow(); got == "relay" {
				return
			}
			select {
			case <-deadline:
				t.Fatalf("%s link is on route kind %q, want \"relay\": the test severs pooled relay conn #1 to detach it", phase, routeNow())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer dialCancel()

	conn, err := dial.Dial(dialCtx, dial.Config{
		Relay:            tcpLn.Addr().String(),
		Target:           "node.tunn",
		StunPrimary:      "off",
		StunSecondary:    "off",
		DisableMDNS:      true,
		DisablePeerRelay: true,
		DisableUpgrade:   true,
		Log:              io.Discard,
		RelayTransport:   rc,
		OnRoute: func(rt link.Route) {
			routeMu.Lock()
			routeKind = rt.Kind
			routeMu.Unlock()
		},
		OnLink: func(up bool) {
			select {
			case linkEvents <- up:
			default:
			}
		},
		OnReconnect: func(st link.ReconnectStatus) {
			if st.Phase == "dial" {
				dialAttempts.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatalf("dial.Dial: %v", err)
	}
	defer conn.Close()

	// Wait for initial link up and verify echo over pooled conn #1.
	waitLink := func(want bool, timeout time.Duration) {
		t.Helper()
		deadline := time.After(timeout)
		for {
			select {
			case up := <-linkEvents:
				if up == want {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for OnLink(%v) (connNum=%d, dialAttempts=%d)", want, connNum.Load(), dialAttempts.Load())
			}
		}
	}
	waitLink(true, 5*time.Second)
	requireRelayRoute("initial")

	if _, err := conn.Write([]byte("before-detach")); err != nil {
		t.Fatalf("Write before detach: %v", err)
	}
	buf := make([]byte, len("before-detach"))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("Read before detach: %v", err)
	}
	if string(buf) != "before-detach" {
		t.Fatalf("got %q, want %q", buf, "before-detach")
	}

	// Sever pooled conn #1 to trigger detach (latching detachAt).
	conn1Mu.Lock()
	c1 := conn1Raw
	conn1Mu.Unlock()
	if c1 == nil {
		t.Fatal("expected pooled conn #1 to be established")
	}
	_ = c1.Close()

	waitLink(false, 5*time.Second)

	// Confirm redial hit the blackholed pooled conn #2 (created after detachAt).
	select {
	case <-conn2Hit:
	case <-time.After(5 * time.Second):
		t.Fatalf("redial never reached blackholed conn #2 (connNum=%d)", connNum.Load())
	}

	// Recovery must retire conn #2 after relaySetupTimeout (5s) and dial conn #3
	// promptly — well before the 30s keepalive interval.
	waitLink(true, 10*time.Second)
	requireRelayRoute("recovered")

	if _, err := conn.Write([]byte("after-detach")); err != nil {
		t.Fatalf("Write after detach: %v", err)
	}
	afterBuf := make([]byte, len("after-detach"))
	if _, err := io.ReadFull(conn, afterBuf); err != nil {
		t.Fatalf("Read after detach: %v", err)
	}
	if string(afterBuf) != "after-detach" {
		t.Fatalf("got %q, want %q", afterBuf, "after-detach")
	}
	if got := connNum.Load(); got < 3 {
		t.Fatalf("relay TCP connections = %d, want >= 3 (must have retired blackholed #2 and dialed #3)", got)
	}
	if n := ln.ResumeSessionCount(); n != 1 {
		t.Fatalf("ResumeSessionCount = %d, want 1", n)
	}
}
