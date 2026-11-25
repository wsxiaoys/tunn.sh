package node

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// innerServer is the embedded SSH server terminating callers' end-to-end
// encrypted sessions. Only keys pushed by tunn.sh for this node may
// authenticate (admins, plus the other nodes if this one is reachable).
type innerServer struct {
	hostKey ssh.Signer
	shell   string  // --shell: command for plain interactive logins
	apps    *prober // local apps; their loopback ports may be forwarded

	mu   sync.RWMutex
	keys map[string]bool // ssh wire-format public keys

	cfg *ssh.ServerConfig
}

func newInnerServer(hostKey ssh.Signer, shell string) *innerServer {
	s := &innerServer{hostKey: hostKey, shell: shell, keys: map[string]bool{}}
	s.cfg = &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-tunn.sh-node",
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.RLock()
			ok := s.keys[string(key.Marshal())]
			s.mu.RUnlock()
			if !ok {
				return nil, errors.New("key not authorized for this node")
			}
			return &ssh.Permissions{Extensions: map[string]string{
				"fp": ssh.FingerprintSHA256(key),
			}}, nil
		},
	}
	s.cfg.AddHostKey(hostKey)
	return s
}

func (s *innerServer) setKeys(lines []string) {
	keys := map[string]bool{}
	for _, l := range lines {
		pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(l))
		if err == nil {
			keys[string(pk.Marshal())] = true
		}
	}
	s.mu.Lock()
	s.keys = keys
	s.mu.Unlock()
}

func (s *innerServer) hostKeyString() string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.hostKey.PublicKey())))
}

// serveConn runs one inner SSH connection on a relayed stream.
func (s *innerServer) serveConn(c net.Conn) {
	defer c.Close()
	sc, chans, reqs, err := ssh.NewServerConn(c, s.cfg)
	if err != nil {
		return
	}
	defer sc.Close()
	go ssh.DiscardRequests(reqs) // no global requests (no -R forwarding)
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			ch, creqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go newSession(s, ch).serve(creqs)
		case "direct-tcpip":
			go s.forward(nc)
		default:
			_ = nc.Reject(ssh.Prohibited, "tunn: unsupported channel type")
		}
	}
}

// directTCPIP is the RFC 4254 §7.2 channel payload.
type directTCPIP struct {
	Host     string
	Port     uint32
	OrigHost string
	OrigPort uint32
}

// forward serves `ssh -L`: only to loopback, and only to the port of a local
// app the probe found (PLAN-M3 §5). The node dials the port itself, so the
// app sees a local connection.
func (s *innerServer) forward(nc ssh.NewChannel) {
	var d directTCPIP
	if err := ssh.Unmarshal(nc.ExtraData(), &d); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "tunn: bad direct-tcpip request")
		return
	}
	if !isLoopback(d.Host) {
		_ = nc.Reject(ssh.Prohibited, "tunn: forwarding is limited to 127.0.0.1 on the node")
		return
	}
	port := int(d.Port)
	if s.apps == nil || !s.apps.allows(port) {
		if s.apps != nil {
			s.apps.reprobe() // Ovis may have moved
		}
		if s.apps == nil || !s.apps.allows(port) {
			_ = nc.Reject(ssh.Prohibited, "tunn: port "+strconv.Itoa(port)+
				" is not a local app on this node"+s.allowedHint())
			return
		}
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "tunn: "+err.Error())
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		c.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(c, ch)
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		close(done)
	}()
	_, _ = io.Copy(ch, c)
	_ = ch.CloseWrite()
	<-done
	_ = ch.Close()
	_ = c.Close()
}

func (s *innerServer) allowedHint() string {
	if s.apps == nil {
		return ""
	}
	var ports []string
	for _, a := range s.apps.Apps() {
		ports = append(ports, fmt.Sprintf("%s:%d", a.ID, a.Port))
	}
	if len(ports) == 0 {
		return " (none found)"
	}
	return " (allowed: " + strings.Join(ports, ", ") + ")"
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// loadOrCreateHostKey keeps a persistent ed25519 host key in the cache dir so
// callers' known_hosts stay valid across reconnects.
func loadOrCreateHostKey(dir string) (ssh.Signer, error) {
	path := filepath.Join(dir, "host_ed25519")
	if b, err := os.ReadFile(path); err == nil {
		return ssh.ParsePrivateKey(b)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "tunn host key")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(priv)
}
