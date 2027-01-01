package node

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/winacl"
)

// startAgent sets up `ssh -A` forwarding: a private 0700 temp dir holding a
// 0600 Unix socket the session's commands dial through SSH_AUTH_SOCK. It
// returns false (without touching the filesystem) if this session already has
// one, so a repeated auth-agent-req is rejected rather than leaking a second
// socket.
func (s *session) startAgent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agentLn != nil {
		return false
	}
	dir, err := os.MkdirTemp("", "tunn-agent-*")
	if err != nil {
		return false
	}
	// MkdirTemp honours umask; enforce 0700 so only the login user can reach
	// the socket, whatever the daemon's umask.
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return false
	}
	if err := winacl.RestrictDirToOwner(dir); err != nil && !errors.Is(err, winacl.ErrACLUnsupported) {
		_ = os.RemoveAll(dir)
		return false
	}
	sock := filepath.Join(dir, "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		_ = os.RemoveAll(dir)
		return false
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		_ = os.RemoveAll(dir)
		return false
	}
	if err := winacl.RestrictFileToOwner(sock); err != nil && !errors.Is(err, winacl.ErrACLUnsupported) {
		_ = ln.Close()
		_ = os.RemoveAll(dir)
		return false
	}
	s.agentDir, s.agentSock, s.agentLn = dir, sock, ln
	return true
}

// serveAgent splices every connection the session's commands open on the
// forwarded socket back to the caller's SSH agent, until the listener closes
// (session end).
func (s *session) serveAgent() {
	s.mu.Lock()
	ln := s.agentLn
	s.mu.Unlock()
	if ln == nil {
		return
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go s.spliceAgent(c)
	}
}

// spliceAgent opens an auth-agent@openssh.com reverse channel to the caller
// and copies bytes both ways between it and the local Unix connection. A
// failed open (the client refuses or the connection is gone) closes the local
// connection; serveAgent keeps accepting.
func (s *session) spliceAgent(c net.Conn) {
	defer c.Close()
	s.mu.Lock()
	sc := s.sc
	s.mu.Unlock()
	if sc == nil {
		return
	}
	ch, reqs, err := sc.OpenChannel("auth-agent@openssh.com", nil)
	if err != nil {
		return
	}
	defer ch.Close()
	go ssh.DiscardRequests(reqs)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(ch, c)
		_ = ch.CloseWrite() // EOF to the agent without closing the read side
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(c, ch)
		if cw, ok := c.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	wg.Wait()
}

// closeAgent tears down the forwarded-agent socket and its temp dir exactly
// once, for whichever of serve or run ends first.
func (s *session) closeAgent() {
	s.agentOnce.Do(func() {
		s.mu.Lock()
		ln, dir := s.agentLn, s.agentDir
		s.agentLn, s.agentDir, s.agentSock = nil, "", ""
		s.mu.Unlock()
		if ln != nil {
			_ = ln.Close()
		}
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	})
}
