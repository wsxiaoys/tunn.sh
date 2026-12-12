package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	randv2 "math/rand/v2"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
)

// runtimeDir is the per-user runtime directory for ephemeral sockets and locks
// (the ControlMaster socket and the signal proxy's Unix socket). It delegates
// to env.RuntimeDir: TUNN_RUNTIME, then $XDG_RUNTIME_DIR/tunn.sh when that
// variable is non-empty and absolute, otherwise /tmp/tunn-<uid> (or
// <os.TempDir()>/tunn on Windows). It is not created here; ensureRuntimeDir
// does that, 0700.
func runtimeDir() string {
	return env.RuntimeDir()
}

// ensureRuntimeDir creates runtimeDir() 0700 and returns it. A per-user 0700
// directory keeps the ControlMaster socket and the signal socket private.
func ensureRuntimeDir() (string, error) {
	dir := runtimeDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// ControlSocketPath is the shared ControlMaster socket path pattern (ssh's
// %C), under runtimeDir(). `tunn _sync` reuses it so its background ssh reuses
// the dial agent's warm master instead of opening a new handshake.
func ControlSocketPath() string {
	dir, err := ensureRuntimeDir()
	if err != nil {
		// Fall back to a best-effort join: ssh will report a real error if the
		// directory is unusable, and a dial must not fail on the control path.
		dir = runtimeDir()
	}
	return filepath.Join(dir, "%C")
}

// splitRelay splits an ssh host ("tunn.sh") from an optional port.
func splitRelay(s string) (host, port string) {
	if h, p, err := net.SplitHostPort(s); err == nil {
		return h, p
	}
	return s, ""
}

// ── TLS pinning ─────────────────────────────────────────────────────────────

// parseHostKey parses the node's inner SSH host key (authorized_keys format)
// and returns its ed25519 public key: the value the QUIC certificate must carry.
func parseHostKey(line string) (ed25519.PublicKey, error) {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(line)))
	if err != nil {
		return nil, err
	}
	cpk, ok := key.(ssh.CryptoPublicKey)
	if !ok {
		return nil, errors.New("host key is not a crypto key")
	}
	pub, ok := cpk.CryptoPublicKey().(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("host key is not ed25519")
	}
	return pub, nil
}

// pinTLS builds the QUIC client TLS config: the node's certificate is accepted
// only when its leaf key equals hostPub, so an impostor (LAN or WAN, first
// connect included) is rejected. SNI/hostname verification is not used — the
// pin is the whole identity.
func pinTLS(hostPub ed25519.PublicKey) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN3},
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("direct: no certificate")
			}
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPub) {
				return errors.New("direct: node certificate does not match its host key")
			}
			return nil
		},
	}
}

// pinTLSDirect builds the QUIC client TLS config for a direct (LAN, WAN, or
// peer-relay) dial. It pins the node's host key and carries the one-time punch
// token and hello flags in the TLS 1.3 ServerName over tunn-direct/3 so the
// connect completes in one RTT with no stream preface.
func pinTLSDirect(hostPub ed25519.PublicKey, token string, flags byte) *tls.Config {
	c := pinTLS(hostPub)
	if sni := proto.EncodeDirectSNI(token, flags); sni != "" {
		c.ServerName = sni
	}
	return c
}

// pinTLSDirectCached is pinTLSDirect with a client session-ticket cache attached
// so a repeat direct dial to the same node can resume in 0-RTT. A nil cache
// leaves the config exactly as pinTLSDirect built it (a plain 1-RTT dial). It
// takes the concrete *ticketCache (not the interface) so a disabled cache
// cannot arrive as a non-nil interface holding a nil pointer.
func pinTLSDirectCached(hostPub ed25519.PublicKey, token string, flags byte, cache *ticketCache) *tls.Config {
	c := pinTLSDirect(hostPub, token, flags)
	if cache != nil {
		c.ClientSessionCache = cache
	}
	return c
}

// directTLS builds the direct-dial TLS config for a node whose ed25519 host key
// is hostPub, attaching this run's host-key-bound session-ticket cache when
// 0-RTT is enabled (see ticketcache.go). It never attaches a cache to a
// peer-relay leg (pinTLS): only rung 3 (tunn-direct/3) can resume.
func (r *runner) directTLS(hostPub ed25519.PublicKey, token string, flags byte) *tls.Config {
	return pinTLSDirectCached(hostPub, token, flags, r.ticketCacheFor(hostPub))
}

