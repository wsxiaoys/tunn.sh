package exit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/proxyutil"
)

// fuzzMemConn is a lightweight, synchronous in-memory net.Conn for fuzzing
// SOCKS5/HTTP handshakes without allocating OS sockets or goroutines.
type fuzzMemConn struct {
	r *bytes.Reader
	w bytes.Buffer
}

func (c *fuzzMemConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *fuzzMemConn) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *fuzzMemConn) Close() error                { return nil }
func (c *fuzzMemConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 22880}
}
func (c *fuzzMemConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}
}
func (c *fuzzMemConn) SetDeadline(time.Time) error      { return nil }
func (c *fuzzMemConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fuzzMemConn) SetWriteDeadline(time.Time) error { return nil }

// looksLikeTunnHost checks a broader canonicalization (trimming whitespace,
// brackets, and trailing dots repeatedly) to verify hasTunnSuffix never lets
// obfuscated .tunn hosts slip through to external upstream targets.
func looksLikeTunnHost(host string) bool {
	h := strings.ToLower(host)
	for {
		prev := h
		h = strings.TrimSpace(h)
		h = strings.TrimRight(h, ".")
		if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
			h = h[1 : len(h)-1]
		}
		if h == prev {
			break
		}
	}
	return strings.HasSuffix(h, naming.TargetSuffix)
}

func FuzzMixedSOCKS5UDP(f *testing.F) {
	// Valid IPv4, IPv6, and Domain SOCKS5 UDP packets.
	v4, _ := appendSOCKS5UDPResponse(nil, TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 53}, []byte("dns"))
	v6, _ := appendSOCKS5UDPResponse(nil, TargetAddr{ATYP: AtypIPv6, IP: netip.MustParseAddr("2606:4700:4700::1111"), Port: 53}, []byte("dns6"))
	dom, _ := appendSOCKS5UDPResponse(nil, TargetAddr{ATYP: AtypDomain, Domain: "example.com", Port: 443}, []byte("quic"))
	tunnDom, _ := appendSOCKS5UDPResponse(nil, TargetAddr{ATYP: AtypDomain, Domain: "gpu.tunn", Port: 8080}, []byte("x"))
	tunnMultiDot, _ := appendSOCKS5UDPResponse(nil, TargetAddr{ATYP: AtypDomain, Domain: "A.B.TUNN.. ", Port: 80}, []byte("x"))
	tunnBracket, _ := appendSOCKS5UDPResponse(nil, TargetAddr{ATYP: AtypDomain, Domain: "[gpu.tunn]", Port: 80}, []byte("x"))
	localDom, _ := appendSOCKS5UDPResponse(nil, TargetAddr{ATYP: AtypDomain, Domain: "localhost.", Port: 80}, []byte("x"))
	privV4, _ := appendSOCKS5UDPResponse(nil, TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("127.0.0.1"), Port: 80}, []byte("x"))
	port0, _ := appendSOCKS5UDPResponse(nil, TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("8.8.8.8"), Port: 0}, []byte("x"))

	for _, s := range [][]byte{
		nil,
		{},
		{0, 0, 0},
		{0, 1, 0, AtypIPv4, 1, 1, 1, 1, 0, 53}, // RSV != 0
		{0, 0, 1, AtypIPv4, 1, 1, 1, 1, 0, 53}, // FRAG != 0
		{0, 0, 0, AtypDomain, 0, 0, 53},        // empty domain
		{0, 0, 0, 0x99, 1, 2, 3, 4, 0, 53},     // unknown ATYP
		v4, v6, dom, tunnDom, tunnMultiDot, tunnBracket, localDom, privV4, port0,
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, pkt []byte) {
		target, payload, err := parseSOCKS5UDPRequest(pkt)
		if err == nil {
			// Valid request must round-trip identically via appendSOCKS5UDPResponse.
			re, rerr := appendSOCKS5UDPResponse(nil, target, payload)
			if rerr != nil {
				t.Fatalf("appendSOCKS5UDPResponse failed for parsed target %+v: %v", target, rerr)
			}
			gotTarget, gotPayload, perr := parseSOCKS5UDPRequest(re)
			if perr != nil {
				t.Fatalf("re-parse failed: %v", perr)
			}
			if gotTarget != target || !bytes.Equal(gotPayload, payload) {
				t.Fatalf("SOCKS5 UDP round-trip mismatch: got (%+v, %x) want (%+v, %x)", gotTarget, gotPayload, target, payload)
			}

			allowed := isAllowedSOCKS5UDPTarget(target)
			if target.Port == 0 && allowed {
				t.Fatalf("isAllowedSOCKS5UDPTarget allowed port 0: %+v", target)
			}
			if target.ATYP == AtypDomain && looksLikeTunnHost(target.Domain) && allowed {
				t.Fatalf("isAllowedSOCKS5UDPTarget allowed .tunn domain %q", target.Domain)
			}
			if (target.ATYP == AtypIPv4 || target.ATYP == AtypIPv6) && !IsAllowedExitIP(target.IP) && allowed {
				t.Fatalf("isAllowedSOCKS5UDPTarget allowed disallowed IP %s", target.IP)
			}
		}

		// Also fuzz exit wire TargetAddr decoder/encoder.
		if dt, n, derr := decodeTargetAddr(pkt); derr == nil {
			if n <= 0 || n > len(pkt) {
				t.Fatalf("decodeTargetAddr consumed invalid length %d (len=%d)", n, len(pkt))
			}
			enc, eerr := encodeTargetAddr(dt)
			if eerr != nil {
				t.Fatalf("encodeTargetAddr failed: %v", eerr)
			}
			if !bytes.Equal(enc, pkt[:n]) {
				t.Fatalf("TargetAddr round-trip mismatch: %x != %x", enc, pkt[:n])
			}
		}
	})
}

