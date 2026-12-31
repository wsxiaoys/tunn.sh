package edgehttp

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/relayproto"
	"tunn.sh/internal/store"
)

func FuzzRequestBaseURL(f *testing.F) {
	f.Add("", "", "", false)
	f.Add("tunn.sh", "", "", false)
	f.Add("tunn.sh", "", "https", false)
	f.Add("tunn.sh", "", "http", false)
	f.Add("tunn.sh", "", "https, http", true)
	f.Add("relay.example.com:8443", "evil.example", "HTTPS", false)
	f.Add("127.0.0.1:8080", "", "", false)
	f.Add("localhost:8080", "", "", true)
	f.Add("[::1]", "", "", false)
	f.Add("[::1]:8080", "", "", false)
	f.Add("[2001:db8::1]", "", "", false)
	f.Add("2001:db8::1", "", "", false)
	f.Add("evil';id;'", "", "", false)
	f.Add("tunn.sh$(id)", "", "", false)
	f.Add("tunn.sh:99999", "", "", false)
	f.Add("tunn.sh:0", "", "", false)
	f.Add("tunn.sh:+80", "", "", false)
	f.Add("[::1]:+443", "", "", false)
	f.Add("tunn.sh:80/path", "", "", false)
	f.Add("user@tunn.sh", "", "", false)
	f.Add("tunn.sh?q=1#frag", "", "", false)
	f.Add("[2001:db8::1%eth0]", "", "", false)
	f.Add("bad\r\nhost", "other\r\n", "javascript", false)

	// Metacharacters that must never appear in a sanitized host (brackets are
	// validated separately since IPv6 literals legitimately use outer [...]).
	const forbiddenNoBrackets = `'"` + "`" + `$;&|<>\\` + "\r\n\t (){}/?#"
	const forbiddenAll = `'"` + "`" + `$;&|<>\\` + "\r\n\t ()[]{}/?#"

	f.Fuzz(func(t *testing.T, host, xfHost, xfProto string, tlsOn bool) {
		if isValidHostLiteral(host) {
			if len(host) == 0 || len(host) > 253 {
				t.Fatalf("isValidHostLiteral(%q) accepted invalid length %d", host, len(host))
			}
			if strings.ContainsAny(host, forbiddenAll) {
				t.Fatalf("isValidHostLiteral(%q) accepted metacharacter", host)
			}
		}

		sanitized := sanitizeRequestHost(host)
		if sanitized == "" {
			t.Fatalf("sanitizeRequestHost(%q) returned empty string", host)
		}
		if strings.ContainsAny(sanitized, forbiddenNoBrackets) {
			t.Fatalf("sanitizeRequestHost(%q) = %q contains forbidden metacharacter", host, sanitized)
		}
		for i := 0; i < len(sanitized); i++ {
			if sanitized[i] < 0x20 || sanitized[i] == 0x7f {
				t.Fatalf("sanitizeRequestHost(%q) = %q contains control byte 0x%02x", host, sanitized, sanitized[i])
			}
		}
		if again := sanitizeRequestHost(sanitized); again != sanitized {
			t.Fatalf("sanitizeRequestHost not idempotent: %q -> %q -> %q", host, sanitized, again)
		}

		// Validate host/port structure and ensure brackets only wrap a valid IPv6 literal.
		hostPart := sanitized
		if sh, sp, err := net.SplitHostPort(sanitized); err == nil {
			p, perr := strconv.Atoi(sp)
			if perr != nil || p < 1 || p > 65535 {
				t.Fatalf("sanitizeRequestHost(%q) = %q has invalid port %q", host, sanitized, sp)
			}
			for i := 0; i < len(sp); i++ {
				if sp[i] < '0' || sp[i] > '9' {
					t.Fatalf("sanitizeRequestHost(%q) = %q has non-digit port %q", host, sanitized, sp)
				}
			}
			hostPart = sh
		} else if strings.HasPrefix(sanitized, "[") && strings.HasSuffix(sanitized, "]") {
			inner := sanitized[1 : len(sanitized)-1]
			if !strings.Contains(inner, ":") || net.ParseIP(inner) == nil {
				t.Fatalf("sanitizeRequestHost(%q) = %q has invalid bracketed host", host, sanitized)
			}
			hostPart = inner
		}
		if strings.ContainsAny(hostPart, forbiddenAll) {
			t.Fatalf("sanitizeRequestHost(%q) = %q host part %q contains metacharacter", host, sanitized, hostPart)
		}

		req := &http.Request{
			Method: http.MethodGet,
			URL:    &url.URL{Path: "/install.sh"},
			Host:   host,
			Header: make(http.Header),
		}
		if xfHost != "" {
			req.Header.Set("X-Forwarded-Host", xfHost)
		}
		if xfProto != "" {
			req.Header.Set("X-Forwarded-Proto", xfProto)
		}
		if tlsOn {
			req.TLS = &tls.ConnectionState{}
		}

		scheme := requestScheme(req, sanitized)
		if scheme != "http" && scheme != "https" {
			t.Fatalf("requestScheme returned %q, want http or https", scheme)
		}

		base := requestBaseURL(req)
		u, err := url.Parse(base)
		if err != nil {
			t.Fatalf("requestBaseURL(%q) = %q failed url.Parse: %v", host, base, err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			t.Fatalf("requestBaseURL(%q) = %q has unexpected scheme %q", host, base, u.Scheme)
		}
		if u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			t.Fatalf("requestBaseURL(%q) = %q has unexpected URL components: %+v", host, base, u)
		}
	})
}

