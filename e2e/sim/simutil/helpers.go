// Package simutil provides shared simulator harness primitives reused across
// e2e/sim/{exit,tun,server,link}.
package simutil

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
)

// SyncBuffer is a goroutine-safe bytes.Buffer for capturing simulator logs.
type SyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// WaitUntil polls cond every 5ms until it returns true or timeout elapses.
func WaitUntil(t testing.TB, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-deadline.C:
			if !cond() {
				t.Fatalf("timed out after %s waiting for %s", timeout, desc)
			}
			return
		}
	}
}

// SrflxCand builds a server-reflexive link.Candidate from ap.
func SrflxCand(ap netip.AddrPort) link.Candidate {
	return link.Candidate{Type: "srflx", Host: ap.Addr().String(), Port: int(ap.Port())}
}

// HostCand builds a host link.Candidate from ap.
func HostCand(ap netip.AddrPort) link.Candidate {
	return link.Candidate{Type: "host", Host: ap.Addr().String(), Port: int(ap.Port())}
}

// RandHex returns n random bytes hex-encoded.
func RandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// StartTCPEcho starts a loopback TCP echo server and registers its cleanup on t.
// When prefix is non-empty, every read chunk is echoed with prefix prepended.
func StartTCPEcho(t testing.TB, network, addr, prefix string) string {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatalf("listen %s %s: %v", network, addr, err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				if prefix == "" {
					_, _ = io.Copy(conn, conn)
					return
				}
				buf := make([]byte, 4096)
				for {
					n, err := conn.Read(buf)
					if n > 0 {
						out := append([]byte(prefix), buf[:n]...)
						if _, werr := conn.Write(out); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

// StartUDPEcho starts a loopback UDP echo server and registers its cleanup on t.
// When prefix is non-empty, every datagram is echoed with prefix prepended.
func StartUDPEcho(t testing.TB, network string, laddr *net.UDPAddr, prefix string) netip.AddrPort {
	t.Helper()
	pc, err := net.ListenUDP(network, laddr)
	if err != nil {
		t.Fatalf("listen %s: %v", network, err)
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, raddr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			out := buf[:n]
			if prefix != "" {
				out = append([]byte(prefix), out...)
			}
			_, _ = pc.WriteToUDP(out, raddr)
		}
	}()
	t.Cleanup(func() { _ = pc.Close() })
	return pc.LocalAddr().(*net.UDPAddr).AddrPort()
}

// EchoPacketConn is an in-memory net.PacketConn for exit.Server.ListenUDP that
// echoes every datagram sent via WriteTo back to ReadFrom with the same remote
// address (optionally prepending prefix), avoiding real OS UDP sockets in sims.
type EchoPacketConn struct {
	prefix string
	inbox  chan echoDgram
	closed chan struct{}
	ddl    chan struct{}
	once   sync.Once
	mu     sync.Mutex
	rdl    time.Time
}

type echoDgram struct {
	data []byte
	from net.Addr
}

// NewEchoPacketConn constructs an in-memory echo net.PacketConn. Pass prefix=""
// for raw echo or e.g. "exit-a:" for tagged echo.
func NewEchoPacketConn(prefix string) *EchoPacketConn {
	return &EchoPacketConn{
		prefix: prefix,
		inbox:  make(chan echoDgram, 256),
		closed: make(chan struct{}),
		ddl:    make(chan struct{}, 1),
	}
}

func (c *EchoPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	out := make([]byte, len(c.prefix)+len(p))
	copy(out, c.prefix)
	copy(out[len(c.prefix):], p)
	select {
	case c.inbox <- echoDgram{data: out, from: addr}:
	default:
	}
	return len(p), nil
}

func (c *EchoPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		c.mu.Lock()
		dl := c.rdl
		c.mu.Unlock()

		var timer *time.Timer
		var timeout <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, nil, echoTimeoutErr{}
			}
			timer = time.NewTimer(d)
			timeout = timer.C
		}

		select {
		case <-c.closed:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-c.ddl:
			if timer != nil {
				timer.Stop()
			}
			continue
		case <-timeout:
			return 0, nil, echoTimeoutErr{}
		case dg := <-c.inbox:
			if timer != nil {
				timer.Stop()
			}
			n := copy(p, dg.data)
			return n, dg.from, nil
		}
	}
}

func (c *EchoPacketConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *EchoPacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53000}
}

func (c *EchoPacketConn) SetDeadline(t time.Time) error      { return c.SetReadDeadline(t) }
func (c *EchoPacketConn) SetWriteDeadline(t time.Time) error { return nil }
func (c *EchoPacketConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.rdl = t
	c.mu.Unlock()
	select {
	case c.ddl <- struct{}{}:
	default:
	}
	return nil
}

type echoTimeoutErr struct{}

func (echoTimeoutErr) Error() string   { return "EchoPacketConn: timeout" }
func (echoTimeoutErr) Timeout() bool   { return true }
func (echoTimeoutErr) Temporary() bool { return true }

var _ net.Error = echoTimeoutErr{}

// ParseChaosConfig parses <prefix>_SEED, <prefix>_SEEDS (comma-separated list
// or positive seed count starting at defaultSeeds[0]), and <prefix>_STEPS from
// the environment, falling back to defaultSeeds and defaultSteps.
func ParseChaosConfig(t testing.TB, prefix string, defaultSeeds []int64, defaultSteps int) (seeds []int64, steps int) {
	t.Helper()
	seeds = slices.Clone(defaultSeeds)
	steps = defaultSteps
	baseSeed := int64(1001)
	if len(defaultSeeds) > 0 {
		baseSeed = defaultSeeds[0]
	}

	seedEnv := prefix + "_SEED"
	seedsEnv := prefix + "_SEEDS"
	stepsEnv := prefix + "_STEPS"

	if raw := strings.TrimSpace(os.Getenv(seedEnv)); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			t.Fatalf("invalid %s %q: %v", seedEnv, raw, err)
		}
		seeds = []int64{v}
	} else if raw := strings.TrimSpace(os.Getenv(seedsEnv)); raw != "" {
		if strings.Contains(raw, ",") {
			var parsed []int64
			for _, part := range strings.Split(raw, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				v, err := strconv.ParseInt(part, 10, 64)
				if err != nil {
					t.Fatalf("invalid %s entry %q: %v", seedsEnv, part, err)
				}
				parsed = append(parsed, v)
			}
			if len(parsed) > 0 {
				seeds = parsed
			}
		} else {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				t.Fatalf("invalid %s count %q: %v", seedsEnv, raw, err)
			}
			seeds = make([]int64, n)
			for i := 0; i < n; i++ {
				seeds[i] = baseSeed + int64(i)
			}
		}
	}

	if raw := strings.TrimSpace(os.Getenv(stepsEnv)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			t.Fatalf("invalid %s %q: %v", stepsEnv, raw, err)
		}
		steps = n
	}
	return seeds, steps
}