func FuzzMixedHTTPHostAndTunnBoundary(f *testing.F) {
	seeds := []struct {
		host string
		port uint16
	}{
		{"example.com", 80},
		{"example.com:443", 80},
		{"[2001:db8::1]:8080", 80},
		{"[2001:db8::1]", 443},
		{"gpu.tunn", 80},
		{"gpu.tunn:3000", 80},
		{"GPU.TUNN.", 80},
		{"gpu.tunn..", 80},
		{"a.b.tunn..", 80},
		{".tunn", 80},
		{".tunn.", 80},
		{"  gpu.tunn. \t", 80},
		{"gpu.tunn .", 80},
		{"gpu.tunn .:80", 80},
		{"[gpu.tunn]", 80},
		{"[gpu.tunn]:80", 80},
		{"[a.b.tunn..]", 80},
		{"localhost:8080", 80},
		{"127.0.0.1:22880", 80},
		{"[::1]:22880", 80},
		{"", 80},
		{":80", 80},
		{"example.com:0", 80},
		{"example.com:99999", 80},
		{"bad host:80", 80},
		{"text/event-stream; charset=utf-8", 80},
	}
	for _, s := range seeds {
		f.Add(s.host, s.port)
	}

	errBlocked := errors.New("fuzz: dial blocked")

	f.Fuzz(func(t *testing.T, rawHost string, defaultPort uint16) {
		var externalDialed atomic.Bool
		srv, err := NewMixedServer(MixedConfig{
			DirectWhenNoExit: true,
			DisableUDP:       true,
			DirectDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				externalDialed.Store(true)
				return nil, errBlocked
			},
		})
		if err != nil {
			t.Fatalf("NewMixedServer: %v", err)
		}
		defer srv.Close()

		checkHost := func(h string) {
			if _, ok := naming.ParseTunnHost(h); ok && !hasTunnSuffix(h) {
				t.Fatalf("ParseTunnHost(%q)=true but hasTunnSuffix=false", h)
			}
			if looksLikeTunnHost(h) {
				if !hasTunnSuffix(h) {
					t.Fatalf("hasTunnSuffix(%q)=false for .tunn-suffixed host", h)
				}
				externalDialed.Store(false)
				_, derr := srv.dialTarget(context.Background(), h, 80)
				if derr == nil {
					t.Fatalf("dialTarget(%q) unexpectedly succeeded without DialTunn", h)
				}
				if externalDialed.Load() {
					t.Fatalf("dialTarget(%q) leaked .tunn host to external DirectDial", h)
				}
			}
		}

		checkHost(rawHost)

		if parsedHost, parsedPort, err := splitHostPortDefault(rawHost, defaultPort); err == nil {
			if parsedHost == "" {
				t.Fatalf("splitHostPortDefault(%q, %d) returned empty host", rawHost, defaultPort)
			}
			_ = parsedPort
			checkHost(parsedHost)
		}

		_, _ = validateLoopbackAddr(rawHost)
		_ = isEventStreamContentType(rawHost)
	})
}