func fuzzGenEd25519(tb testing.TB) (gossh.Signer, string) {
	tb.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	s, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		tb.Fatal(err)
	}
	return s, store.KeyString(s.PublicKey())
}

func fuzzGenECDSA(tb testing.TB, curve elliptic.Curve) (gossh.Signer, string) {
	tb.Helper()
	priv, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	s, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		tb.Fatal(err)
	}
	return s, store.KeyString(s.PublicKey())
}

func FuzzDeviceKeyAndSignature(f *testing.F) {
	ed1, ed1Line := fuzzGenEd25519(f)
	ed2, _ := fuzzGenEd25519(f)
	ec1, ec1Line := fuzzGenECDSA(f, elliptic.P256())
	ec2, _ := fuzzGenECDSA(f, elliptic.P256())
	_, p384Line := fuzzGenECDSA(f, elliptic.P384())

	seedMsg := []byte("tunn.sh-pair-challenge")
	edSig, err := ed1.Sign(rand.Reader, seedMsg)
	if err != nil {
		f.Fatal(err)
	}
	ecSig, err := ec1.Sign(rand.Reader, seedMsg)
	if err != nil {
		f.Fatal(err)
	}

	f.Add(ed1Line, seedMsg, edSig.Blob)
	f.Add(ed1Line+" device@example\n", seedMsg, gossh.Marshal(edSig))
	f.Add(ec1Line, seedMsg, ecSig.Blob)
	f.Add(ec1Line+" phone@example\n", seedMsg, gossh.Marshal(ecSig))
	f.Add(p384Line, seedMsg, []byte("sig"))
	f.Add("", []byte{}, []byte{})
	f.Add("ssh-ed25519 AAAAnotvalidbase64!!!", seedMsg, []byte{1, 2, 3})
	f.Add("ssh-rsa AAAAB3NzaC1yc2E=", seedMsg, []byte{})
	f.Add("restrict "+ed1Line, seedMsg, edSig.Blob)

	f.Fuzz(func(t *testing.T, keyLine string, msg, sig []byte) {
		canon, pub, err := parseDeviceKey(keyLine)
		if err == nil {
			if pub == nil {
				t.Fatalf("parseDeviceKey(%q) returned nil pub with nil err", keyLine)
			}
			if pub.Type() != gossh.KeyAlgoED25519 && pub.Type() != gossh.KeyAlgoECDSA256 {
				t.Fatalf("parseDeviceKey(%q) accepted unsupported key type %q", keyLine, pub.Type())
			}
			canon2, pub2, err2 := parseDeviceKey(canon)
			if err2 != nil || canon2 != canon || !bytes.Equal(pub2.Marshal(), pub.Marshal()) {
				t.Fatalf("parseDeviceKey canonical output failed re-parse: (%q, %v) vs %q", canon2, err2, canon)
			}
			if fp := store.KeyFingerprint(canon); !strings.HasPrefix(fp, "SHA256:") {
				t.Fatalf("fingerprint(%q) = %q, want SHA256: prefix", canon, fp)
			}
			_ = verifyDeviceSignature(pub, msg, sig)
		}

		if verifyDeviceSignature(nil, msg, sig) {
			t.Fatalf("verifyDeviceSignature(nil, ...) returned true")
		}
		_ = verifyDeviceSignature(ed1.PublicKey(), msg, sig)
		_ = verifyDeviceSignature(ec1.PublicKey(), msg, sig)

		// Bound message size for fresh signing checks to keep iterations fast.
		signMsg := msg
		if len(signMsg) > 4096 {
			signMsg = signMsg[:4096]
		}
		altMsg := append(bytes.Clone(signMsg), 0x01)

		sEd, err := ed1.Sign(rand.Reader, signMsg)
		if err != nil {
			t.Fatalf("ed1.Sign: %v", err)
		}
		if !verifyDeviceSignature(ed1.PublicKey(), signMsg, sEd.Blob) {
			t.Fatalf("valid Ed25519 raw signature rejected")
		}
		if !verifyDeviceSignature(ed1.PublicKey(), signMsg, gossh.Marshal(sEd)) {
			t.Fatalf("valid Ed25519 wire signature rejected")
		}
		if verifyDeviceSignature(ed2.PublicKey(), signMsg, sEd.Blob) ||
			verifyDeviceSignature(ec1.PublicKey(), signMsg, sEd.Blob) ||
			verifyDeviceSignature(ed1.PublicKey(), altMsg, sEd.Blob) {
			t.Fatalf("Ed25519 signature accepted for wrong key or message")
		}
		badEdBlob := bytes.Clone(sEd.Blob)
		badEdBlob[len(badEdBlob)-1] ^= 0x01
		if verifyDeviceSignature(ed1.PublicKey(), signMsg, badEdBlob) {
			t.Fatalf("mutated Ed25519 signature accepted")
		}

		sEc, err := ec1.Sign(rand.Reader, signMsg)
		if err != nil {
			t.Fatalf("ec1.Sign: %v", err)
		}
		if !verifyDeviceSignature(ec1.PublicKey(), signMsg, sEc.Blob) {
			t.Fatalf("valid P-256 raw signature rejected")
		}
		if !verifyDeviceSignature(ec1.PublicKey(), signMsg, gossh.Marshal(sEc)) {
			t.Fatalf("valid P-256 wire signature rejected")
		}
		if verifyDeviceSignature(ec2.PublicKey(), signMsg, sEc.Blob) ||
			verifyDeviceSignature(ed1.PublicKey(), signMsg, sEc.Blob) ||
			verifyDeviceSignature(ec1.PublicKey(), altMsg, sEc.Blob) {
			t.Fatalf("P-256 signature accepted for wrong key or message")
		}
		badEcBlob := bytes.Clone(sEc.Blob)
		badEcBlob[len(badEcBlob)-1] ^= 0x01
		if verifyDeviceSignature(ec1.PublicKey(), signMsg, badEcBlob) {
			t.Fatalf("mutated P-256 signature accepted")
		}
	})
}