// pinTLSTicket builds the QUIC client TLS config for a WARM (ticket-only) direct
// dial: it pins the node's host key like pinTLSDirect, but carries no punch
// token — the ServerName encodes only the hello flags (EncodeDirectTicketSNI).
// The node admits such a name only when the TLS handshake resumes a prior
// rung-3 session, so a caller must attach a session-ticket cache via
// pinTLSTicketCached for the dial to succeed.
func pinTLSTicket(hostPub ed25519.PublicKey, flags byte) *tls.Config {
	c := pinTLS(hostPub)
	c.ServerName = proto.EncodeDirectTicketSNI(flags)
	// Offer ONLY rung 3: a ticket-only name carries no punch token, so a node
	// that cannot speak tunn-direct/3 can never admit it. Offering rung 2 as
	// well would let an old node select it and then hang the caller in the
	// rung-2 preface until prefaceTimeout; restricting to rung 3 makes such a
	// node fail the TLS handshake in one RTT, so the warm miss falls through to
	// the cold start immediately.
	c.NextProtos = []string{proto.DirectALPN3}
	return c
}

// pinTLSTicketCached is pinTLSTicket with the host-key-bound session-ticket
// cache attached, so the dial resumes in 0-RTT. A nil cache leaves it a
// non-resuming config, which the node refuses (no resumed session).
func pinTLSTicketCached(hostPub ed25519.PublicKey, flags byte, cache *ticketCache) *tls.Config {
	c := pinTLSTicket(hostPub, flags)
	if cache != nil {
		c.ClientSessionCache = cache
	}
	return c
}

// newToken is a one-time punch token (16 random bytes, hex).
func newToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

// ── candidate helpers ───────────────────────────────────────────────────────

// candidatesOfType returns the candidates of one ICE type, in input order.
func candidatesOfType(cands []proto.Candidate, typ string) []proto.Candidate {
	var out []proto.Candidate
	for _, c := range cands {
		if c.Type == typ {
			out = append(out, c)
		}
	}
	return out
}

func hasCandidateType(cands []proto.Candidate, typ string) bool {
	for _, c := range cands {
		if c.Type == typ {
			return true
		}
	}
	return false
}

// isPublicCandidate reports whether c's Host is a globally routable public
// unicast IP (global IPv6 or public IPv4 — not RFC1918, ULA, loopback, CGNAT,
// or link-local).
func isPublicCandidate(c proto.Candidate) bool {
	ip, err := netip.ParseAddr(c.Host)
	if err != nil {
		return false
	}
	return netiface.IsPublic(ip)
}

// happyEyeballsDelay is the RFC 8305-style head start given to IPv6 candidates
// when racing a mixed-family WAN candidate list (both IPv6 and IPv4 present).
const happyEyeballsDelay = 50 * time.Millisecond

// isIPv6Candidate reports whether c's Host is a native IPv6 address (after
// unmapping IPv4-mapped IPv6 forms).
func isIPv6Candidate(c proto.Candidate) bool {
	ip, err := netip.ParseAddr(c.Host)
	if err != nil {
		return false
	}
	return ip.Unmap().Is6()
}

// splitByIPFamily partitions cands into IPv6 and non-IPv6 (IPv4) slices while
// preserving relative input order.
func splitByIPFamily(cands []proto.Candidate) (v6, v4 []proto.Candidate) {
	for _, c := range cands {
		if isIPv6Candidate(c) {
			v6 = append(v6, c)
		} else {
			v4 = append(v4, c)
		}
	}
	return v6, v4
}

// waitHappyEyeballs waits up to delay for IPv6 probes to finish before
// releasing IPv4 candidates. It returns false if ctx is canceled first, and
// true as soon as either delay elapses or v6Done closes (all IPv6 probes
// finished/failed early).
func waitHappyEyeballs(ctx context.Context, v6Done <-chan struct{}, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-v6Done:
		return ctx.Err() == nil
	case <-t.C:
		return ctx.Err() == nil
	}
}

