// Command loadgen is tunn.sh's load generator: it drives one edge with many
// concurrent relayed sessions and reports the traffic it pushed.
//
// It is deliberately a separate process from the edge (cmd/tunn.sh): the real
// capacity measurement runs the generator on another machine, and the local
// harness (e2e/tools/loadtest) runs it the same way, as a child process, so the
// shape never changes between the two.
//
// A caller here is what `ssh -J tunnsrv gpu.tunn '<cmd>'` is: an SSH client
// that authenticates to the edge as a room member, opens a `direct-tcpip`
// channel to the pseudo-host `<name>.tunn`, and runs a nested SSH session on
// the relayed stream (the node's embedded SSH server is the far end). The
// edge's own cost is the relay of those bytes, so the generator only measures
// what it pushed and pulled; the edge's CPU, RSS and syscalls are sampled by
// whoever owns the edge process (e2e/tools/loadtest locally, a remote machine in the
// real measurement).
//
// Usage:
//
//	loadgen --relay 127.0.0.1:2222 --key admin_key --node gpu \
//	        --sessions 64 --warmup 5s --duration 20s --packet 4096 --out m.json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

func main() {
	var (
		relay    = flag.String("relay", "", "edge address, host:port (required)")
		keyPath  = flag.String("key", "", "caller private key file, OpenSSH or PEM (required)")
		user     = flag.String("user", "loadgen", "SSH user name sent to the edge (unused by tunn.sh)")
		nodes    = flag.String("node", "", "target node name(s), comma-separated (required)")
		sessions = flag.Int("sessions", 1, "concurrent caller sessions to hold")
		warmup   = flag.Duration("warmup", 3*time.Second, "settle time after the sessions are up, excluded from the rates")
		duration = flag.Duration("duration", 10*time.Second, "measured window")
		packet   = flag.Int("packet", 4096, "application frame size in bytes (the unit of packets/s)")
		cmd      = flag.String("cmd", "cat", "command run on the node; it must echo stdin to stdout")
		out      = flag.String("out", "", "write the result JSON here as well as stdout")
		quiet    = flag.Bool("quiet", false, "no progress on stderr")
	)
	flag.Parse()
	if *relay == "" || *keyPath == "" || *nodes == "" {
		flag.Usage()
		os.Exit(2)
	}
	if *packet <= 0 {
		*packet = 4096
	}
	logf := func(format string, a ...any) {
		if !*quiet {
			fmt.Fprintf(os.Stderr, format+"\n", a...)
		}
	}

	pem, err := os.ReadFile(*keyPath)
	if err != nil {
		fatal(err)
	}
	signer, err := gossh.ParsePrivateKey(pem)
	if err != nil {
		fatal(fmt.Errorf("parse %s: %w", *keyPath, err))
	}
	targets := splitList(*nodes)

	res := &result{Server: *relay, Key: *keyPath, Nodes: targets, Requested: *sessions, Packet: *packet}
	start := time.Now()

	live, fails, firstErr := establish(*relay, *user, signer, targets, *sessions, *packet, *cmd, logf)
	res.Established, res.Failed = len(live), fails
	res.EstablishSeconds = time.Since(start).Seconds()
	if firstErr != nil {
		res.Errors = append(res.Errors, firstErr.Error())
	}
	if len(live) == 0 {
		fatal(fmt.Errorf("no session could be established (%d failed): %v", fails, firstErr))
	}
	logf("established %d/%d sessions in %s", len(live), *sessions, time.Since(start).Round(time.Millisecond))

	if *warmup > 0 {
		time.Sleep(*warmup)
	}
	var out0, in0 int64
	for _, s := range live {
		out0 += s.bytesOut.Load()
		in0 += s.bytesIn.Load()
	}
	t0 := time.Now()
	time.Sleep(*duration)
	t1 := time.Now()
	var out1, in1 int64
	for _, s := range live {
		out1 += s.bytesOut.Load()
		in1 += s.bytesIn.Load()
	}

	res.WindowSeconds = t1.Sub(t0).Seconds()
	res.WindowStartNS, res.WindowEndNS = t0.UnixNano(), t1.UnixNano()
	res.BytesOut, res.BytesIn = out1-out0, in1-in0
	if res.WindowSeconds > 0 {
		total := float64(res.BytesOut + res.BytesIn)
		res.MBps = total / res.WindowSeconds / 1e6
		res.Packets = int64(total/float64(*packet) + 0.5)
		res.PacketsPerSec = total / float64(*packet) / res.WindowSeconds
	}
	res.SessionsEnded = countEnded(live)

	stopAll(live)

	b, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
	if *out != "" {
		if err := os.WriteFile(*out, append(b, '\n'), 0o600); err != nil {
			fatal(err)
		}
	}
	logf("sessions %d · %.1f MB/s · %.0f packets/s · %.2f GiB moved", res.Established, res.MBps, res.PacketsPerSec,
		float64(res.BytesOut+res.BytesIn)/(1<<30))
	if res.SessionsEnded > 0 {
		logf("WARNING: %d session(s) ended before the window closed", res.SessionsEnded)
	}
	if res.Failed > 0 {
		logf("WARNING: %d session(s) failed to establish", res.Failed)
	}
}