func FuzzMixedHandshake(f *testing.F) {
	// SOCKS5 no-auth CONNECT to example.com:80
	var s5Connect []byte
	s5Connect = append(s5Connect, 0x05, 0x01, 0x00)
	s5Connect = append(s5Connect, 0x05, 0x01, 0x00, AtypDomain, byte(len("example.com")))
	s5Connect = append(s5Connect, "example.com"...)
	s5Connect = binary.BigEndian.AppendUint16(s5Connect, 80)

	// SOCKS5 user/pass CONNECT to [gpu.tunn]:80
	var s5AuthTunn []byte
	s5AuthTunn = append(s5AuthTunn, 0x05, 0x01, 0x02)
	s5AuthTunn = append(s5AuthTunn, 0x01, 0x01, 'u', 0x01, 'p')
	s5AuthTunn = append(s5AuthTunn, 0x05, 0x01, 0x00, AtypDomain, byte(len("[gpu.tunn]")))
	s5AuthTunn = append(s5AuthTunn, "[gpu.tunn]"...)
	s5AuthTunn = binary.BigEndian.AppendUint16(s5AuthTunn, 80)

	// SOCKS5 UDP ASSOCIATE
	s5UDP := []byte{0x05, 0x01, 0x00, 0x05, 0x03, 0x00, AtypIPv4, 0, 0, 0, 0, 0, 0}

	// HTTP CONNECT and plain HTTP proxy requests
	httpConnect := []byte("CONNECT gpu.tunn..:443 HTTP/1.1\r\nHost: gpu.tunn..:443\r\n\r\n")
	httpConnectExt := []byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	httpGet := []byte("GET http://gpu.tunn:8080/hello HTTP/1.1\r\nHost: gpu.tunn:8080\r\nConnection: keep-alive, X-Custom\r\nX-Custom: 1\r\n\r\n")
	httpMalformed := []byte("GET / HTTP/1.1\r\nHost: \r\n\r\n")

	// Exit wire TCP request & auth proofs
	tcpReq, _ := EncodeTCPRequest("example.com", 443)

	f.Add(false, s5Connect)
	f.Add(true, s5AuthTunn)
	f.Add(false, s5UDP)
	f.Add(false, httpConnect)
	f.Add(false, httpConnectExt)
	f.Add(false, httpGet)
	f.Add(false, httpMalformed)
	f.Add(false, tcpReq)
	f.Add(false, []byte{})
	f.Add(true, []byte{0x05, 0xff})

	errBlocked := errors.New("fuzz: dial blocked")

	f.Fuzz(func(t *testing.T, acceptAnyAuth bool, data []byte) {
		var leakedTunn atomic.Value
		srv, err := NewMixedServer(MixedConfig{
			DirectWhenNoExit: true,
			DisableUDP:       true,
			AcceptAnyAuth:    acceptAnyAuth,
			DirectDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if h, _, serr := net.SplitHostPort(addr); serr == nil && looksLikeTunnHost(h) {
					leakedTunn.Store(addr)
				}
				return nil, errBlocked
			},
		})
		if err != nil {
			t.Fatalf("NewMixedServer: %v", err)
		}
		defer srv.Close()

		// 1. Fuzz SOCKS5 handshake path on synchronous in-memory conn.
		if len(data) > 0 && data[0] == socks5Ver {
			c := &fuzzMemConn{r: bytes.NewReader(data)}
			srv.handleSOCKS5(c, bufio.NewReader(c))
		} else {
			// Also prepend 0x05 so arbitrary fuzz mutations explore SOCKS5 parsing.
			prefixed := make([]byte, 1+len(data))
			prefixed[0] = socks5Ver
			copy(prefixed[1:], data)
			c := &fuzzMemConn{r: bytes.NewReader(prefixed)}
			srv.handleSOCKS5(c, bufio.NewReader(c))
		}

		// 2. Fuzz HTTP request parsing, host splitting, hop-by-hop stripping, and CONNECT target boundary.
		br := bufio.NewReader(bytes.NewReader(data))
		if req, rerr := http.ReadRequest(br); rerr == nil {
			stripHopByHopHeaders(req.Header)
			target := req.URL.Host
			if target == "" {
				target = req.Host
			}
			defaultPort := uint16(80)
			if req.Method == http.MethodConnect || strings.EqualFold(req.URL.Scheme, "https") {
				defaultPort = 443
			}
			if host, port, serr := splitHostPortDefault(target, defaultPort); serr == nil {
				if req.Method == http.MethodConnect {
					c := &fuzzMemConn{r: bytes.NewReader(nil)}
					bw := bufio.NewWriter(c)
					srv.handleHTTPConnect(c, bufio.NewReader(c), bw, req)
				} else {
					_, _ = srv.dialTarget(context.Background(), host, port)
				}
			}
			_ = req.Body.Close()
		}

		if v := leakedTunn.Load(); v != nil {
			t.Fatalf("handshake leaked .tunn target %q to external DirectDial", v.(string))
		}

		// 3. Also fuzz exit binary wire readers (ReadTCPRequest, readAuthProofs, ReadSOCKS5Addr).
		_, _ = ReadTCPRequest(bytes.NewReader(data))
		_, _ = readAuthProofs(bytes.NewReader(data))
		if len(data) > 0 {
			_, _ = proxyutil.ReadSOCKS5Addr(bytes.NewReader(data[1:]), data[0])
		}
	})
}
