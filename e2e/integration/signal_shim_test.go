package integration

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

const signalShimEnv = "TUNN_E2E_SIGNAL_SHIM"

// signalShimSpec configures how the e2e `ssh` shim intercepts `ssh ... signal`
// for tests that need to fake or rewrite signaling responses.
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

// writeSignalShimSSH installs a wrapper `home/bin/ssh` that intercepts
// `ssh ... signal` via the test binary (TestMain) with spec, optionally logs
// `-W` PIDs to pidFile, and delegates every other ssh invocation to the real
// ssh with `-F <home>/.ssh/config`.
func writeSignalShimSSH(t *testing.T, home string, spec signalShimSpec, pidFile string) {
	t.Helper()
	realSSH, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, ".ssh", "config")
	var pidLine string
	if pidFile != "" {
		pidLine = "for a in \"$@\"; do\n" +
			"  if [ \"$a\" = -W ]; then echo $$ >> " + shQuote(pidFile) + "; fi\n" +
			"done\n"
	}
	shim := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = signal ]; then\n" +
		"    " + signalShimEnv + "=" + shQuote(string(specJSON)) + " exec " + shQuote(testBin) + " " + shQuote(realSSH) + " -F " + shQuote(cfgPath) + " \"$@\"\n" +
		"  fi\n" +
		"done\n" +
		pidLine +
		"exec " + shQuote(realSSH) + " -F " + shQuote(cfgPath) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(home, "bin", "ssh"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
}

// runSignalShim runs inside the test binary when invoked by writeSignalShimSSH
// for `ssh ... signal`. os.Args[1:] is the real ssh argv.
func runSignalShim() {
	var spec signalShimSpec
	if err := json.Unmarshal([]byte(os.Getenv(signalShimEnv)), &spec); err != nil {
		fmt.Fprintln(os.Stderr, "signal shim spec:", err)
		os.Exit(2)
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "signal shim: missing ssh command")
		os.Exit(2)
	}
	cmd := exec.Command(os.Args[1], os.Args[2:]...)
	cmd.Stderr = os.Stderr
	upIn, err := cmd.StdinPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "signal shim stdin:", err)
		os.Exit(2)
	}
	upOut, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "signal shim stdout:", err)
		os.Exit(2)
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "signal shim start:", err)
		os.Exit(2)
	}

	var (
		outMu sync.Mutex
		opsMu sync.Mutex
		ops   = map[uint64]string{}
	)
	writeOut := func(resp proto.SignalResp) error {
		outMu.Lock()
		defer outMu.Unlock()
		return proto.WriteSignalResp(os.Stdout, resp)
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

	br := bufio.NewReader(os.Stdin)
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
	_ = cmd.Wait()
}