// isLANHost reports whether c is a LAN host candidate: type "host" and either
// non-public (RFC1918, ULA, loopback, unparseable) or sharing a subnet with one
// of the caller's local interfaces.
func isLANHost(local []netiface.Addr, c proto.Candidate) bool {
	if c.Type != "host" {
		return false
	}
	return !isPublicCandidate(c) || isLocalCandidate(local, c)
}

// isPublicWANHost reports whether c is a remotely routable public-unicast host
// candidate (global IPv6 or public IPv4 not on any of the caller's own subnets).
func isPublicWANHost(local []netiface.Addr, c proto.Candidate) bool {
	if c.Type != "host" {
		return false
	}
	return isPublicCandidate(c) && !isLocalCandidate(local, c)
}

// lanHostCandidates returns the LAN host candidates (RFC1918, ULA, loopback,
// same-subnet): addresses probed on the LAN path. Remote public-unicast host
// candidates (global IPv6, public IPv4) are excluded so they are routed and
// timed as WAN direct paths instead.
func lanHostCandidates(cands []proto.Candidate) []proto.Candidate {
	local := netiface.List()
	var out []proto.Candidate
	for _, c := range cands {
		if isLANHost(local, c) {
			out = append(out, c)
		}
	}
	return out
}

// wanDirectCandidates returns candidates that are directly WAN-routable without
// IPv4 NAT hole-punching: remote public-unicast host candidates (global IPv6 /
// public IPv4) and IPv6 srflx candidates. They are never gated on IPv4 STUN or
// IPv4 symmetric-NAT checks.
func wanDirectCandidates(cands []proto.Candidate) []proto.Candidate {
	local := netiface.List()
	var out []proto.Candidate
	for _, c := range cands {
		if c.Type == "srflx" && isIPv6Candidate(c) {
			out = append(out, c)
		}
	}
	for _, c := range cands {
		if isPublicWANHost(local, c) {
			out = append(out, c)
		}
	}
	return dedupeCandidates(out)
}

// wanPunchCandidates returns IPv4 srflx candidates that require IPv4 NAT
// hole-punching and remain subject to IPv4 NAT classification gates.
func wanPunchCandidates(cands []proto.Candidate) []proto.Candidate {
	var out []proto.Candidate
	for _, c := range cands {
		if c.Type == "srflx" && !isIPv6Candidate(c) {
			out = append(out, c)
		}
	}
	return dedupeCandidates(out)
}

// wanCandidates returns all WAN-routable candidates: srflx (v4 & v6) plus
// remote public-unicast host candidates, deduplicated by (Host, Port) with
// srflx preferred over host when both share the same endpoint.
func wanCandidates(cands []proto.Candidate) []proto.Candidate {
	local := netiface.List()
	var out []proto.Candidate
	for _, c := range cands {
		if c.Type == "srflx" {
			out = append(out, c)
		}
	}
	for _, c := range cands {
		if isPublicWANHost(local, c) {
			out = append(out, c)
		}
	}
	return dedupeCandidates(out)
}

// dedupeCandidates removes duplicate (Host, Port) entries while preserving
// input order, normalizing valid IP literals (e.g. unmapping 4-in-6 forms).
func dedupeCandidates(cands []proto.Candidate) []proto.Candidate {
	if len(cands) <= 1 {
		return cands
	}
	type candKey struct {
		host string
		port int
	}
	seen := make(map[candKey]struct{}, len(cands))
	out := make([]proto.Candidate, 0, len(cands))
	for _, c := range cands {
		h := c.Host
		if ip, err := netip.ParseAddr(h); err == nil {
			h = ip.Unmap().String()
		}
		k := candKey{host: h, port: c.Port}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, c)
	}
	return out
}

// synthesizeNAT64Candidates appends RFC 6052 NAT64-synthesized IPv6 candidates
// for remote public IPv4 candidates when the local host has no IPv4 route and
// RFC 7050 discovered a NAT64 prefix. On dual-stack hosts (or when no NAT64
// prefix is available) it returns cands unchanged with no allocations.
//
// Only globally routable public IPv4 addresses are synthesized (loopback,
// link-local, RFC1918 private, and CGNAT 100.64/10 are skipped since NAT64
// gateways only route public IPv4). Candidate metadata (Type, Port, Priority,
// etc.) is preserved and duplicates against existing IPv6 candidates are
// omitted.
func synthesizeNAT64Candidates(ctx context.Context, cands []proto.Candidate) []proto.Candidate {
	if len(cands) == 0 {
		return cands
	}
	pfx, ok := netiface.NAT64(ctx)
	if !ok {
		return cands
	}
	return synthesizeCandidatesWithPrefix(cands, pfx)
}

