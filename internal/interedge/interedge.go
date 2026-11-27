// Package interedge is the transport between edges (PLAN-M11 §2.2): a
// listener on this edge's private inter-edge address and a pool of yamux
// sessions dialed to the other edges, one per peer.
//
// Every TCP connection starts with a hello exchange, one JSON line each way:
// the dialer sends {version, edge}, the listener answers with its own, then
// the connection carries a yamux session (dialer = client). The hello is
// informational, never authentication (M11-D1/D2): the version makes a
// mixed-version roll fail cleanly, the edge id names the peer in logs. The
// private network is the trust boundary, and a splice is authorized by the
// holding edge's own Allowed re-check (M11-D9).
package interedge

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/yamux"
)

// Version is the inter-edge protocol version both ends must speak. An edge
// refuses a hello with any other version.
const Version = 1

const (
	// helloTimeout bounds the hello exchange on a new connection.
	helloTimeout = 10 * time.Second
	// maxHello bounds one hello line.
	maxHello = 1024
	// keepAliveInterval detects a dead peer, as Mesh.Serve does on a node
	// tunnel, so its pooled session is discarded and redialed.
	keepAliveInterval = 20 * time.Second
	// streamWindow is the inter-edge yamux stream window (M11-D20): a
	// tunable constant, not a design decision. A stream's throughput is at
	// most window/RTT, and yamux's 256 KB default would cap a cross-region
	// splice at ~1.7 MB/s; 4 MB allows ~27 MB/s at 150 ms.
	streamWindow = 4 << 20
)

// hello is the first line each end sends.
type hello struct {
	Version int    `json:"version"`
	Edge    string `json:"edge"`
}

// writeHello sends h as one line.
func writeHello(w io.Writer, h hello) error {
	b, _ := json.Marshal(h)
	_, err := w.Write(append(b, '\n'))
	return err
}

// readHello reads the peer's hello line from r and refuses an unknown
// version.
func readHello(r *bufio.Reader) (hello, error) {
	var line []byte
	for {
		frag, err := r.ReadSlice('\n')
		line = append(line, frag...)
		if len(line) > maxHello {
			return hello{}, errors.New("hello: line too long")
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return hello{}, fmt.Errorf("hello: %w", err)
		}
	}
	var h hello
	if err := json.Unmarshal(line, &h); err != nil {
		return hello{}, fmt.Errorf("hello: %w", err)
	}
	if h.Version != Version {
		return hello{}, fmt.Errorf("hello: unsupported version %d from edge %q (want %d)", h.Version, h.Edge, Version)
	}
	return h, nil
}

// bufConn reads through the reader the hello was read with, so bytes the
// peer sent right after its hello are not lost to the yamux session.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// yamuxConfig is the inter-edge session's yamux configuration.
func yamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = keepAliveInterval
	cfg.MaxStreamWindowSize = streamWindow
	return cfg
}

// CheckAddr validates an inter-edge address (M11-D5): HOST:PORT, bound and
// advertised verbatim. The listener has no app-layer authentication
// (M11-D2), so a wildcard host is refused: it would expose the listener on
// every interface, far past the private network. Port 0 is refused too: an
// ephemeral port could not be advertised verbatim.
func CheckAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("inter-edge address %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		return fmt.Errorf("inter-edge address %q is a wildcard; the listener is unauthenticated, give this machine's private address", addr)
	}
	if p, err := strconv.ParseUint(port, 10, 16); err != nil || p == 0 {
		return fmt.Errorf("inter-edge address %q needs an explicit port", addr)
	}
	return nil
}

// Auto is the inter-edge address setting that means "this machine's own
// address" (M11-D26): one fleet-wide value, resolved at boot by ResolveAddr.
const Auto = "auto"

// AutoPort is the port an Auto address binds and advertises.
const AutoPort = 7443

// ResolveAddr returns the inter-edge address to bind and advertise for the
// setting addr: addr itself, unless it is Auto (M11-D26). Auto resolves to
// the host's single unique-local IPv6 address (fc00::/7, an IANA range; on
// Fly it is the 6PN address) on AutoPort, taken from interfaceAddrs
// (net.InterfaceAddrs outside tests). Loopback, link-local and IPv4
// addresses are never candidates. Zero or several candidates is an error
// naming the explicit form: Auto refuses rather than guesses.
func ResolveAddr(addr string, interfaceAddrs func() ([]net.Addr, error)) (string, error) {
	if addr != Auto {
		return addr, nil
	}
	addrs, err := interfaceAddrs()
	if err != nil {
		return "", fmt.Errorf("inter-edge address auto: listing interface addresses: %w", err)
	}
	var ula []string
	seen := map[string]bool{}
	for _, a := range addrs {
		var ip net.IP
		switch a := a.(type) {
		case *net.IPNet:
			ip = a.IP
		case *net.IPAddr:
			ip = a.IP
		}
		if ip == nil || ip.To4() != nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || !ip.IsPrivate() {
			continue
		}
		// For IPv6, IsPrivate is exactly fc00::/7.
		if s := ip.String(); !seen[s] {
			seen[s] = true
			ula = append(ula, s)
		}
	}
	switch len(ula) {
	case 1:
		return net.JoinHostPort(ula[0], strconv.Itoa(AutoPort)), nil
	case 0:
		return "", errors.New("inter-edge address auto: this host has no unique-local IPv6 address (fc00::/7); give the explicit form, --edge-addr HOST:PORT")
	default:
		return "", fmt.Errorf("inter-edge address auto: this host has %d unique-local IPv6 addresses (fc00::/7: %s), so the choice is ambiguous; give the explicit form, --edge-addr HOST:PORT",
			len(ula), strings.Join(ula, ", "))
	}
}
