package tun

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
)

func fuzzBuildDNSQuery(id uint16, domain string, qtype dnsmessage.Type, qr bool) []byte {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:               id,
		Response:         qr,
		RecursionDesired: true,
	})
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{
		Name:  dnsmessage.MustNewName(domain),
		Type:  qtype,
		Class: dnsmessage.ClassINET,
	})
	raw, _ := b.Finish()
	return raw
}

func fuzzBuildDNSAResponse(id uint16, domain string, ip [4]byte, rcode dnsmessage.RCode) []byte {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 id,
		Response:           true,
		RecursionDesired:   true,
		RecursionAvailable: true,
		RCode:              rcode,
	})
	b.EnableCompression()
	_ = b.StartQuestions()
	q := dnsmessage.Question{
		Name:  dnsmessage.MustNewName(domain),
		Type:  dnsmessage.TypeA,
		Class: dnsmessage.ClassINET,
	}
	_ = b.Question(q)
	if rcode == dnsmessage.RCodeSuccess {
		_ = b.StartAnswers()
		_ = b.AResource(dnsmessage.ResourceHeader{
			Name:  q.Name,
			Type:  dnsmessage.TypeA,
			Class: dnsmessage.ClassINET,
			TTL:   60,
		}, dnsmessage.AResource{A: ip})
	}
	raw, _ := b.Finish()
	return raw
}

