package ssh443

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// fuzzNopConn is a zero-goroutine net.Conn sink for fuzzing Conn.Read without
// calling newConn (which would spawn a keepaliveLoop goroutine per iteration).
type fuzzNopConn struct{}

func (fuzzNopConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (fuzzNopConn) Write(p []byte) (int, error)      { return len(p), nil }
func (fuzzNopConn) Close() error                     { return nil }
func (fuzzNopConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (fuzzNopConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (fuzzNopConn) SetDeadline(time.Time) error      { return nil }
func (fuzzNopConn) SetReadDeadline(time.Time) error  { return nil }
func (fuzzNopConn) SetWriteDeadline(time.Time) error { return nil }

func fuzzEncodeWSFrame(opcode byte, fin, masked bool, mask [4]byte, payload []byte) []byte {
	b0 := opcode & 0x0f
	if fin {
		b0 |= 0x80
	}
	var out []byte
	out = append(out, b0)
	n := len(payload)
	var maskBit byte
	if masked {
		maskBit = 0x80
	}
	switch {
	case n < 126:
		out = append(out, maskBit|byte(n))
	case n < 1<<16:
		out = append(out, maskBit|126, byte(n>>8), byte(n))
	default:
		out = append(out, maskBit|127)
		var e [8]byte
		binary.BigEndian.PutUint64(e[:], uint64(n))
		out = append(out, e[:]...)
	}
	if masked {
		out = append(out, mask[:]...)
		for i, b := range payload {
			out = append(out, b^mask[i%4])
		}
	} else {
		out = append(out, payload...)
	}
	return out
}

func FuzzSSH443ConnRead(f *testing.F) {
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	fragStream := append([]byte(nil), fuzzEncodeWSFrame(opBinary, false, false, [4]byte{}, []byte("hello "))...)
	fragStream = append(fragStream, fuzzEncodeWSFrame(opPing, true, false, [4]byte{}, []byte("p"))...)
	fragStream = append(fragStream, fuzzEncodeWSFrame(opPong, true, false, [4]byte{}, []byte("q"))...)
	fragStream = append(fragStream, fuzzEncodeWSFrame(opContinuation, true, false, [4]byte{}, []byte("world"))...)
	fragStream = append(fragStream, fuzzEncodeWSFrame(opClose, true, false, [4]byte{}, []byte{0x03, 0xe8})...)

	trunc128M := []byte{0x80 | opBinary, 127, 0, 0, 0, 0, 0x08, 0, 0, 0}
	over128M := []byte{0x80 | opBinary, 127, 0, 0, 0, 0, 0x08, 0, 0, 1}
	negLen := []byte{0x80 | opBinary, 127, 0x80, 0, 0, 0, 0, 0, 0, 0}

	for _, seed := range [][]byte{
		nil,
		{0x82},
		fuzzEncodeWSFrame(opBinary, true, false, [4]byte{}, []byte("SSH-2.0-test")),
		fuzzEncodeWSFrame(opBinary, true, true, mask, []byte("masked payload")),
		fuzzEncodeWSFrame(opBinary, true, false, [4]byte{}, bytes.Repeat([]byte{'A'}, 200)),
		fragStream,
		{0x92, 0x01, 'a'}, // reserved bit set
		{opPing, 0x01, 'a'},
		{0x80 | opPing, 126, 0x00, 0x80}, // control frame > 125
		{0x80 | opContinuation, 0x01, 'a'},
		{0x80 | 0x03, 0x01, 'a'}, // unknown opcode
		append(fuzzEncodeWSFrame(opBinary, true, false, [4]byte{}, nil), fuzzEncodeWSFrame(opBinary, true, false, [4]byte{}, []byte("x"))...),
		trunc128M,
		append(append([]byte(nil), trunc128M...), 'x', 'y'),
		over128M,
		negLen,
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			data = data[:64<<10]
		}

		// 1. Parse untrusted wire bytes directly without spawning keepaliveLoop.
		c := &Conn{Conn: fuzzNopConn{}, br: bufio.NewReader(bytes.NewReader(data))}
		var buf [1024]byte
		total := 0
		maxReads := len(data) + 32
		for i := 0; i < maxReads; i++ {
			n, err := c.Read(buf[:])
			total += n
			if err != nil {
				break
			}
		}
		if total > len(data) {
			t.Fatalf("Conn.Read produced %d bytes from %d wire bytes", total, len(data))
		}

		// 2. Round-trip invariants on valid encoded binary frames (unmasked, masked, fragmented).
		if len(data) == 0 {
			return
		}
		unmaskedWire := fuzzEncodeWSFrame(opBinary, true, false, [4]byte{}, data)
		cUnmasked := &Conn{Conn: fuzzNopConn{}, br: bufio.NewReader(bytes.NewReader(unmaskedWire))}
		got := make([]byte, len(data))
		if _, err := io.ReadFull(cUnmasked, got); err != nil {
			t.Fatalf("unmasked round-trip ReadFull: %v", err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("unmasked round-trip mismatch (len=%d)", len(data))
		}

		var m [4]byte
		for i := 0; i < 4 && i < len(data); i++ {
			m[i] = data[i] ^ byte(i*37+11)
		}
		maskedWire := fuzzEncodeWSFrame(opBinary, true, true, m, data)
		cMasked := &Conn{Conn: fuzzNopConn{}, br: bufio.NewReader(bytes.NewReader(maskedWire))}
		gotMasked := make([]byte, len(data))
		if _, err := io.ReadFull(cMasked, gotMasked); err != nil {
			t.Fatalf("masked round-trip ReadFull: %v", err)
		}
		if !bytes.Equal(gotMasked, data) {
			t.Fatalf("masked round-trip mismatch (len=%d)", len(data))
		}

		if len(data) >= 2 {
			mid := len(data) / 2
			frag := fuzzEncodeWSFrame(opBinary, false, false, [4]byte{}, data[:mid])
			frag = append(frag, fuzzEncodeWSFrame(opPing, true, false, [4]byte{}, []byte("ok"))...)
			frag = append(frag, fuzzEncodeWSFrame(opContinuation, true, false, [4]byte{}, data[mid:])...)
			cFrag := &Conn{Conn: fuzzNopConn{}, br: bufio.NewReader(bytes.NewReader(frag))}
			gotFrag := make([]byte, len(data))
			if _, err := io.ReadFull(cFrag, gotFrag); err != nil {
				t.Fatalf("fragmented round-trip ReadFull: %v", err)
			}
			if !bytes.Equal(gotFrag, data) {
				t.Fatalf("fragmented round-trip mismatch (len=%d)", len(data))
			}
		}
	})
}

func FuzzSSH443ReadResponseHead(f *testing.F) {
	for _, seed := range [][]byte{
		nil,
		[]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n\x82\x02hi"),
		[]byte("HTTP/1.1 200 OK\r\nContent-Length: 14\r\n\r\ntunn.sh relay!"),
		[]byte("HTTP/1.1 200 OK\r\n\r\n<html><title>tunn.sh</title></html>"),
		[]byte("HTTP/1.1 200 OK\r\nContent-Length: -5\r\n\r\nbody"),
		[]byte("HTTP/1.1 200 OK\r\nContent-Length: 999999999\r\n\r\nshort"),
		[]byte("HTTP/1.1 401 Unauthorized\r\n\r\n"),
		[]byte("HTTP/1.1 403 Forbidden\r\n\r\n"),
		[]byte("HTTP/1.1 502 Bad Gateway\nX-Reason: upstream\n\n"),
		[]byte("NOTHTTP 101\r\n\r\n"),
		[]byte("HTTP/1.1 101 OK\r\nMalformedHeaderNoColon\r\n\r\n"),
		[]byte("HTTP/1.1 101 " + strings.Repeat("A", maxResponseHeadBytes) + "\r\n\r\n"),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 128<<10 {
			data = data[:128<<10]
		}

		// 1. Parse untrusted HTTP response head directly from br.
		br := bufio.NewReader(bytes.NewReader(data))
		status, headers, err := readResponseHead(br)
		if err == nil {
			rest, rerr := io.ReadAll(br)
			if rerr != nil {
				t.Fatalf("io.ReadAll remainder: %v", rerr)
			}
			if len(rest) > len(data) || !bytes.HasSuffix(data, rest) {
				t.Fatalf("unread remainder (%d B) is not a suffix of input (%d B)", len(rest), len(data))
			}
			consumed := len(data) - len(rest)
			if consumed > maxResponseHeadBytes {
				t.Fatalf("readResponseHead accepted %d bytes > maxResponseHeadBytes (%d)", consumed, maxResponseHeadBytes)
			}

			rejected := isAuthRejectedStatus(status, headers, bufio.NewReader(bytes.NewReader(rest)))
			if (status == "401" || status == "403") && !rejected {
				t.Fatalf("isAuthRejectedStatus(%q) = false, want true", status)
			}
			if status != "401" && status != "403" && status != "200" && rejected {
				t.Fatalf("isAuthRejectedStatus(%q) = true, want false", status)
			}
		}

		// 2. Valid HTTP 101 head + arbitrary trailing bytes must leave the
		// exact remainder untouched in br.
		tail := data[:min(len(data), 4096)]
		const validHead = "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"
		combined := make([]byte, len(validHead)+len(tail))
		copy(combined, validHead)
		copy(combined[len(validHead):], tail)
		br2 := bufio.NewReader(bytes.NewReader(combined))
		st2, h2, err2 := readResponseHead(br2)
		if err2 != nil {
			t.Fatalf("valid 101 readResponseHead failed: %v", err2)
		}
		if st2 != "101" || !headerHasToken(h2, "Upgrade", "websocket") {
			t.Fatalf("valid 101 parsed status=%q headers=%v", st2, h2)
		}
		gotTail, err := io.ReadAll(br2)
		if err != nil || !bytes.Equal(gotTail, tail) {
			t.Fatalf("trailing remainder mismatch: got %d B (err=%v), want %d B", len(gotTail), err, len(tail))
		}
	})
}

func FuzzSSH443HTTPProxy(f *testing.F) {
	for _, seed := range []struct {
		rawProxy   string
		targetAddr string
		noProxy    string
	}{
		{"http://proxy.example.com:8080", "tunn.sh:443", ""},
		{"https://user:pass@proxy.example.com:8443", "relay.example.com:443", ".example.com"},
		{"proxy.local:3128", "10.0.0.5:443", "10.0.0.0/8,192.168.0.0/16"},
		{"http://[::1]:8080", "[::1]:443", "*"},
		{"://bad-url", "localhost:443", "foo.com, * ,bar.com"},
		{"http://[::1", "127.0.0.1:443", "10.0.0.1/999,::1,[::1]:443"},
		{"", "barehost", "barehost:443,barehost."},
		{"socks5://127.0.0.1:1080", "sub.tunn.sh:443", ".tunn.sh,*.other"},
	} {
		f.Add(seed.rawProxy, seed.targetAddr, seed.noProxy)
	}

	loopbackTargets := []string{
		"localhost:443",
		"LOCALHOST:80",
		"127.0.0.1:443",
		"127.255.0.1:8443",
		"[::1]:443",
		"localhost",
		"127.0.0.1",
		"::1",
	}

	f.Fuzz(func(t *testing.T, rawProxy, targetAddr, noProxy string) {
		if len(rawProxy) > 4096 {
			rawProxy = rawProxy[:4096]
		}
		if len(targetAddr) > 4096 {
			targetAddr = targetAddr[:4096]
		}
		if len(noProxy) > 4096 {
			noProxy = noProxy[:4096]
		}

		if u, err := parseProxyURL(rawProxy); err == nil {
			if u == nil {
				t.Fatalf("parseProxyURL(%q) returned (nil, nil)", rawProxy)
			}
			_, _, _ = proxyHostPort(u)
			_ = proxyMatchesExcluded(u, targetAddr)
		}

		_ = shouldUseProxy(targetAddr, noProxy)

		// Loopback targets must always bypass the proxy regardless of noProxy.
		for _, lb := range loopbackTargets {
			if shouldUseProxy(lb, noProxy) {
				t.Fatalf("shouldUseProxy(%q, %q) = true, want false for loopback", lb, noProxy)
			}
		}

		// Wildcard noProxy must always bypass the proxy regardless of targetAddr.
		if shouldUseProxy(targetAddr, "*") {
			t.Fatalf("shouldUseProxy(%q, \"*\") = true, want false", targetAddr)
		}
		if shouldUseProxy(targetAddr, "example.com, * ,other.org") {
			t.Fatalf("shouldUseProxy(%q, \"example.com, * ,other.org\") = true, want false", targetAddr)
		}
	})
}
