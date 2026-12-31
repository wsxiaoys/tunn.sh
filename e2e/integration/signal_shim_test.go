package integration

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

// signalShimSpec configures how the e2e in-process SSH signal shim intercepts
// `signal` sessions for tests that need to fake or rewrite signaling responses.
type signalShimSpec struct {
	// FakePunchResp, when non-empty, answers `punch` ops locally with this raw
	// JSON PunchResp instead of forwarding them to the relay (unless
	// PunchSwitchFile exists).
	FakePunchResp string `json:"fake_punch_resp,omitempty"`
	// PunchSwitchFile, when non-empty and present on disk, disables
	// FakePunchResp so subsequent `punch` ops pass through to the real relay.
	PunchSwitchFile string `json:"punch_switch_file,omitempty"`
	// SymmetricCaller rewrites outgoing `punch` request candidates to an
	// unreachable TEST-NET-1 address and rewrites incoming `punch` response
	// "host" candidates to "srflx".
	SymmetricCaller bool `json:"symmetric_caller,omitempty"`
	// ConeResolve rewrites incoming `resolve` response NAT to "cone" and
	// "host" candidates to "srflx".
	ConeResolve bool `json:"cone_resolve,omitempty"`
}

// writeSignalShimSSH starts an in-process Go SSH signal shim in front of the
// test relay for `home`, points `Host tunn.sh` in `home/.ssh/config` at the
// shim port so `tunn _signal` (which uses in-process DialRelaySSH + `ssh -G`)
// routes `signal` sessions through the shim, and installs a `home/bin/ssh`
// wrapper that keeps `ssh -W` pointing directly at the real relay port while
// optionally recording `-W` PIDs to pidFile.
func writeSignalShimSSH(t *testing.T, home string, spec signalShimSpec, pidFile string) {
	t.Helper()
	realSSH, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, ".ssh", "config")
	cfgRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfgStr := string(cfgRaw)
	realPort, keyPath := parseCallerConfigPortAndKey(t, cfgStr)

	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read caller key %s: %v", keyPath, err)
	}
	clientSigner, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		t.Fatalf("parse caller key %s: %v", keyPath, err)
	}

	shimPort := startInProcessSignalShimServer(t, net.JoinHostPort("127.0.0.1", realPort), clientSigner, spec)

	// Rewrite Host tunn.sh's Port to the shim port so `ssh -G tunn.sh` (used
	// by DialRelaySSH inside `tunn _signal`) dials the in-process shim.
	updatedCfg := replaceFirstPortLine(cfgStr, realPort, strconv.Itoa(shimPort))
	if err := os.WriteFile(cfgPath, []byte(updatedCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	var pidLine string
	if pidFile != "" {
		pidLine = "  if [ \"$a\" = -W ]; then is_w=1; echo $$ >> " + shQuote(pidFile) + "; fi\n"
	} else {
		pidLine = "  if [ \"$a\" = -W ]; then is_w=1; fi\n"
	}
	shim := "#!/bin/sh\n" +
		"is_w=0\n" +
		"for a in \"$@\"; do\n" +
		pidLine +
		"done\n" +
		"if [ \"$is_w\" = 1 ]; then\n" +
		"  exec " + shQuote(realSSH) + " -F " + shQuote(cfgPath) + " -o Port=" + shQuote(realPort) + " \"$@\"\n" +
		"fi\n" +
		"exec " + shQuote(realSSH) + " -F " + shQuote(cfgPath) + " \"$@\"\n"
	if err := writeExecFile(filepath.Join(home, "bin", "ssh"), []byte(shim)); err != nil {
		t.Fatal(err)
	}
}

func parseCallerConfigPortAndKey(t *testing.T, cfg string) (port, keyPath string) {
	t.Helper()
	for _, line := range strings.Split(cfg, "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) < 2 {
			continue
		}
		if port == "" && strings.EqualFold(f[0], "Port") {
			port = f[1]
		}
		if keyPath == "" && strings.EqualFold(f[0], "IdentityFile") {
			keyPath = f[1]
		}
	}
	if port == "" || keyPath == "" {
		t.Fatalf("could not extract Port/IdentityFile from caller ssh config:\n%s", cfg)
	}
	return port, keyPath
}

func replaceFirstPortLine(cfg, oldPort, newPort string) string {
	lines := strings.Split(cfg, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "Port "+oldPort {
			lines[i] = strings.Replace(line, "Port "+oldPort, "Port "+newPort, 1)
			break
		}
	}
	return strings.Join(lines, "\n")
}

func startInProcessSignalShimServer(t *testing.T, upstreamAddr string, clientSigner ssh.Signer, spec signalShimSpec) int {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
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
			go serveSignalShimConn(c, srvCfg, upstreamAddr, clientSigner, spec)
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port
}