func FuzzVerifyUpgradeAuth(f *testing.F) {
	st, err := store.Open("")
	if err != nil {
		f.Fatal(err)
	}
	m := mesh.New(st)

	knownEd, knownEdLine := fuzzGenEd25519(f)
	room, err := st.CreateRoom(knownEdLine)
	if err != nil {
		f.Fatal(err)
	}
	knownEC, knownECLine := fuzzGenECDSA(f, elliptic.P256())
	if _, err := st.EnrollDevice(room.ID, knownECLine, "fuzz-device"); err != nil {
		f.Fatal(err)
	}
	strangerEd, _ := fuzzGenEd25519(f)

	srv := New(Config{Mesh: m, HandleSSH: func(net.Conn) {}})
	srvIP := New(Config{Mesh: m, IPHeader: "X-Real-IP", HandleSSH: func(net.Conn) {}})
	fallback := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}

	knownEdBlob := knownEd.PublicKey().Marshal()
	f.Add(uint8(0), int16(0), "", "", "tunn.sh", "198.51.100.1:1234", "203.0.113.5", knownEdBlob, []byte("bad"))
	f.Add(uint8(1), int16(-20), "a.b.c", "ws-proto, second", "TUNN.SH:443", "[2001:db8::1]:443", "[2001:db8::2]:80", knownEdBlob, []byte{0, 0, 0, 1})
	f.Add(uint8(2), int16(20), "no-dots", "  first , second  ", "Example.COM.", "198.51.100.2", "::ffff:192.0.2.1", []byte("not-a-key"), []byte{})
	f.Add(uint8(4), int16(0), "", "", "tunn.sh:8443", "not-an-addr", "bad-ip", knownEdBlob, []byte{})
	f.Add(uint8(5), int16(0), "", "", "[::1]:8443", "192.0.2.1:0", "192.0.2.9:8080", knownEdBlob, []byte{})
	f.Add(uint8(12), int16(-10), "", "", "relay.example.com", "2001:db8::1", "2001:db8::1%eth0", knownEC.PublicKey().Marshal(), []byte{})
	f.Add(uint8(4), int16(45), "", "", "tunn.sh", "198.51.100.1:1", "", knownEdBlob, []byte{})
	f.Add(uint8(4), int16(-45), "", "", "tunn.sh", "198.51.100.1:1", "", knownEdBlob, []byte{})

	f.Fuzz(func(t *testing.T, mode uint8, tsOffset int16, rawAuth, wsProto, host, remoteAddr, ipHdr string, pubBlob, sigWire []byte) {
		req := &http.Request{
			Method:     http.MethodGet,
			URL:        &url.URL{Path: "/"},
			Host:       host,
			RemoteAddr: remoteAddr,
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     make(http.Header),
		}
		if rawAuth != "" {
			req.Header.Set(relayproto.SSHAuthHeader, rawAuth)
		}
		if wsProto != "" {
			req.Header.Set("Sec-WebSocket-Protocol", wsProto)
		}
		if ipHdr != "" {
			req.Header.Set("X-Real-IP", ipHdr)
		}
		req.Header.Set("Connection", rawAuth)
		req.Header.Set("Upgrade", wsProto)

		// Exercise requestHost, headerHasToken, isWebSocketUpgrade, upgradeToken, sshRemoteAddr.
		rh := requestHost(req)
		if rh != strings.ToLower(rh) {
			t.Fatalf("requestHost(%q) = %q is not lowercased", host, rh)
		}
		_ = headerHasToken(req.Header, "Connection", "upgrade")
		_ = isWebSocketUpgrade(req)

		tok := upgradeToken(req)
		if rawAuth != "" {
			if tok != rawAuth {
				t.Fatalf("upgradeToken preferred wrong source: got %q, want %q", tok, rawAuth)
			}
		} else if wsProto != "" {
			wantTok := strings.TrimSpace(strings.Split(wsProto, ",")[0])
			if tok != wantTok {
				t.Fatalf("upgradeToken(Sec-WebSocket-Protocol=%q) = %q, want %q", wsProto, tok, wantTok)
			}
		} else if tok != "" {
			t.Fatalf("upgradeToken on empty headers = %q, want empty", tok)
		}

		if addr := srv.sshRemoteAddr(req, fallback); addr == nil {
			t.Fatalf("srv.sshRemoteAddr returned nil")
		}
		if addr := srvIP.sshRemoteAddr(req, fallback); addr == nil {
			t.Fatalf("srvIP.sshRemoteAddr returned nil")
		}

		// Raw fuzzed headers must never panic or authenticate (fuzzer lacks private keys).
		if _, ok := srv.verifyUpgradeAuth(req); ok {
			t.Fatalf("raw fuzzed headers unexpectedly authenticated")
		}

		// Synthesize fresh-timestamp tokens using tsOffset relative to time.Now().Unix()
		// so corpus seeds never expire and mutations reach signature parsing/verification.
		ts := strconv.FormatInt(time.Now().Unix()+int64(tsOffset), 10)
		makeReq := func(token string) *http.Request {
			r := &http.Request{
				Method:     http.MethodGet,
				URL:        &url.URL{Path: "/"},
				Host:       host,
				RemoteAddr: remoteAddr,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header:     make(http.Header),
			}
			if mode&1 == 0 {
				r.Header.Set(relayproto.SSHAuthHeader, token)
			} else {
				r.Header.Set("Sec-WebSocket-Protocol", token+", extra")
			}
			return r
		}

		usePub := pubBlob
		if mode&2 != 0 {
			usePub = knownEdBlob
		}
		synthTok := base64.RawURLEncoding.EncodeToString(usePub) + "." + ts + "." +
			base64.RawURLEncoding.EncodeToString(sigWire)
		if res, ok := srv.verifyUpgradeAuth(makeReq(synthTok)); ok {
			if res.Room.ID != room.ID || !upgradeAuthAllowed(res) {
				t.Fatalf("verifyUpgradeAuth returned disallowed lookup result: %+v", res)
			}
		}

		// Real-signature path: verify enrolled keys succeed inside window, fail outside
		// window, fail on Host tamper, and stranger keys always fail.
		if mode&4 != 0 {
			signReq := makeReq("")
			msg := []byte(relayproto.SSHAuthMessage(signReq.Method, signReq.URL.Path, signReq.Host, ts))

			// Stranger key must always be rejected even with a fresh valid signature.
			if sSig, err := strangerEd.Sign(rand.Reader, msg); err == nil {
				strangerTok := base64.RawURLEncoding.EncodeToString(strangerEd.PublicKey().Marshal()) + "." + ts + "." +
					base64.RawURLEncoding.EncodeToString(gossh.Marshal(sSig))
				if _, ok := srv.verifyUpgradeAuth(makeReq(strangerTok)); ok {
					t.Fatalf("stranger key unexpectedly authenticated")
				}
			}

			signer := knownEd
			if mode&8 != 0 {
				signer = knownEC
			}
			kSig, err := signer.Sign(rand.Reader, msg)
			if err != nil {
				t.Fatalf("signer.Sign: %v", err)
			}
			goodTok := base64.RawURLEncoding.EncodeToString(signer.PublicKey().Marshal()) + "." + ts + "." +
				base64.RawURLEncoding.EncodeToString(gossh.Marshal(kSig))
			goodReq := makeReq(goodTok)
			res, ok := srv.verifyUpgradeAuth(goodReq)
			if tsOffset >= -25 && tsOffset <= 25 {
				if !ok || res.Room.ID != room.ID {
					t.Fatalf("valid upgrade auth rejected (tsOffset=%d): ok=%v room=%q", tsOffset, ok, res.Room.ID)
				}
				// Tampering Host after signing must invalidate the signature.
				tamperedReq := makeReq(goodTok)
				tamperedReq.Host = host + ".tampered"
				if _, ok := srv.verifyUpgradeAuth(tamperedReq); ok {
					t.Fatalf("host-tampered upgrade auth unexpectedly accepted")
				}
			} else if tsOffset < -35 || tsOffset > 35 {
				if ok {
					t.Fatalf("out-of-window upgrade auth accepted (tsOffset=%d)", tsOffset)
				}
			}
		}
	})
}

