package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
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

// tryLock takes a non-blocking exclusive flock on path. It returns a release
// func and whether the lock was acquired.
func tryLock(path string) (func(), bool) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return func() {}, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return func() {}, false
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, true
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

// orderCandidates sorts the candidates so the ones sharing a subnet with a
// local address come first (far likelier to answer); the rest follow. ICE's
// publish-all, match-at-the-agent pattern, done in the dialer.
func orderCandidates(cands []proto.Candidate) []proto.Candidate {
	local := netiface.List()
	out := append([]proto.Candidate(nil), cands...)
	sort.SliceStable(out, func(i, j int) bool {
		return rank(local, out[i]) < rank(local, out[j])
	})
	return out
}

func rank(local []netiface.Addr, c proto.Candidate) int {
	if isLocalCandidate(local, c) {
		return 0
	}
	if _, err := netip.ParseAddr(c.Host); err != nil {
		return 2
	}
	return 1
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

// ── duplex paths ────────────────────────────────────────────────────────────