func synthesizeCandidatesWithPrefix(cands []proto.Candidate, pfx netiface.NAT64Prefix) []proto.Candidate {
	if len(cands) == 0 || !pfx.IsValid() {
		return cands
	}
	type candKey struct {
		host string
		port int
	}
	seen := make(map[candKey]struct{}, len(cands))
	for _, c := range cands {
		h := c.Host
		if ip, err := netip.ParseAddr(h); err == nil {
			h = ip.Unmap().String()
		}
		seen[candKey{host: h, port: c.Port}] = struct{}{}
	}
	var added []proto.Candidate
	for _, c := range cands {
		ip, err := netip.ParseAddr(c.Host)
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if !ip.Is4() || !netiface.IsPublic(ip) {
			continue
		}
		v6, ok := pfx.Synthesize(ip)
		if !ok {
			continue
		}
		h := v6.String()
		k := candKey{host: h, port: c.Port}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		synth := c
		synth.Host = h
		added = append(added, synth)
	}
	if len(added) == 0 {
		return cands
	}
	out := make([]proto.Candidate, 0, len(cands)+len(added))
	out = append(out, cands...)
	out = append(out, added...)
	return out
}

// orderCandidates deduplicates by (Host, Port) and sorts candidates so local
// (same-subnet/loopback) addresses come first, then public unicast addresses,
// then other private addresses, then unparseable hosts.
func orderCandidates(cands []proto.Candidate) []proto.Candidate {
	local := netiface.List()
	out := dedupeCandidates(append([]proto.Candidate(nil), cands...))
	sort.SliceStable(out, func(i, j int) bool {
		return rank(local, out[i]) < rank(local, out[j])
	})
	return out
}

func rank(local []netiface.Addr, c proto.Candidate) int {
	if isLocalCandidate(local, c) {
		return 0
	}
	ip, err := netip.ParseAddr(c.Host)
	if err != nil {
		return 3
	}
	if netiface.IsPublic(ip) {
		return 1
	}
	return 2
}

// isLocalCandidate reports whether c is reachable over the caller's own link:
// a loopback address (a same-host node, which netiface.List deliberately omits)
// or a host sharing a subnet with one of the caller's interfaces. Such a
// candidate is worth racing first, and — for `host` candidates — the LAN head
// start; a private address in a different subnet is not (it can still answer
// over a routed VLAN/VPN, just not via the local link).
func isLocalCandidate(local []netiface.Addr, c proto.Candidate) bool {
	ip, err := netip.ParseAddr(c.Host)
	if err != nil {
		return false
	}
	if ip.Unmap().IsLoopback() {
		return true
	}
	_, ok := netiface.SameSubnet(local, ip)
	return ok
}

// hasLocalLan reports whether any LAN (host) candidate is on the caller's own
// link (see isLocalCandidate).
func hasLocalLan(local []netiface.Addr, lan []proto.Candidate) bool {
	for _, c := range lan {
		if isLocalCandidate(local, c) {
			return true
		}
	}
	return false
}

// sleepCtx sleeps for d unless ctx ends first, reporting whether the full sleep
// elapsed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// jitterBackoff applies ±20% uniform jitter to d (i.e. [0.8*d, 1.2*d]) so
// concurrent clients backing off after an outage do not retry in lockstep.
// Non-positive durations are returned unchanged.
func jitterBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	return time.Duration(float64(d) * (0.8 + randv2.Float64()*0.4))
}

// withCacheLock serializes a read-modify-write on cachePath across processes
// and goroutines using an exclusive flock on a sidecar "<cachePath>.lock" file.
// If the cache directory cannot be created, fn is skipped; if locking fails,
// fn still runs best-effort so caches never break a dial.
func withCacheLock(cachePath string, fn func()) {
	if os.MkdirAll(filepath.Dir(cachePath), 0o700) != nil {
		return
	}
	unlock, _ := lockFile(cachePath + ".lock")
	defer unlock()
	fn()
}

// ── duplex paths ────────────────────────────────────────────────────────────