// ── a live relayed session ─────────────────────────────────────────────────

// session is one caller holding a relayed session: the outer SSH connection
// to the edge, the direct-tcpip channel it relays, the nested SSH client on
// that channel, and the node-side command echoing the payload back.
type session struct {
	outer *gossh.Client
	inner *gossh.Client
	sshc  *gossh.Session

	bytesIn  atomic.Int64 // node → caller
	bytesOut atomic.Int64 // caller → node
	ended    atomic.Bool  // the session stopped before the run ended
}

// establish opens n sessions, up to dialConcurrency at a time, retrying each
// a few times; it returns the live ones, how many never came up, and the
// first establishment error.
func establish(server, user string, signer gossh.Signer, targets []string, n, packet int, cmd string, logf func(string, ...any)) ([]*session, int, error) {
	const (
		dialConcurrency = 24
		attempts        = 3
	)

	var (
		mu    sync.Mutex
		live  []*session
		fails int
		first error
	)
	sem := make(chan struct{}, dialConcurrency)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			target := targets[i%len(targets)]
			var last error
			for attempt := range attempts {
				if attempt > 0 {
					time.Sleep(time.Duration(attempt) * 250 * time.Millisecond)
				}
				s, err := dial(server, user, signer, target, packet, cmd)
				if err == nil {
					mu.Lock()
					live = append(live, s)
					mu.Unlock()
					return
				}
				last = err
			}
			mu.Lock()
			fails++
			if first == nil {
				first = fmt.Errorf("node %s: %w", target, last)
			}
			mu.Unlock()
			logf("session %d failed: %v", i, last)
		}(i)
	}
	wg.Wait()
	return live, fails, first
}

