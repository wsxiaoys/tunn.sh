package dial

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// writeFakeSSH writes a stand-in `ssh` (for `-W` relay fallback) and builds an
// isolated signalClient backed by an in-process signal proxy that answers
// `punch` with punchResp and logs every invocation.
func writeFakeSSH(t *testing.T, punchResp string, relayBanner bool) (ssh, log string, sig *signalClient) {
	t.Helper()
	rtDir := shortTempDir(t, "sigrt")
	dir := t.TempDir()
	ssh = filepath.Join(dir, "ssh")
	log = filepath.Join(dir, "log")
	body := "#!/bin/sh\n" +
		"echo \"$@\" >> " + shQuote(log) + "\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = -W ]; then\n"
	if relayBanner {
		body += "    printf 'SSH-2.0-fake\\r\\n'\n    cat\n    exit 0\n"
	}
	body += "    exit 1\n  fi\ndone\nexit 1\n"
	if err := os.WriteFile(ssh, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	sig = &signalClient{
		runtimeDir: rtDir,
		spawnFn: func(relay, sock string) error {
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return err
			}
			upLocal, upRemote := net.Pipe()
			t.Cleanup(func() {
				_ = upRemote.Close()
				_ = ln.Close()
			})
			go serveSignalMux(context.Background(), ln, upLocal, time.Minute, nil)
			go func() {
				br := bufio.NewReader(upRemote)
				for {
					var req proto.SignalReq
					if err := proto.ReadSignalReq(br, &req); err != nil {
						return
					}
					f, _ := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
					if f != nil {
						_, _ = fmt.Fprintf(f, "signal %s %s\n", req.Op, req.Target)
						_ = f.Close()
					}
					if req.Op == proto.SignalOpPunch {
						_ = proto.WriteSignalResp(upRemote, proto.SignalResp{
							ID:      req.ID,
							OK:      true,
							Payload: json.RawMessage(punchResp),
						})
						continue
					}
					_ = proto.WriteSignalResp(upRemote, proto.SignalResp{
						ID:    req.ID,
						OK:    false,
						Error: "unsupported op in fake ssh",
					})
				}
			}()
			return nil
		},
	}
	return ssh, log, sig
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, _ := os.ReadFile(path)
	return string(b)
}

// TestRunDirect proves the direct leg wins over QUIC: with a candidate serving
// the rung-2 preface, the bytes are echoed back over the QUIC stream and the
// relay `ssh -W` is never invoked (zero relay bytes).
func TestRunDirect(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := punchRespJSON(node.hostKeyLine, "host", "127.0.0.1", node.port)
	ssh, log, sig := writeFakeSSH(t, resp, true)

	var out bytes.Buffer
	start := time.Now()
	err := Run(context.Background(), Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		SSH: []string{"/bin/sh", ssh}, CacheDir: t.TempDir(), StunPrimary: "off",
		Stdin: strings.NewReader("hello\n"), Stdout: &out, Log: io.Discard,
		HeadStart: 3 * time.Second,
		signal:    sig,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "hello\n" {
		t.Fatalf("echo = %q, want %q", out.String(), "hello\n")
	}
	if d := time.Since(start); d >= time.Second {
		t.Errorf("direct link took %s; it should not wait for the relay", d)
	}
	if l := readLog(t, log); strings.Contains(l, "-W") {
		t.Errorf("the relay fallback ran on a direct link; invocations:\n%s", l)
	}
}

// TestRunFallback proves an unreachable candidate falls back to the relay: the
// `ssh -W` leg is used and the node's banner plus the echoed bytes come back.
func TestRunFallback(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := punchRespJSON(node.hostKeyLine, "host", "127.0.0.1", 1) // an unreachable port
	ssh, log, sig := writeFakeSSH(t, resp, true)

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		SSH: []string{"/bin/sh", ssh}, CacheDir: t.TempDir(), StunPrimary: "off",
		Stdin: strings.NewReader("hello\n"), Stdout: &out, Log: io.Discard,
		HeadStart: 50 * time.Millisecond,
		signal:    sig,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "SSH-2.0-fake") || !strings.Contains(out.String(), "hello\n") {
		t.Fatalf("relay output = %q", out.String())
	}
	if l := readLog(t, log); !strings.Contains(l, "-W") {
		t.Errorf("the relay fallback did not run; invocations:\n%s", l)
	}
}

