package node

import (
	"encoding/binary"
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
	"github.com/hashicorp/yamux"

	"tunn.sh/internal/webnoise"
	"tunn.sh/internal/webproto"
)

// frameConn is the frame transport one logical web stream reads and writes:
// the Noise session directly (a page from before the nested mux), or one
// yamux stream inside a FrameMux session. The frame protocol is identical
// either way, so run/exec/execMux/serveSFTP don't know the difference.
type frameConn interface {
	ReadFrame() (typ byte, payload []byte, err error)
	WriteFrame(typ byte, payload []byte) error
}

// webSession is one web terminal (PLAN-M4 §6): a Noise IK session from a
// paired browser, ending in a PTY running the same thing a plain
// `ssh -J tunn.sh <node>` login gets. A session carries either one logical
// stream (the direct protocol) or a nested yamux session of many.
type webSession struct {
	srv  *innerServer
	c    net.Conn
	peer [32]byte

	once sync.Once
}

// close ends the session: hangs up whatever it is running and closes the
// stream. Per-stream processes are ended by their own webStream.close.
func (w *webSession) close() {
	w.once.Do(func() { _ = w.c.Close() })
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
	w := &webSession{srv: s, c: c, peer: [32]byte(nc.Peer())}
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

	// The first frame opens a terminal, a file session, an exec, or a mux.
	typ, p, err := nc.ReadFrame()
	if err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	if typ == webproto.FrameMux {
		w.serveMux(nc)
		return
	}
	ws := &webStream{srv: s, fc: nc, end: func() { _ = c.Close() }}
	ws.serve(typ, p)
}

// serveMux runs a nested yamux session over the web Noise stream: every
// accepted yamux stream is one logical web stream, dispatched by its first
// frame exactly as the direct session is. The relay is untouched: this all
// rides inside the one Noise substream.
func (w *webSession) serveMux(nc *webnoise.Conn) {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = false // the browser drives yamux pings
	sess, err := yamux.Server(&frameStream{fc: nc}, cfg)
	if err != nil {
		return
	}
	defer sess.Close()
	for {
		st, err := sess.Accept()
		if err != nil {
			return
		}
		go w.serveMuxStream(st)
	}
}

// serveMuxStream runs one logical web stream carried by a yamux stream.
func (w *webSession) serveMuxStream(st net.Conn) {
	defer st.Close()
	fc := &streamFrames{rw: st}
	typ, p, err := fc.ReadFrame()
	if err != nil {
		return
	}
	ws := &webStream{srv: w.srv, fc: fc, end: func() { _ = st.Close() }}
	ws.serve(typ, p)
}

// webStream is one logical web stream: a terminal, a file session, an exec,
// or a shared exec mux. It reads and writes frames on fc and owns whatever
// process it started, so a stream that ends (a reset yamux stream, a closed
// direct session) takes down only its own process group.
type webStream struct {
	srv  *innerServer
	fc   frameConn
	end  func() // ends just this stream's transport
	once sync.Once
	mu   sync.Mutex
	cmd  *exec.Cmd
}

// serve dispatches the first frame: the same first-frame switch as before,
// now shared by the direct session and each yamux stream.
func (w *webStream) serve(typ byte, p []byte) {
	switch typ {
	case webproto.FrameOpen:
		size, err := webproto.DecodeSize(p)
		if err != nil {
			return
		}
		w.run(size)
	case webproto.FrameSFTP:
		_ = serveSFTP(&frameStream{fc: w.fc})
	case webproto.FrameExec:
		w.exec(string(p))
	case webproto.FrameExecMux:
		w.execMux()
	}
}

// close ends this stream: hangs up its shell and closes its transport.
func (w *webStream) close() {
	w.once.Do(func() {
		w.mu.Lock()
		cmd := w.cmd
		w.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP)
		}
		if w.end != nil {
			w.end()
		}
	})
}

// frameStream is the byte stream of a web file session: FrameData both ways
// (pings answered on the way). It also carries a nested yamux session's raw
// bytes on the way in from the Noise session. serveWeb closes the connection
// itself.
type frameStream struct {
	fc  frameConn
	buf []byte
}

func (f *frameStream) Read(p []byte) (int, error) {
	for len(f.buf) == 0 {
		typ, b, err := f.fc.ReadFrame()
		if err != nil {
			return 0, io.EOF // the browser went away
		}
		switch typ {
		case webproto.FrameData:
			f.buf = b
		case webproto.FramePing:
			_ = f.fc.WriteFrame(webproto.FramePong, nil)
		}
	}
	n := copy(p, f.buf)
	f.buf = f.buf[n:]
	return n, nil
}