func serveSignalShimConn(conn net.Conn, srvCfg *ssh.ServerConfig, upstreamAddr string, clientSigner ssh.Signer, spec signalShimSpec) {
	defer conn.Close()
	ssc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
	if err != nil {
		return
	}
	defer ssc.Close()
	go func() {
		for r := range reqs {
			if r.WantReply {
				_ = r.Reply(true, nil)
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
		go handleSignalShimSession(ssc.User(), ch, chReqs, upstreamAddr, clientSigner, spec)
	}
}

func handleSignalShimSession(user string, ch ssh.Channel, chReqs <-chan *ssh.Request, upstreamAddr string, clientSigner ssh.Signer, spec signalShimSpec) {
	defer ch.Close()
	for req := range chReqs {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}
		if user == "" {
			user = "tunn"
		}
		upClient, err := ssh.Dial("tcp", upstreamAddr, &ssh.ClientConfig{
			User:            user,
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		})
		if err != nil {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}
		defer upClient.Close()
		upSess, err := upClient.NewSession()
		if err != nil {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}
		defer upSess.Close()
		upIn, err := upSess.StdinPipe()
		if err != nil {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}
		upOut, err := upSess.StdoutPipe()
		if err != nil {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}
		if err := upSess.Start(payload.Command); err != nil {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}
		if req.WantReply {
			_ = req.Reply(true, nil)
		}
		if payload.Command == "signal" {
			proxySignalStream(ch, ch, upOut, upIn, spec)
		} else {
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = io.Copy(ch, upOut)
			}()
			_, _ = io.Copy(upIn, ch)
			_ = upIn.Close()
			wg.Wait()
		}
		_ = upSess.Wait()
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&struct{ Status uint32 }{Status: 0}))
		return
	}
}

func proxySignalStream(clientIn io.Reader, clientOut io.Writer, upOut io.Reader, upIn io.WriteCloser, spec signalShimSpec) {
	var (
		outMu sync.Mutex
		opsMu sync.Mutex
		ops   = map[uint64]string{}
	)
	writeOut := func(resp proto.SignalResp) error {
		outMu.Lock()
		defer outMu.Unlock()
		return proto.WriteSignalResp(clientOut, resp)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		br := bufio.NewReader(upOut)
		for {
			var resp proto.SignalResp
			if err := proto.ReadSignalResp(br, &resp); err != nil {
				return
			}
			opsMu.Lock()
			op := ops[resp.ID]
			delete(ops, resp.ID)
			opsMu.Unlock()
			if resp.OK {
				switch op {
				case proto.SignalOpPunch:
					if spec.SymmetricCaller {
						var pr link.PunchResp
						if err := json.Unmarshal(resp.Payload, &pr); err == nil {
							for i := range pr.Candidates {
								if pr.Candidates[i].Type == "host" {
									pr.Candidates[i].Type = "srflx"
								}
							}
							if b, err := json.Marshal(pr); err == nil {
								resp.Payload = b
							}
						}
					}
				case proto.SignalOpResolve:
					if spec.ConeResolve {
						var ri proto.ResolveInfo
						if err := json.Unmarshal(resp.Payload, &ri); err == nil {
							ri.NAT = "cone"
							for i := range ri.Candidates {
								if ri.Candidates[i].Type == "host" {
									ri.Candidates[i].Type = "srflx"
								}
							}
							if b, err := json.Marshal(ri); err == nil {
								resp.Payload = b
							}
						}
					}
				}
			}
			if err := writeOut(resp); err != nil {
				return
			}
		}
	}()

	br := bufio.NewReader(clientIn)
	for {
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			break
		}
		if req.Op == proto.SignalOpPunch && spec.FakePunchResp != "" {
			switched := false
			if spec.PunchSwitchFile != "" {
				if _, err := os.Stat(spec.PunchSwitchFile); err == nil {
					switched = true
				}
			}
			if !switched {
				_ = writeOut(proto.SignalResp{
					ID:      req.ID,
					OK:      true,
					Payload: json.RawMessage(spec.FakePunchResp),
				})
				continue
			}
		}
		if req.Op == proto.SignalOpPunch && spec.SymmetricCaller {
			var pr link.PunchReq
			if err := json.Unmarshal(req.Payload, &pr); err == nil {
				pr.Candidates = []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}}
				if b, err := json.Marshal(pr); err == nil {
					req.Payload = b
				}
			}
		}
		opsMu.Lock()
		ops[req.ID] = req.Op
		opsMu.Unlock()
		if err := proto.WriteSignalReq(upIn, req); err != nil {
			break
		}
	}
	_ = upIn.Close()
	<-done
}
