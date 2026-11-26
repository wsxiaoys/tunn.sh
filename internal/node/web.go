package node

import (
	"encoding/json"
	"errors"
	"io"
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

	// The first frame opens a terminal or a file session.
	typ, p, err := nc.ReadFrame()
	if err != nil {
		return
	}
	switch typ {
	case webproto.FrameOpen:
		size, err := webproto.DecodeSize(p)
		if err != nil {
			return
		}
		_ = c.SetDeadline(time.Time{})
		w.run(size)
	case webproto.FrameSFTP:
		_ = c.SetDeadline(time.Time{})
		_ = serveSFTP(&frameStream{nc: nc})
	case webproto.FrameExec:
		_ = c.SetDeadline(time.Time{})
		w.exec(string(p))
	case webproto.FrameExecMux:
		_ = c.SetDeadline(time.Time{})
		w.execMux()
	}
}

// frameStream is the byte stream of a web file session: FrameData both
// ways (pings answered on the way). serveWeb closes the connection itself.
type frameStream struct {
	nc  *webnoise.Conn
	buf []byte
}

func (f *frameStream) Read(p []byte) (int, error) {
	for len(f.buf) == 0 {
		typ, b, err := f.nc.ReadFrame()
		if err != nil {
			return 0, io.EOF // the browser went away
		}
		switch typ {
		case webproto.FrameData:
			f.buf = b
		case webproto.FramePing:
			_ = f.nc.WriteFrame(webproto.FramePong, nil)
		}
	}
	n := copy(p, f.buf)
	f.buf = f.buf[n:]
	return n, nil
}

func (f *frameStream) Write(p []byte) (int, error) {
	for i := 0; i < len(p); i += webproto.MaxData {
		if err := f.nc.WriteFrame(webproto.FrameData, p[i:min(i+webproto.MaxData, len(p))]); err != nil {
			return i, err
		}
	}
	return len(p), nil
}

func (f *frameStream) Close() error { return nil }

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

	// Browser → PTY.
	go func() {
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
			case webproto.FrameCwd:
				go func() {
					pid := 0
					if cmd.Process != nil {
						pid = cmd.Process.Pid
					}
					t := term{ptmx: ptmx, pid: pid, shell: w.srv.shell}
					_ = w.nc.WriteFrame(webproto.FrameCwd, []byte(termCwd(t)))
				}()
			case webproto.FrameStats:
				go func() {
					b, err := json.Marshal(stats())
					if err == nil {
						_ = w.nc.WriteFrame(webproto.FrameStats, b)
					}
				}()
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

// exec runs one command for the browser, as `ssh -J tunn.sh <node> <command>`
// would: no PTY, stdout and stderr in FrameData, the exit code in FrameExit. A
// command that cannot start closes the stream with FrameError.
func (w *webSession) exec(cmdline string) {
	cmd, pr, pw, err := startExec(cmdline)
	if err != nil {
		_ = w.nc.WriteFrame(webproto.FrameError, []byte("tunn: "+err.Error()))
		return
	}
	defer pr.Close()
	w.mu.Lock()
	w.cmd = cmd
	w.mu.Unlock()
	waited := make(chan error, 1)
	go func() {
		waited <- cmd.Wait()
		pw.Close() // the reader reaches EOF when the command's output ends
	}()
	buf := make([]byte, webproto.MaxData)
	for {
		n, rerr := pr.Read(buf)
		if n > 0 {
			if werr := w.nc.WriteFrame(webproto.FrameData, buf[:n]); werr != nil {
				return
			}
		}
		if rerr != nil {
			break
		}
	}
	err = <-waited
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

// execMux runs many commands over one stream, each named by a u32 id, so the
// browser reads git (or anything else) without a Noise handshake per command.
// Commands run concurrently; their FrameExecData interleave and are told apart
// by id. Closing the stream kills whatever is still running.
func (w *webSession) execMux() {
	var mu sync.Mutex
	jobs := map[uint32]*exec.Cmd{}
	defer func() {
		mu.Lock()
		for _, cmd := range jobs {
			killProcessGroup(cmd)
		}
		mu.Unlock()
	}()

	for {
		typ, p, err := w.nc.ReadFrame()
		if err != nil {
			return
		}
		switch typ {
		case webproto.FramePing:
			_ = w.nc.WriteFrame(webproto.FramePong, nil)
		case webproto.FrameExecCancel:
			id, err := webproto.DecodeExecID(p)
			if err != nil {
				continue
			}
			mu.Lock()
			cmd := jobs[id]
			mu.Unlock()
			killProcessGroup(cmd)
		case webproto.FrameExecRun:
			id, cmdline, err := webproto.DecodeExecRun(p)
			if err != nil {
				continue
			}
			cmd, pr, pw, err := startExec(cmdline)
			if err != nil {
				_ = w.nc.WriteFrame(webproto.FrameExecData, webproto.EncodeExecData(id, []byte("tunn: "+err.Error())))
				_ = w.nc.WriteFrame(webproto.FrameExecExit, webproto.EncodeExecExit(id, 127))
				continue
			}
			mu.Lock()
			jobs[id] = cmd
			mu.Unlock()
			go func(id uint32, cmd *exec.Cmd, pr, pw *os.File) {
				defer pr.Close()
				waited := make(chan error, 1)
				go func() {
					waited <- cmd.Wait()
					pw.Close()
				}()
				buf := make([]byte, webproto.MaxData)
				for {
					n, rerr := pr.Read(buf)
					if n > 0 {
						if werr := w.nc.WriteFrame(webproto.FrameExecData, webproto.EncodeExecData(id, buf[:n])); werr != nil {
							break
						}
					}
					if rerr != nil {
						break
					}
				}
				err := <-waited
				code := 0
				if err != nil {
					var ee *exec.ExitError
					if errors.As(err, &ee) {
						code = ee.ExitCode()
					} else {
						code = 127
					}
				}
				_ = w.nc.WriteFrame(webproto.FrameExecExit, webproto.EncodeExecExit(id, code))
				mu.Lock()
				delete(jobs, id)
				mu.Unlock()
			}(id, cmd, pr, pw)
		}
	}
}

// startExec starts one browser command with one pipe for stdout and stderr.
func startExec(cmdline string) (*exec.Cmd, *os.File, *os.File, error) {
	cmd := shellCommand(cmdline)
	cmd.Env = buildEnv(nil, nil)
	// Its own process group, so a cancel or a dropped stream can take down the
	// command and anything it spawned (`kill(-pid)`).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, err
	}
	// One pipe for both: the two readers cannot race the one writer.
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		return nil, nil, nil, err
	}
	return cmd, pr, pw, nil
}

// killProcessGroup takes down a command and anything it spawned.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