func FuzzNormalizeRateLimitKey(f *testing.F) {
	f.Add("", uint32(0xc0000201), uint64(0x20010db800000000), uint64(1), uint64(2), uint16(443), "eth0")
	f.Add("198.51.100.7", uint32(0xc6336407), uint64(0x20010db8abcd1234), uint64(1), uint64(0xffffffffffffffff), uint16(54321), "en0")
	f.Add("198.51.100.7:54321", uint32(0x7f000001), uint64(0), uint64(1), uint64(2), uint16(80), "")
	f.Add("::ffff:192.0.2.1", uint32(0xc0000201), uint64(0), uint64(0x0000ffffc0000201), uint64(0x0000ffffc0000202), uint16(8080), "eth0")
	f.Add("[::ffff:192.0.2.1]", uint32(0xc0000202), uint64(0xfe80000000000000), uint64(1), uint64(0xdeadbeef), uint16(0), "lo0")
	f.Add("[2001:db8::1]", uint32(0), uint64(0x20010db800000000), uint64(0), uint64(0x1234), uint16(65535), "eth0")
	f.Add("[2001:db8::1%eth0]:8443", uint32(0xffffffff), uint64(0xfd00111122223333), uint64(0xaa), uint64(0xbb), uint16(8443), "wlan0")
	f.Add("  [2001:db8::1]  ", uint32(0x0a000001), uint64(0x20010db800000001), uint64(1), uint64(2), uint16(22), "eth1")
	f.Add("[[2001:db8::1]]", uint32(0), uint64(0x20010db800000000), uint64(1), uint64(2), uint16(443), "")
	f.Add("[]", uint32(0), uint64(0x20010db800000000), uint64(1), uint64(2), uint16(443), "")
	f.Add("  unknown-client  ", uint32(0), uint64(0x20010db800000000), uint64(1), uint64(2), uint16(443), "")
	f.Add("2001:db8::2% ", uint32(0), uint64(0x20010db800000000), uint64(1), uint64(2), uint16(443), " ")

	f.Fuzz(func(t *testing.T, raw string, v4 uint32, hi, lo1, lo2 uint64, port uint16, zone string) {
		// Arbitrary input invariants: trimmed and idempotent.
		got := normalizeRateLimitKey(raw)
		if got != strings.TrimSpace(got) {
			t.Fatalf("normalizeRateLimitKey(%q) = %q is not trimmed", raw, got)
		}
		if again := normalizeRateLimitKey(got); again != got {
			t.Fatalf("normalizeRateLimitKey not idempotent: %q -> %q -> %q", raw, got, again)
		}

		// IPv4 and IPv4-mapped IPv6 equivalence.
		var b4 [4]byte
		binary.BigEndian.PutUint32(b4[:], v4)
		ip4 := netip.AddrFrom4(b4)
		want4 := ip4.String()

		var bMapped [16]byte
		bMapped[10] = 0xff
		bMapped[11] = 0xff
		copy(bMapped[12:16], b4[:])
		mapped := netip.AddrFrom16(bMapped)

		for _, form := range []string{
			want4,
			" " + want4 + " ",
			netip.AddrPortFrom(ip4, port).String(),
			mapped.String(),
			"[" + mapped.String() + "]",
			netip.AddrPortFrom(mapped, port).String(),
			mapped.String() + "%eth0",
			"[" + mapped.String() + "%eth0]",
		} {
			if k := normalizeRateLimitKey(form); k != want4 {
				t.Fatalf("normalizeRateLimitKey(%q) = %q, want %q", form, k, want4)
			}
		}

		// Same-/64 IPv6 equivalence across bare, bracketed, zoned, and host:port forms.
		var b6a, b6b [16]byte
		binary.BigEndian.PutUint64(b6a[0:8], hi)
		binary.BigEndian.PutUint64(b6a[8:16], lo1)
		binary.BigEndian.PutUint64(b6b[0:8], hi)
		binary.BigEndian.PutUint64(b6b[8:16], lo2)
		a1 := netip.AddrFrom16(b6a)
		a2 := netip.AddrFrom16(b6b)

		// Exercise arbitrary zone string for no-panic + idempotency.
		for _, form := range []string{
			a1.String() + "%" + zone,
			"[" + a1.String() + "%" + zone + "]",
		} {
			k := normalizeRateLimitKey(form)
			if k != strings.TrimSpace(k) || normalizeRateLimitKey(k) != k {
				t.Fatalf("zoned form %q failed trim/idempotency: %q", form, k)
			}
		}

		if a1.Is4In6() || a2.Is4In6() {
			return
		}
		want6 := netip.PrefixFrom(a1, 64).Masked().String()
		v6Forms := []string{
			a1.String(),
			"[" + a1.String() + "]",
			"  [" + a1.String() + "]  ",
			netip.AddrPortFrom(a1, port).String(),
			a2.String(),
			"[" + a2.String() + "]",
			netip.AddrPortFrom(a2, port).String(),
			a2.WithZone("eth0").String(),
			"[" + a2.WithZone("eth0").String() + "]",
			netip.AddrPortFrom(a2.WithZone("eth0"), port).String(),
		}
		if zone != "" && zone == strings.TrimSpace(zone) {
			if _, err := netip.ParseAddr(a2.String() + "%" + zone); err == nil {
				v6Forms = append(v6Forms, a2.String()+"%"+zone, "["+a2.String()+"%"+zone+"]")
				withPort := "[" + a2.String() + "%" + zone + "]:" + strconv.Itoa(int(port))
				if _, apErr := netip.ParseAddrPort(withPort); apErr == nil {
					v6Forms = append(v6Forms, withPort)
				}
			}
		}
		for _, form := range v6Forms {
			if k := normalizeRateLimitKey(form); k != want6 {
				t.Fatalf("normalizeRateLimitKey(%q) = %q, want %q", form, k, want6)
			}
		}
	})
}
