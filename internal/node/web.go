package node

import (
	"context"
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
// the Noise session (as the yamux transport) or one yamux stream inside it.
// The frame protocol is identical either way, so run/exec/execMux/serveSFTP
// don't know the difference. The codec itself lives in webproto, shared with
// the client half.
type frameConn = webproto.FrameConn

// webSession is one web terminal: a Noise IK session from a
// paired browser, ending in a PTY running the same thing a plain
// `ssh tunn.sh+<node>` login gets. The session carries a nested yamux
// session of many logical streams.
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

// endWeb deregisters a finished web terminal and, if it was the last session,
// installs a deferred upgrade armed while the node was busy. It is the web
// counterpart of untrackConn: the node's idle transition must trigger the
// pending upgrade however the last session happened to end.
func (s *innerServer) endWeb(w *webSession) {
	s.mu.Lock()
	delete(s.webs, w)
	s.mu.Unlock()
	w.close()
	s.upgradeIfIdle()
}

// serveWeb runs one web terminal on a relayed stream. Only keys tunn.sh
// pushed for this node (devices) complete the handshake;
// tunn.sh itself only ever sees ciphertext.
func (s *innerServer) serveWeb(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	nc, err := webnoise.Accept(c, s.noise, func(peer []byte) bool {
		s.mu.RLock()
		ok := len(peer) == 32 && s.xkeys[[32]byte(peer)]
		s.mu.RUnlock()
		if !ok {
			// Noise IK refuses an unknown initiator with no reply, and the
			// relay cannot tell: the browser only sees the stream close. Say
			// why here, so the intended close is in the node log.
			s.logf("web: refused a terminal: browser key %x is not authorized on this node", peer)
		}
		return ok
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
	// Bind the resumed session (if any) to the peer key so setKeys can revoke a
	// detached web terminal too. A legacy (non-resume) browser is skipped.
	s.bindWebResumeOwner(c, w.peer)
	defer s.endWeb(w)

	// Every browser opens a nested yamux session: the first frame must say so.
	typ, _, err := nc.ReadFrame()
	if err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	if typ != webproto.FrameMux {
		return
	}
	w.serveMux(nc)
}

// serveMux runs a nested yamux session over the web Noise stream: every
// accepted yamux stream is one logical web stream, dispatched by its first
// frame. The relay is untouched: this all rides inside the one Noise substream.
func (w *webSession) serveMux(nc *webnoise.Conn) {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = false // the browser drives yamux pings
	sess, err := yamux.Server(&webproto.ByteStream{FC: nc}, cfg)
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
	fc := &webproto.StreamFrames{RW: st}
	typ, p, err := fc.ReadFrame()
	if err != nil {
		return
	}
	ws := &webStream{srv: w.srv, peer: w.peer, fc: fc, end: func() { _ = st.Close() }}
	defer ws.close()
	ws.serve(typ, p)
}

// webStream is one logical web stream: a terminal, a file session, an exec,
// or a shared exec mux. It reads and writes frames on fc and owns whatever
// process it started, so a stream that ends (a reset yamux stream, a closed
// session) takes down only its own process group.
type webStream struct {
	srv  *innerServer
	peer [32]byte
	fc   frameConn
	end  func() // ends just this stream's transport
	once sync.Once
	mu   sync.Mutex
	cmd  *exec.Cmd
}

// serve dispatches the first frame on this stream.
func (w *webStream) serve(typ byte, p []byte) {
	switch typ {
	case webproto.FrameOpen:
		size, err := webproto.DecodeSize(p)
		if err != nil {
			return
		}
		w.run(size)
	case webproto.FrameSFTP:
		_ = serveSFTP(&webproto.ByteStream{FC: w.fc})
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

func (w *webStream) run(size webproto.Size) {
	cmd := loginShell()
	if w.srv.shell != "" {
		cmd = customShell(w.srv.shell)
	}
	cmd.Env = append(buildEnv(nil, &ptyRequest{Term: "xterm-256color"}, "", nil), "COLORTERM=truecolor")
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	ptmx, err := startPty(cmd, &pty.Winsize{Cols: size.Cols, Rows: size.Rows})
	if err != nil {
		_ = w.fc.WriteFrame(webproto.FrameError, []byte("tunn: "+err.Error()))
		return
	}
	defer ptmx.Close()
	w.mu.Lock()
	w.cmd = cmd
	w.mu.Unlock()
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	// The terminal's identity for a state query, read once: run() owns cmd
	// from here on. sniff taps the PTY output for a plain shell's OSC 7501
	// agent status, without altering the bytes sent to the browser.
	sniff := newOscSniffer()
	if w.srv != nil && w.srv.push != nil && muxerByShell(w.srv.shell) == nil {
		sniff.onChange = func(st *AgentStatus) {
			w.srv.push.observeStatus("", "", st)
		}
	}
	trm := term{ptmx: ptmx, pid: pid, shell: w.srv.shell, status: sniff}

	// PTY → browser.
	out := make(chan struct{})
	go func() {
		defer close(out)
		buf := make([]byte, webproto.MaxData)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				sniff.Write(buf[:n])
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
			case webproto.FrameState:
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
					defer cancel()
					if b, err := json.Marshal(termState(ctx, trm)); err == nil {
						_ = w.fc.WriteFrame(webproto.FrameState, b)
					}
				}()
			case webproto.FrameTabAction:
				// The action's own outcome goes to the node log; the client
				// always gets a FrameState back, so it redraws from the state
				// that actually holds after the attempt.
				go func(p []byte) {
					var act tabRequest
					if json.Unmarshal(p, &act) != nil {
						return
					}
					ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
					defer cancel()
					if err := muxerTabAction(ctx, trm, act.Action, act.ID, act.Workspace, act.Harness); err != nil {
						w.srv.logf("web: tab %s: %v", act.Action, err)
					}
					if b, err := json.Marshal(termState(ctx, trm)); err == nil {
						_ = w.fc.WriteFrame(webproto.FrameState, b)
					}
				}(p)
			case webproto.FramePush:
				if w.srv != nil && w.srv.push != nil {
					var reg webproto.PushRegister
					if json.Unmarshal(p, &reg) == nil {
						_ = w.srv.push.registerByX25519(w.peer, reg)
					}
				}
			case webproto.FrameHeartbeat:
				if w.srv != nil && w.srv.push != nil {
					var hb webproto.WatchingHeartbeat
					if json.Unmarshal(p, &hb) == nil {
						w.srv.push.heartbeatByX25519(w.peer, hb)
					}
				}
			}
		}
	}()

	err = cmd.Wait()
	untrackChild(cmd)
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

// exec runs one command for the browser, as `ssh tunn.sh+<node> <command>`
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

	// A browser that resets this stream (or just goes away) must hang the
	// command up. exec reads only the command's output, so nothing else
	// notices the stream ending; without this the process runs on with
	// nobody attached, and a later reapChildren blocks on it. Watch the
	// frames like the PTY path's browser→PTY loop does and close — killing
	// the stream's process group — when the transport ends.
	go func() {
		for {
			typ, _, err := w.fc.ReadFrame()
			if err != nil {
				w.close()
				return
			}
			if typ == webproto.FramePing {
				_ = w.fc.WriteFrame(webproto.FramePong, nil)
			}
		}
	}()

	waited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		untrackChild(cmd)
		waited <- err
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
					err := cmd.Wait()
					untrackChild(cmd)
					waited <- err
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
	cmd.Env = buildEnv(nil, nil, "", nil)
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
	trackChild(cmd)
	return cmd, pr, pw, nil
}

// killProcessGroup takes down a command and anything it spawned.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
