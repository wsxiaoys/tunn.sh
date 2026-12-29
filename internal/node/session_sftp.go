package node

import (
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// defaultSFTPDisconnectGrace bounds how long an SFTP channel may stay open
// after a resumable SSH connection loses its transport. Keeping this much
// shorter than the 15-minute SSH/PTY ResumeGraceTTL ensures aborted SFTP
// uploads release open Win32 file handles promptly while still riding out brief
// network blips.
const defaultSFTPDisconnectGrace = 30 * time.Second

var errSFTPDisconnected = errors.New("sftp: transport disconnected")

func (s *session) sftp() {
	if s.srv != nil {
		s.srv.activeSFTP.Add(1)
		defer s.srv.activeSFTP.Add(-1)
	}
	defer close(s.done)
	conn := newSFTPChannelConn(s.ch)
	defer conn.Close()

	if s.cs != nil {
		grace := defaultSFTPDisconnectGrace
		if s.srv != nil && s.srv.sftpDisconnectGrace > 0 {
			grace = s.srv.sftpDisconnectGrace
		}
		watch := newSFTPDisconnectWatch(grace, func() {
			conn.abort(errSFTPDisconnected)
		})
		s.cs.registerSFTP(watch)
		defer s.cs.unregisterSFTP(watch)
	}

	home := ""
	if s.srv != nil && s.srv.sftpHome != "" {
		home = s.srv.sftpHome
	} else if h, err := userHomeDir(); err == nil {
		home = h
	}

	// sftp closes its conn when done; sftpChannelConn.Close keeps the SSH
	// channel open until we have sent the exit status.
	if err := serveSFTPWithHome(conn, home); err != nil {
		s.exit(1)
		return
	}
	s.exit(0)
}

// serveSFTP serves one SFTP session on rw, from the home directory, until
// the client goes away. Both `sftp -J` and the web app's files come here.
func serveSFTP(rw io.ReadWriteCloser) error {
	home, _ := userHomeDir()
	return serveSFTPWithHome(rw, home)
}

func serveSFTPWithHome(rw io.ReadWriteCloser, home string) error {
	opts := []sftp.ServerOption{}
	if home != "" {
		opts = append(opts, sftp.WithServerWorkingDirectory(home))
	}
	srv, err := sftp.NewServer(wrapSFTPConn(rw, home), opts...)
	if err != nil {
		return err
	}
	if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// sftpDisconnectWatch arms a short grace timer when a resumable SSH
// connection's transport detaches, cancels it if the transport returns in time,
// and calls abort if the timer expires while still detached.
type sftpDisconnectWatch struct {
	grace time.Duration
	abort func()

	mu      sync.Mutex
	timer   *time.Timer
	gen     uint64
	stopped bool
}

func newSFTPDisconnectWatch(grace time.Duration, abort func()) *sftpDisconnectWatch {
	return &sftpDisconnectWatch{
		grace: grace,
		abort: abort,
	}
}

func (w *sftpDisconnectWatch) onTransport(up bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	if up {
		w.gen++
		if w.timer != nil {
			w.timer.Stop()
			w.timer = nil
		}
		return
	}
	if w.timer != nil {
		return
	}
	w.gen++
	gen := w.gen
	w.timer = time.AfterFunc(w.grace, func() {
		w.mu.Lock()
		if w.stopped || w.gen != gen {
			w.mu.Unlock()
			return
		}
		w.timer = nil
		w.stopped = true
		abortFn := w.abort
		w.mu.Unlock()
		abortFn()
	})
}

func (w *sftpDisconnectWatch) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	w.gen++
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

type sftpWriteReq struct {
	data []byte
	done chan error
}

// sftpChannelConn adapts an ssh.Channel for pkg/sftp.Server so abort() can
// immediately unblock both Read and Write even when a resumable transport is
// detached (x/crypto/ssh Channel.Close only sends SSH_MSG_CHANNEL_CLOSE and
// leaves Read blocked until the peer replies). Close() never closes the
// underlying ssh.Channel so session.sftp can send exit-status first.
type sftpChannelConn struct {
	ch      ssh.Channel
	pipeR   *io.PipeReader
	pipeW   *io.PipeWriter
	writeCh chan sftpWriteReq

	abortCh   chan struct{}
	abortOnce sync.Once
}

func newSFTPChannelConn(ch ssh.Channel) *sftpChannelConn {
	r, w := io.Pipe()
	c := &sftpChannelConn{
		ch:      ch,
		pipeR:   r,
		pipeW:   w,
		writeCh: make(chan sftpWriteReq),
		abortCh: make(chan struct{}),
	}
	go c.readLoop()
	go c.writeLoop()
	return c
}

func (c *sftpChannelConn) readLoop() {
	buf := make([]byte, 32*1024)
	for {
		n, err := c.ch.Read(buf)
		if n > 0 {
			if _, werr := c.pipeW.Write(buf[:n]); werr != nil {
				_ = c.pipeW.CloseWithError(werr)
				return
			}
		}
		if err != nil {
			_ = c.pipeW.CloseWithError(err)
			return
		}
	}
}

func (c *sftpChannelConn) writeLoop() {
	for {
		select {
		case <-c.abortCh:
			return
		case req := <-c.writeCh:
			_, err := c.ch.Write(req.data)
			req.done <- err
		}
	}
}

func (c *sftpChannelConn) Read(p []byte) (int, error) {
	return c.pipeR.Read(p)
}

func (c *sftpChannelConn) Write(p []byte) (int, error) {
	select {
	case <-c.abortCh:
		return 0, net.ErrClosed
	default:
	}
	cp := make([]byte, len(p))
	copy(cp, p)
	req := sftpWriteReq{data: cp, done: make(chan error, 1)}
	select {
	case <-c.abortCh:
		return 0, net.ErrClosed
	case c.writeCh <- req:
	}
	select {
	case <-c.abortCh:
		return 0, net.ErrClosed
	case err := <-req.done:
		if err != nil {
			return 0, err
		}
		return len(p), nil
	}
}

func (c *sftpChannelConn) abort(err error) {
	if err == nil {
		err = errSFTPDisconnected
	}
	c.abortOnce.Do(func() {
		close(c.abortCh)
		_ = c.pipeR.CloseWithError(err)
		_ = c.pipeW.CloseWithError(err)
	})
}

func (c *sftpChannelConn) Close() error {
	c.abortOnce.Do(func() {
		close(c.abortCh)
		_ = c.pipeR.CloseWithError(io.EOF)
		_ = c.pipeW.CloseWithError(io.EOF)
	})
	return nil
}