// dial opens one relayed session and starts its payload pump.
func dial(server, user string, signer gossh.Signer, target string, packet int, cmd string) (*session, error) {
	cfg := &gossh.ClientConfig{
		User:            user,
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         15 * time.Second,
	}
	outer, err := gossh.Dial("tcp", server, cfg)
	if err != nil {
		return nil, fmt.Errorf("edge: %w", err)
	}
	fwd := struct {
		DestAddr   string
		DestPort   uint32
		OriginAddr string
		OriginPort uint32
	}{target + ".tunn", 22, "127.0.0.1", 0}
	ch, reqs, err := outer.OpenChannel("direct-tcpip", gossh.Marshal(&fwd))
	if err != nil {
		outer.Close()
		return nil, fmt.Errorf("open %s.tunn: %w", target, err)
	}
	go gossh.DiscardRequests(reqs)

	innerConn, chans, ireqs, err := gossh.NewClientConn(streamConn{ch}, target+".tunn", cfg)
	if err != nil {
		ch.Close()
		outer.Close()
		return nil, fmt.Errorf("nested ssh to %s: %w", target, err)
	}
	inner := gossh.NewClient(innerConn, chans, ireqs)
	sshc, err := inner.NewSession()
	if err != nil {
		inner.Close()
		outer.Close()
		return nil, fmt.Errorf("node %s session: %w", target, err)
	}
	stdin, err := sshc.StdinPipe()
	if err != nil {
		sshc.Close()
		inner.Close()
		outer.Close()
		return nil, err
	}
	stdout, err := sshc.StdoutPipe()
	if err != nil {
		sshc.Close()
		inner.Close()
		outer.Close()
		return nil, err
	}
	if err := sshc.Start(cmd); err != nil {
		sshc.Close()
		inner.Close()
		outer.Close()
		return nil, fmt.Errorf("node %s exec %q: %w", target, cmd, err)
	}

	s := &session{outer: outer, inner: inner, sshc: sshc}
	go func() {
		if _, err := io.Copy(&countWriter{w: stdin, n: &s.bytesOut}, &cycleReader{buf: make([]byte, packet)}); err != nil {
			s.ended.Store(true)
		}
	}()
	go func() {
		if _, err := io.Copy(&countWriter{w: io.Discard, n: &s.bytesIn}, stdout); err != nil {
			s.ended.Store(true)
		}
	}()
	go func() { _ = sshc.Wait() }()
	return s, nil
}

func stopAll(s []*session) {
	for _, x := range s {
		_ = x.sshc.Close()
		_ = x.inner.Close()
		_ = x.outer.Close()
	}
}

func countEnded(s []*session) int {
	n := 0
	for _, x := range s {
		if x.ended.Load() {
			n++
		}
	}
	return n
}

// streamConn adapts a relayed SSH channel to the net.Conn a nested SSH
// client needs; the channel has no addresses or deadlines of its own.
type streamConn struct{ gossh.Channel }

type nodeAddr struct{}

func (nodeAddr) Network() string                    { return "tunn-splice" }
func (nodeAddr) String() string                     { return "node" }
func (streamConn) LocalAddr() net.Addr              { return nodeAddr{} }
func (streamConn) RemoteAddr() net.Addr             { return nodeAddr{} }
func (streamConn) SetDeadline(time.Time) error      { return nil }
func (streamConn) SetReadDeadline(time.Time) error  { return nil }
func (streamConn) SetWriteDeadline(time.Time) error { return nil }

// countWriter counts the bytes it forwards.
type countWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// cycleReader is an endless stream of buf, one frame per Read: it is the
// application packet the load is made of.
type cycleReader struct{ buf []byte }

func (c *cycleReader) Read(p []byte) (int, error) {
	n := copy(p, c.buf)
	return n, nil
}

// ── result ─────────────────────────────────────────────────────────────────

type result struct {
	Server string   `json:"server"`
	Key    string   `json:"key"`
	Nodes  []string `json:"nodes"`
	Packet int      `json:"packet"`

	Requested     int `json:"requested"`
	Established   int `json:"established"`
	Failed        int `json:"failed"`
	SessionsEnded int `json:"sessions_ended"`

	EstablishSeconds float64 `json:"establish_s"`
	WindowSeconds    float64 `json:"window_s"`
	WindowStartNS    int64   `json:"window_start_unix_nano"`
	WindowEndNS      int64   `json:"window_end_unix_nano"`

	BytesOut int64 `json:"bytes_out"`
	BytesIn  int64 `json:"bytes_in"`

	Packets       int64   `json:"packets"`
	PacketsPerSec float64 `json:"packets_per_s"`
	MBps          float64 `json:"mb_per_s"`

	Errors []string `json:"errors,omitempty"`
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "loadgen:", err)
	os.Exit(1)
}