// TestRunNoPath: a refused punch and a relay that dies makes Run return an
// error instead of hanging.
func TestRunNoPath(t *testing.T) {
	t.Parallel()
	ssh, _, sig := writeFakeSSH(t, `{"ok":false,"error":"no such node"}`, false)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		SSH: []string{"/bin/sh", ssh}, CacheDir: t.TempDir(), StunPrimary: "off",
		Stdin: strings.NewReader(""), Stdout: io.Discard, Log: io.Discard,
		HeadStart: 20 * time.Millisecond,
		signal:    sig,
	})
	if err == nil {
		t.Fatal("Run with no path returned nil")
	}
}

// TestOrderCandidates: a candidate on a local subnet is ranked before a remote
// one, and an unparsable host last.
func TestOrderCandidates(t *testing.T) {
	t.Parallel()
	local := netiface.List()
	cands := []proto.Candidate{
		{Type: "host", Host: "203.0.113.5", Port: 22},
		{Type: "host", Host: "not-an-ip", Port: 22},
	}
	if len(local) > 0 {
		cands = append(cands, proto.Candidate{Type: "host", Host: local[0].IP.String(), Port: 22})
	}
	got := orderCandidates(cands)
	if len(got) != len(cands) {
		t.Fatalf("orderCandidates returned %d candidates, want %d", len(got), len(cands))
	}
	if got[len(got)-1].Host != "not-an-ip" {
		t.Errorf("unparsable host not last: %+v", got)
	}
	if len(local) > 0 && got[0].Host != local[0].IP.String() {
		t.Errorf("same-subnet candidate not first: %+v", got)
	}
}

// TestSSHArgOrder: -W is an ssh flag and must precede the relay host (BSD/macOS
// getopt stops parsing flags at the host), whereas the punch remote command
// must follow the host.
func TestSSHArgOrder(t *testing.T) {
	t.Parallel()
	c := &sshCLI{relay: "tunn.sh:2222", target: "gpu.tunn", port: "22"}

	rel := c.relayArgs("")
	wIdx, hostIdx := -1, -1
	for i, a := range rel {
		if a == "-W" {
			wIdx = i
		}
		if a == "tunn.sh" {
			hostIdx = i
		}
	}
	if wIdx < 0 || hostIdx < 0 || wIdx >= hostIdx {
		t.Fatalf("relayArgs = %v; want -W before host", rel)
	}
}

// TestStunLegs: dial's relay splitting feeds stun.ResolveLegs so an explicit
// server wins, then the environment, then (for the primary) the relay host or
// "off" for a loopback relay; secondaries fall back to DefaultSecondaries.
func TestStunLegs(t *testing.T) {
	host, _ := splitRelay("tunn.sh")
	p, secs := stun.ResolveLegs(stun.LegsConfig{RelayHost: host})
	if p != "tunn.sh:3478" {
		t.Errorf("relay-derived primary = %q", p)
	}
	if len(secs) != len(stun.DefaultSecondaries) || secs[0] != stun.DefaultSecondaries[0] {
		t.Errorf("secondary default = %v, want %v", secs, stun.DefaultSecondaries)
	}
	p, _ = stun.ResolveLegs(stun.LegsConfig{Primary: "1.2.3.4:3478", RelayHost: host})
	if p != "1.2.3.4:3478" {
		t.Errorf("explicit primary = %q", p)
	}
	loopHost, _ := splitRelay("127.0.0.1:2222")
	p, _ = stun.ResolveLegs(stun.LegsConfig{RelayHost: loopHost})
	if p != "off" {
		t.Errorf("loopback primary = %q, want off", p)
	}
	t.Setenv("TUNN_STUN", "9.9.9.9:3478")
	p, _ = stun.ResolveLegs(stun.LegsConfig{RelayHost: loopHost})
	if p != "9.9.9.9:3478" {
		t.Errorf("env primary = %q", p)
	}
}

