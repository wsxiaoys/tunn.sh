package node

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

// innerServer is the embedded SSH server terminating callers' end-to-end
// encrypted sessions. Only keys pushed by tunn.sh for this node's role may
// authenticate (agents and admins on boxes; admins on the agent).
type innerServer struct {
	hostKey ssh.Signer
	mux     muxSpec

	role atomic.Value // string
	mu   sync.RWMutex
	keys map[string]bool // ssh wire-format public keys

	cfg *ssh.ServerConfig
}

func newInnerServer(hostKey ssh.Signer, mux muxSpec) *innerServer {
	s := &innerServer{hostKey: hostKey, mux: mux, keys: map[string]bool{}}
	s.role.Store("")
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

func (s *innerServer) Role() string     { return s.role.Load().(string) }
func (s *innerServer) setRole(r string) { s.role.Store(r) }
func (s *innerServer) isAgent() bool    { return s.Role() == proto.RoleAgent }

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
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.Prohibited, "tunn: only session channels are supported")
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go newSession(s, ch).serve(creqs)
	}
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