func FuzzDNSHandleLocal(f *testing.F) {
	// Valid A, AAAA, TXT queries across exit, .tunn, and direct domains.
	f.Add(fuzzBuildDNSQuery(0x1234, "example.com.", dnsmessage.TypeA, false))
	f.Add(fuzzBuildDNSQuery(0x1235, "gpu.tunn.", dnsmessage.TypeA, false))
	f.Add(fuzzBuildDNSQuery(0x1236, "direct.example.", dnsmessage.TypeA, false))
	f.Add(fuzzBuildDNSQuery(0x1237, "example.com.", dnsmessage.TypeAAAA, false))
	f.Add(fuzzBuildDNSQuery(0x1238, "example.com.", dnsmessage.TypeTXT, false))

	// Reflected QR=1 packets (must never allocate Fake-IP or emit a response).
	f.Add(fuzzBuildDNSQuery(0x4242, "reflect.example.com.", dnsmessage.TypeA, true))
	f.Add(fuzzBuildDNSQuery(0x4243, "gpu.tunn.", dnsmessage.TypeA, true))
	f.Add(fuzzBuildDNSAResponse(0x4244, "example.com.", [4]byte{203, 0, 113, 1}, dnsmessage.RCodeSuccess))

	// Truncated, empty, zero-question, and compression-loop packets.
	f.Add([]byte{})
	f.Add([]byte{0x00, 0x01, 0x00})
	f.Add([]byte{0x12, 0x34, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
	// Direct self-referencing compression pointer at offset 12 (0xC00C).
	f.Add([]byte{
		0xaa, 0xbb, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0xc0, 0x0c, 0x00, 0x01, 0x00, 0x01,
	})
	// 2-hop mutual compression pointer cycle (offset 12 -> 14 -> 12).
	f.Add([]byte{
		0xaa, 0xbc, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0xc0, 0x0e, 0xc0, 0x0c, 0x00, 0x01, 0x00, 0x01,
	})
	// Label length exceeding packet bounds.
	f.Add([]byte{
		0xaa, 0xbd, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x3f, 'a', 'b', 'c', 0x00, 0x00, 0x01, 0x00, 0x01,
	})

	router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
	router.SetDirectHosts([]string{"direct.example"})

	f.Fuzz(func(t *testing.T, raw []byte) {
		pool, err := newFakeIPPool(DefaultFakeIPPrefix, DefaultDNSAddr, DefaultLocalAddr, 16)
		if err != nil {
			t.Fatalf("newFakeIPPool: %v", err)
		}
		var queries, fakeAllocs atomic.Uint64
		h := &dnsHandler{
			router:     router,
			fakeIPs:    pool,
			dnsAddr:    DefaultDNSAddr,
			localAddr:  DefaultLocalAddr,
			queries:    &queries,
			fakeAllocs: &fakeAllocs,
		}

		resp, direct, handled, err := h.handleLocal(raw)

		// Invariant: reflected QR=1 queries never allocate Fake-IPs or emit responses.
		if len(raw) >= 12 && (raw[2]&0x80) != 0 {
			if !handled || len(resp) != 0 || direct != nil || err != nil {
				t.Fatalf("QR=1 packet not dropped cleanly: handled=%v len(resp)=%d direct=%v err=%v",
					handled, len(resp), direct, err)
			}
			if fakeAllocs.Load() != 0 {
				t.Fatalf("QR=1 packet allocated %d Fake-IPs", fakeAllocs.Load())
			}
		}

		// Invariant: unhandled queries must provide direct metadata without error.
		if !handled {
			if direct == nil || err != nil || len(resp) != 0 {
				t.Fatalf("unhandled query inconsistent: direct=%v err=%v len(resp)=%d", direct, err, len(resp))
			}
		}

		// Invariant: any emitted response must be a valid DNS response header matching tx ID.
		if handled && len(resp) > 0 && err == nil {
			var p dnsmessage.Parser
			hdr, perr := p.Start(resp)
			if perr != nil {
				t.Fatalf("emitted invalid DNS response: %v", perr)
			}
			if !hdr.Response {
				t.Fatalf("emitted response without QR=1")
			}
			if len(raw) >= 2 && hdr.ID != binary.BigEndian.Uint16(raw[:2]) {
				t.Fatalf("emitted response ID 0x%04x != query ID 0x%04x", hdr.ID, binary.BigEndian.Uint16(raw[:2]))
			}
		}

		// Also exercise TCP length-prefixed DNS framing without panicking.
		if msg, terr := readDNSMessageTCP(bytes.NewReader(raw)); terr == nil {
			if len(msg) == 0 || len(msg) > 65535 {
				t.Fatalf("readDNSMessageTCP returned invalid length %d", len(msg))
			}
		}
	})
}

func FuzzDNSUpstreamResponse(f *testing.F) {
	qA := fuzzBuildDNSQuery(0x1122, "direct.example.", dnsmessage.TypeA, false)
	f.Add(qA, fuzzBuildDNSAResponse(0x1122, "direct.example.", [4]byte{203, 0, 113, 10}, dnsmessage.RCodeSuccess))
	// Private / loopback / Fake-IP answers must never enter realIPCache.
	f.Add(qA, fuzzBuildDNSAResponse(0x1122, "direct.example.", [4]byte{127, 0, 0, 1}, dnsmessage.RCodeSuccess))
	f.Add(qA, fuzzBuildDNSAResponse(0x1122, "direct.example.", [4]byte{198, 18, 0, 5}, dnsmessage.RCodeSuccess))
	f.Add(qA, fuzzBuildDNSAResponse(0x1122, "direct.example.", [4]byte{10, 0, 0, 1}, dnsmessage.RCodeSuccess))
	// Failover / error RCodes and reflected QR=0 responses.
	f.Add(qA, fuzzBuildDNSAResponse(0x1122, "direct.example.", [4]byte{}, dnsmessage.RCodeServerFailure))
	f.Add(qA, fuzzBuildDNSAResponse(0x1122, "direct.example.", [4]byte{}, dnsmessage.RCodeRefused))
	f.Add(qA, qA)
	// Mismatched tx ID.
	f.Add(qA, fuzzBuildDNSAResponse(0x9999, "direct.example.", [4]byte{203, 0, 113, 10}, dnsmessage.RCodeSuccess))
	// Compression loop inside answer section.
	f.Add(qA, []byte{
		0x11, 0x22, 0x81, 0x80, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00,
		0xc0, 0x0c, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3c, 0x00, 0x04, 203, 0, 113, 1,
	})
	// Short/empty inputs.
	f.Add([]byte{}, []byte{})
	f.Add([]byte{0x11, 0x22}, []byte{0x11, 0x22, 0x80})

	pool, err := newFakeIPPool(DefaultFakeIPPrefix, DefaultDNSAddr, DefaultLocalAddr, 16)
	if err != nil {
		f.Fatalf("newFakeIPPool: %v", err)
	}

	f.Fuzz(func(t *testing.T, query, resp []byte) {
		matched := isMatchingDNSResponse(resp, query)
		if len(resp) < 12 && matched {
			t.Fatalf("isMatchingDNSResponse accepted short response len=%d", len(resp))
		}
		if len(resp) >= 12 && (resp[2]&0x80) == 0 && matched {
			t.Fatalf("isMatchingDNSResponse accepted QR=0 response")
		}
		if len(resp) >= 12 && len(query) >= 2 && (resp[0] != query[0] || resp[1] != query[1]) && matched {
			t.Fatalf("isMatchingDNSResponse accepted mismatched tx ID")
		}

		_ = isFailoverDNSRCode(resp)

		cache := newRealIPCache(32, time.Minute)
		h := &dnsHandler{
			fakeIPs: pool,
			realIPs: cache,
		}
		h.recordDirectAnswers("direct.example", resp)

		// Invariant: realIPCache never retains disallowed/private IPs or Fake-IPs.
		cache.mu.Lock()
		for ip := range cache.byIP {
			if !exit.IsAllowedExitIP(ip) {
				cache.mu.Unlock()
				t.Fatalf("recordDirectAnswers cached disallowed IP %s", ip)
			}
			if pool.Contains(ip) {
				cache.mu.Unlock()
				t.Fatalf("recordDirectAnswers cached Fake-IP %s", ip)
			}
		}
		cache.mu.Unlock()
	})
}

func FuzzDNSNormalizeUpstreamEntry(f *testing.F) {
	seeds := []string{
		"",
		"   ",
		"1.1.1.1",
		"1.1.1.1:53",
		"8.8.8.8:5353",
		"2606:4700:4700::1111",
		"[2606:4700:4700::1111]",
		"[2606:4700:4700::1111]:",
		"[2606:4700:4700::1111]:53",
		"0.0.0.0",
		"0.0.0.0:53",
		"[0.0.0.0]",
		"[0.0.0.0]:53",
		"::",
		"[::]",
		"[::]:53",
		"::ffff:0.0.0.0",
		"[::ffff:0.0.0.0]:53",
		"198.18.0.1",
		"198.18.0.1:53",
		"198.18.0.2",
		"198.18.0.2:53",
		"[::ffff:198.18.0.1]",
		"[::ffff:198.18.0.1]:53",
		"[::ffff:198.18.0.2]:53",
		":53",
		"[]",
		"[]:53",
		"0.0.0.0%lo",
		"198.18.0.1%lo0",
		"::%eth0",
		"[::%eth0]:53",
		"[::ffff:198.18.0.1%eth0]:53",
		"dns.google:53",
		"default",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	h := &dnsHandler{
		dnsAddr:   DefaultDNSAddr,
		localAddr: DefaultLocalAddr,
	}

	f.Fuzz(func(t *testing.T, raw string) {
		norm, ok := h.normalizeUpstreamEntry(raw)
		if !ok {
			return
		}
		if strings.TrimSpace(norm) == "" {
			t.Fatalf("normalizeUpstreamEntry(%q) returned ok with blank norm %q", raw, norm)
		}

		// Extract host portion from normalized output and verify it is never
		// empty, unspecified, or a loop address (dnsAddr/localAddr).
		host := norm
		if splitHost, _, err := net.SplitHostPort(norm); err == nil {
			if strings.TrimSpace(splitHost) == "" {
				t.Fatalf("normalizeUpstreamEntry(%q) = %q has empty/unspecified host", raw, norm)
			}
			host = splitHost
		}
		if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
			host = host[1 : len(host)-1]
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			// Check both the parsed address and its zone-stripped form so zoned
			// unspecified/loop addresses cannot bypass the loop guard.
			if h.isLoopUpstreamIP(ip) || h.isLoopUpstreamIP(ip.WithZone("")) {
				t.Fatalf("normalizeUpstreamEntry(%q) = %q accepted loop/unspecified IP %s", raw, norm, ip)
			}
		}
	})
}