func (f *frameStream) Write(p []byte) (int, error) {
	for i := 0; i < len(p); i += webproto.MaxData {
		if err := f.fc.WriteFrame(webproto.FrameData, p[i:min(i+webproto.MaxData, len(p))]); err != nil {
			return i, err
		}
	}
	return len(p), nil
}

func (f *frameStream) Close() error { return nil }

// streamFrames frames webproto frames on a raw byte stream (one yamux stream):
// a 2-byte big-endian length, the type byte, then the payload — the same
// shape as the Noise wire, without encryption. Writes are serialized, so many
// commands on one exec mux can answer at once.
type streamFrames struct {
	rw  io.ReadWriter
	wmu sync.Mutex
}

func (s *streamFrames) ReadFrame() (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(s.rw, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint16(hdr[:]))
	if n < 1 {
		return 0, nil, errors.New("webproto: empty frame")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(s.rw, b); err != nil {
		return 0, nil, err
	}
	return b[0], b[1:], nil
}

func (s *streamFrames) WriteFrame(typ byte, payload []byte) error {
	if 1+len(payload) > webproto.MaxNoiseMsg {
		return errors.New("webproto: frame too large")
	}
	buf := make([]byte, 3+len(payload))
	binary.BigEndian.PutUint16(buf, uint16(1+len(payload)))
	buf[2] = typ
	copy(buf[3:], payload)
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, err := s.rw.Write(buf)
	return err
}

func (w *webStream) run(size webproto.Size) {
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
		_ = w.fc.WriteFrame(webproto.FrameError, []byte("tunn: "+err.Error()))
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
				if werr := w.fc.WriteFrame(webproto.FrameData, buf[:n]); werr != nil {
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
			typ, p, err := w.fc.ReadFrame()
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
				_ = w.fc.WriteFrame(webproto.FramePong, nil)
			case webproto.FrameCwd:
				go func() {
					pid := 0
					if cmd.Process != nil {
						pid = cmd.Process.Pid
					}
					t := term{ptmx: ptmx, pid: pid, shell: w.srv.shell}
					_ = w.fc.WriteFrame(webproto.FrameCwd, []byte(termCwd(t)))
				}()
			case webproto.FrameStats:
				go func() {
					b, err := json.Marshal(stats())
					if err == nil {
						_ = w.fc.WriteFrame(webproto.FrameStats, b)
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
	_ = w.fc.WriteFrame(webproto.FrameExit, webproto.EncodeExit(code))
}

// exec runs one command for the browser, as `ssh -J tunn.sh <node> <command>`
// would: no PTY, stdout and stderr in FrameData, the exit code in FrameExit. A
// command that cannot start closes the stream with FrameError.
func (w *webStream) exec(cmdline string) {
	cmd, pr, pw, err := startExec(cmdline)
	if err != nil {
		_ = w.fc.WriteFrame(webproto.FrameError, []byte("tunn: "+err.Error()))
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
			if werr := w.fc.WriteFrame(webproto.FrameData, buf[:n]); werr != nil {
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
	_ = w.fc.WriteFrame(webproto.FrameExit, webproto.EncodeExit(code))
}

// execMux runs many commands over one stream, each named by a u32 id, so the
// browser reads git (or anything else) without a Noise handshake per command.
// Commands run concurrently; their FrameExecData interleave and are told apart
// by id. Closing the stream kills whatever is still running.
func (w *webStream) execMux() {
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
		typ, p, err := w.fc.ReadFrame()
		if err != nil {
			return
		}
		switch typ {
		case webproto.FramePing:
			_ = w.fc.WriteFrame(webproto.FramePong, nil)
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
				_ = w.fc.WriteFrame(webproto.FrameExecData, webproto.EncodeExecData(id, []byte("tunn: "+err.Error())))
				_ = w.fc.WriteFrame(webproto.FrameExecExit, webproto.EncodeExecExit(id, 127))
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
						if werr := w.fc.WriteFrame(webproto.FrameExecData, webproto.EncodeExecData(id, buf[:n])); werr != nil {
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
				_ = w.fc.WriteFrame(webproto.FrameExecExit, webproto.EncodeExecExit(id, code))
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