// TestRaceSkipsWanWhenNotPunchable: with no host candidates and WAN punching
// unavailable, the race goes straight to the relay (no extra wait) instead of
// probing the srflx.
func TestRaceSkipsWanWhenNotPunchable(t *testing.T) {
	t.Parallel()
	r := &runner{cfg: Config{Target: "x", HeadStart: 50 * time.Millisecond, WanWindow: 700 * time.Millisecond}}
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	p := peer{wan: false, cands: []proto.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	go func() { _, _ = r.race(ctx, p) }()
	select {
	case <-relayCh:
		if d := time.Since(start); d > 400*time.Millisecond {
			t.Errorf("relay started after %s; a non-punchable node should skip the WAN window", d)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("relay was not started; WAN window was not skipped")
	}
}

// TestRaceUsesWanWindowWhenPunchable: with a punchable node and a srflx
// candidate, the relay is deferred until the WAN window elapses (so the punch
// gets its chance).
func TestRaceUsesWanWindowWhenPunchable(t *testing.T) {
	t.Parallel()
	r := &runner{cfg: Config{Target: "x", HeadStart: 30 * time.Millisecond, WanWindow: 300 * time.Millisecond}}
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	p := peer{wan: true, cands: []proto.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	go func() { _, _ = r.race(ctx, p) }()
	select {
	case <-relayCh:
		d := time.Since(start)
		if d < 250*time.Millisecond {
			t.Errorf("relay started after %s; want the WAN window (~300ms) to elapse first", d)
		}
	case <-time.After(time.Second):
		t.Fatal("relay was never started")
	}
}

// TestRaceSkipsHeadStartWithoutLocalLan: a node on another network still
// advertises private host addresses, but none shares a subnet with the caller,
// so the race must not spend the head start before escalating to the relay.
func TestRaceSkipsHeadStartWithoutLocalLan(t *testing.T) {
	t.Parallel()
	r := &runner{cfg: Config{Target: "x", HeadStart: 600 * time.Millisecond}}
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	// A private address that cannot share a subnet with any real interface.
	p := peer{cands: []proto.Candidate{{Type: "host", Host: "fd00:db8::1", Port: 9}}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	go func() { _, _ = r.race(ctx, p) }()
	select {
	case <-relayCh:
		if d := time.Since(start); d > 300*time.Millisecond {
			t.Errorf("relay started after %s; a non-local LAN candidate must not get the 600ms head start", d)
		}
	case <-time.After(time.Second):
		t.Fatal("relay was never started")
	}
}

// TestRaceKeepsHeadStartForLocalLan: a loopback (same-host) host candidate, and
// any candidate on a local subnet, keep the full head start so a reachable LAN
// path wins the race before the relay is ever started.
func TestRaceKeepsHeadStartForLocalLan(t *testing.T) {
	t.Parallel()
	hosts := []string{"127.0.0.1"}
	if local := netiface.List(); len(local) > 0 {
		hosts = append(hosts, local[0].IP.String())
	}
	for _, host := range hosts {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			r := &runner{cfg: Config{Target: "x", HeadStart: 300 * time.Millisecond}}
			relayCh := make(chan struct{}, 1)
			r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

			p := peer{cands: []proto.Candidate{{Type: "host", Host: host, Port: 9}}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			start := time.Now()
			go func() { _, _ = r.race(ctx, p) }()
			select {
			case <-relayCh:
				if d := time.Since(start); d < 250*time.Millisecond {
					t.Errorf("relay started after %s; a local LAN candidate should get the full 300ms head start", d)
				}
			case <-time.After(time.Second):
				t.Fatal("relay was never started")
			}
		})
	}
}

// TestIsLocalCandidate: loopback counts as local even though netiface.List omits
// it, a same-subnet address counts, and an off-subnet private address does not.
func TestIsLocalCandidate(t *testing.T) {
	t.Parallel()
	local := []netiface.Addr{{
		IP:     netip.MustParseAddr("192.168.1.10"),
		Prefix: netip.MustParsePrefix("192.168.1.0/24"),
	}}
	cases := []struct {
		host string
		want bool
	}{
		{"127.0.0.1", true},
		{"::1", true},
		{"192.168.1.50", true},
		{"192.0.2.1", false},
		{"10.9.9.9", false},
		{"not-an-ip", false},
	}
	for _, tc := range cases {
		got := isLocalCandidate(local, proto.Candidate{Type: "host", Host: tc.host, Port: 9})
		if got != tc.want {
			t.Errorf("isLocalCandidate(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
	if !hasLocalLan(local, []proto.Candidate{{Type: "host", Host: "192.0.2.1"}, {Type: "host", Host: "::1"}}) {
		t.Error("hasLocalLan missed a loopback candidate in the set")
	}
	if hasLocalLan(local, []proto.Candidate{{Type: "host", Host: "192.0.2.1"}}) {
		t.Error("hasLocalLan reported a local match for an off-subnet address")
	}
}

// punchRespJSON marshals a node PunchResp embedding a host key and one candidate.
func punchRespJSON(hostKeyLine, typ, host string, port int) string {
	return fmt.Sprintf(`{"ok":true,"host_key":%q,"candidates":[{"type":%q,"host":%q,"port":%d}]}`,
		hostKeyLine, typ, host, port)
}

// TestControlPathFitsSunPathWithLongTMPDIR verifies that a macOS-length TMPDIR
// (/var/folders/.../T/) does not push the ControlMaster socket path past the
// 104-byte Unix domain socket limit once ssh expands %C (40 chars) and appends
// its temporary bind suffix (~17 chars).
func TestControlPathFitsSunPathWithLongTMPDIR(t *testing.T) {
	t.Setenv("TMPDIR", "/var/folders/ab/cdef0123456789abcdefghijklmnop/T/")
	c := &sshCLI{}
	got := c.controlPath()
	// Replace "%C" (2 bytes) with a 40-char SHA1 hex + 17-char OpenSSH temp suffix.
	expandedLen := len(got) - 2 + 40 + 17
	if expandedLen >= 104 {
		t.Fatalf("controlPath %q expands to %d bytes (>= 104-byte macOS sun_path limit)", got, expandedLen)
	}
}

// blockingRelayTransport records when DialRelay starts and blocks until its
// detached context is cancelled (or an optional release channel fires).
type blockingRelayTransport struct {
	started   chan struct{}
	ctxDone   chan struct{}
	startOnce sync.Once
	doneOnce  sync.Once
}

func (b *blockingRelayTransport) StartPunch(context.Context) (RelayPunch, error) {
	return nil, errors.New("unused")
}

func (b *blockingRelayTransport) DialRelay(ctx context.Context) (duplex, error) {
	b.startOnce.Do(func() { close(b.started) })
	<-ctx.Done()
	b.doneOnce.Do(func() { close(b.ctxDone) })
	return nil, ctx.Err()
}

func (b *blockingRelayTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay"}, nil
}

// TestRaceModeCancelAbortsDetachedRelay verifies that cancelling the race
// context aborts an in-flight detached DialRelay transport rather than leaking
// it.
func TestRaceModeCancelAbortsDetachedRelay(t *testing.T) {
	t.Setenv("TUNN_PEER_RELAY", "0")
	tr := &blockingRelayTransport{
		started: make(chan struct{}),
		ctxDone: make(chan struct{}),
	}
	r := &runner{
		cfg:       Config{Target: "gpu.tunn", Log: io.Discard, HeadStart: 10 * time.Millisecond},
		transport: tr,
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := r.race(ctx, peer{})
		errCh <- err
	}()

	select {
	case <-tr.started:
	case <-time.After(2 * time.Second):
		t.Fatal("DialRelay never started")
	}
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("race err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("race did not return after cancel")
	}
	select {
	case <-tr.ctxDone:
	case <-time.After(2 * time.Second):
		t.Fatal("detached DialRelay context was not cancelled when race context ended")
	}
}

func TestOrderCandidatesRankAndDedupe(t *testing.T) {
	t.Parallel()
	in := []proto.Candidate{
		{Type: "host", Host: "not-an-ip", Port: 5000},
		{Type: "host", Host: "10.255.254.1", Port: 5000},
		{Type: "host", Host: "2001:db8::1", Port: 5000},
		{Type: "srflx", Host: "2001:db8::1", Port: 5000}, // duplicate (Host, Port)
		{Type: "host", Host: "127.0.0.1", Port: 5000},
	}
	got := orderCandidates(in)
	want := []string{"127.0.0.1", "2001:db8::1", "10.255.254.1", "not-an-ip"}
	if len(got) != len(want) {
		t.Fatalf("orderCandidates len = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i, w := range want {
		if got[i].Host != w {
			t.Fatalf("orderCandidates[%d] = %q, want %q (all=%v)", i, got[i].Host, w, got)
		}
	}
}

func TestCandidatePartitionPublicHostAndV6Srflx(t *testing.T) {
	t.Parallel()
	cands := []proto.Candidate{
		{Type: "host", Host: "10.255.254.2", Port: 5000},
		{Type: "host", Host: "fd00::1", Port: 5000},
		{Type: "host", Host: "2001:db8::2", Port: 5000},
		{Type: "srflx", Host: "2001:db8::2", Port: 5000},
		{Type: "srflx", Host: "198.51.100.2", Port: 40000},
	}
	lan := lanHostCandidates(cands)
	if len(lan) != 2 || lan[0].Host != "10.255.254.2" || lan[1].Host != "fd00::1" {
		t.Fatalf("lanHostCandidates = %+v, want private v4 + ULA only", lan)
	}
	wd := wanDirectCandidates(cands)
	if len(wd) != 1 || wd[0].Host != "2001:db8::2" || wd[0].Type != "srflx" {
		t.Fatalf("wanDirectCandidates = %+v, want deduped 2001:db8::2 srflx", wd)
	}
	wp := wanPunchCandidates(cands)
	if len(wp) != 1 || wp[0].Host != "198.51.100.2" {
		t.Fatalf("wanPunchCandidates = %+v, want 198.51.100.2 srflx", wp)
	}
}
