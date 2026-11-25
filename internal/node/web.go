package node

import (
	"errors"

	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"

	"tunn.sh/internal/webnoise"
	"tunn.sh/internal/webproto"
)

// webSession is one web terminal (PLAN-M4 §6): a Noise IK session from a
// paired browser, ending in a PTY running the same thing a plain
// `ssh -J tunn.sh <node>` login gets.
type webSession struct {
	srv  *innerServer
	c    net.Conn
	nc   *webnoise.Conn
	peer [32]byte

	once sync.Once
	mu   sync.Mutex
	cmd  *exec.Cmd
}

// close ends the session: hangs up the shell and closes the stream.
func (w *webSession) close() {
	w.once.Do(func() {
		w.mu.Lock()
		cmd := w.cmd
		w.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP)
		}
		_ = w.c.Close()
	})
}

// serveWeb runs one web terminal on a relayed stream. Only keys tunn.sh
// pushed for this node (paired browsers, admins) complete the handshake;
// tunn.sh itself only ever sees ciphertext.
func (s *innerServer) serveWeb(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	nc, err := webnoise.Accept(c, s.noise, func(peer []byte) bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return len(peer) == 32 && s.xkeys[[32]byte(peer)]
	})
	if err != nil {
		return
	}
	w := &webSession{srv: s, c: c, nc: nc, peer: [32]byte(nc.Peer())}
	s.mu.Lock()
	if !s.xkeys[w.peer] { // revoked during the handshake
		s.mu.Unlock()
		return
	}
	s.webs[w] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.webs, w)
		s.mu.Unlock()
		w.close()
	}()

	// The first frame opens the terminal.
	typ, p, err := nc.ReadFrame()
	if err != nil || typ != webproto.FrameOpen {
		return
	}
	size, err := webproto.DecodeSize(p)
	if err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	w.run(size)
}

func (w *webSession) run(size webproto.Size) {
	cmd := loginShell()
	if w.srv.shell != "" {
		cmd = customShell(w.srv.shell)
	}
	cmd.Env = append(buildEnv(nil, &ptyRequest{Term: "xterm-256color"}), "COLORTERM=truecolor")
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: size.Cols, Rows: size.Rows})
	if err != nil {
		_ = w.nc.WriteFrame(webproto.FrameError, []byte("tunn: "+err.Error()))
		return
	}
	defer ptmx.Close()
	w.mu.Lock()
	w.cmd = cmd
	w.mu.Unlock()

	// PTY → browser.
	out := make(chan struct{})
	go func() {
		defer close(out)
		buf := make([]byte, webproto.MaxData)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				if werr := w.nc.WriteFrame(webproto.FrameData, buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// Browser → PTY (and files to save).
	files := newUploads()
	go func() {
		defer files.close()
		for {
			typ, p, err := w.nc.ReadFrame()
			if err != nil {
				w.close() // browser gone: hang up like a closing terminal
				return
			}
			switch typ {
			case webproto.FrameData:
				if _, err := ptmx.Write(p); err != nil {
					return
				}
			case webproto.FrameResize:
				if sz, err := webproto.DecodeSize(p); err == nil {
					_ = pty.Setsize(ptmx, &pty.Winsize{Cols: sz.Cols, Rows: sz.Rows})
				}
			case webproto.FramePing:
				_ = w.nc.WriteFrame(webproto.FramePong, nil)
			case webproto.FrameFileStart, webproto.FrameFileData, webproto.FrameFileEnd:
				if rt, rp := files.handle(typ, p); rt != 0 {
					_ = w.nc.WriteFrame(rt, rp)
				}
			}
		}
	}()

	err = cmd.Wait()
	select { // drain what the process wrote before exiting
	case <-out:
	case <-time.After(300 * time.Millisecond):
	}
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = 127
		}
	}
	_ = w.nc.WriteFrame(webproto.FrameExit, webproto.EncodeExit(code))
}
