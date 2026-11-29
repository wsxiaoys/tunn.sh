package dial

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
)

// startPrefaceEcho listens on an ephemeral loopback port, answers the direct
// preface, and then echoes whatever the caller sends — a stand-in for the node
// behind a direct link.
func startPrefaceEcho(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				v, err := proto.ReadDirectHello(c)
				if err != nil {
					return
				}
				if err := proto.WriteDirectAck(c, v); err != nil {
					return
				}
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// writeFakeSSH writes a stand-in `ssh`: it logs every invocation, answers
// `resolve` with resolveJSON, and, when the `${-W}` arg is present, prints a
// banner (if banner) and echoes stdin — a stand-in for the relay path.
func writeFakeSSH(t *testing.T, resolveJSON string, banner bool) (ssh, log string) {
	t.Helper()
	dir := t.TempDir()
	ssh = filepath.Join(dir, "ssh")
	log = filepath.Join(dir, "log")
	body := "#!/bin/sh\n" +
		"echo \"$@\" >> " + shQuote(log) + "\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = resolve ]; then printf '%s\\n' " + shQuote(resolveJSON) + "; exit 0; fi\n" +
		"  if [ \"$a\" = -W ]; then\n"
	if banner {
		body += "    printf 'SSH-2.0-fake\\r\\n'\n    cat\n    exit 0\n"
	}
	body += "    exit 1\n  fi\ndone\nexit 1\n"
	if err := os.WriteFile(ssh, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return ssh, log
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, _ := os.ReadFile(path)
	return string(b)
}

// TestRunDirect proves the direct leg wins: with a candidate that answers the
// preface, the bytes are echoed back over the direct socket and the relay
// `ssh -W` is never invoked (zero relay bytes).
func TestRunDirect(t *testing.T) {
	port := startPrefaceEcho(t)
	ssh, log := writeFakeSSH(t, fmt.Sprintf(
		`{"name":"gpu","candidates":[{"type":"host","host":"127.0.0.1","port":%d}]}`, port), true)

	var out bytes.Buffer
	start := time.Now()
	err := Run(context.Background(), Config{
		Relay: "relay", Target: "tunn.sh+gpu", Port: "22",
		SSH: []string{ssh}, CacheDir: t.TempDir(),
		Stdin: strings.NewReader("hello\n"), Stdout: &out, Log: io.Discard,
		HeadStart: 3 * time.Second,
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
	ssh, log := writeFakeSSH(t,
		`{"name":"gpu","candidates":[{"type":"host","host":"127.0.0.1","port":1}]}`, true)

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "tunn.sh+gpu", Port: "22",
		SSH: []string{ssh}, CacheDir: t.TempDir(),
		Stdin: strings.NewReader("hello\n"), Stdout: &out, Log: io.Discard,
		HeadStart: 50 * time.Millisecond,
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

// TestRunNoPath: with no candidates and a relay that dies, Run returns an error
// instead of hanging.
func TestRunNoPath(t *testing.T) {
	ssh, _ := writeFakeSSH(t, `{"name":"gpu","candidates":[]}`, false)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "tunn.sh+gpu", Port: "22",
		SSH: []string{ssh}, CacheDir: t.TempDir(),
		Stdin: strings.NewReader(""), Stdout: io.Discard, Log: io.Discard,
		HeadStart: 20 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("Run with no path returned nil")
	}
}

// TestOrderCandidates: a candidate on a local subnet is ranked before a remote
// one, and an unparsable host last.
func TestOrderCandidates(t *testing.T) {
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
// getopt stops parsing flags at the host), whereas `resolve` is a remote command
// and must follow the host.
func TestSSHArgOrder(t *testing.T) {
	r := &runner{cfg: Config{Relay: "tunn.sh:2222", Target: "tunn.sh+gpu"}, port: "22"}

	rel := r.relayArgs()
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

	res := r.resolveArgs()
	if len(res) < 3 || res[len(res)-3] != "tunn.sh" || res[len(res)-2] != "resolve" || res[len(res)-1] != "tunn.sh+gpu" {
		t.Fatalf("resolveArgs = %v; want trailing [tunn.sh resolve tunn.sh+gpu]", res)
	}
}
