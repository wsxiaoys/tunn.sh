package workspace

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"tunn.sh/cmd/tunn-app/internal/muxer"
	"tunn.sh/pkg/ext"
)

const (
	initialTabEnvName   = "TUNN_INITIAL_TAB"
	keepSizeEnvName     = "TUNN_KEEP_SIZE"
	maxStdinBufferBytes = 256 * 1024
)

// stdinQueue decouples ext.FrameData writes on the stream.ReadFrame() goroutine
// from downstream PTY/proto stdin consumers. Enqueue never blocks (even if the
// downstream consumer is stalled during startup, tab switches, or bursts), so
// FrameCtrl delivery and stream EOF hangup detection can never deadlock.
type stdinQueue struct {
	mu          sync.Mutex
	cond        *sync.Cond
	buf         []byte
	head        int
	maxBytes    int
	writeClosed bool
	closed      bool
}

func newStdinQueue(maxBytes int) *stdinQueue {
	if maxBytes <= 0 {
		maxBytes = maxStdinBufferBytes
	}
	q := &stdinQueue{maxBytes: maxBytes}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *stdinQueue) Enqueue(p []byte) {
	if len(p) == 0 {
		return
	}
	q.mu.Lock()
	if q.closed || q.writeClosed {
		q.mu.Unlock()
		return
	}
	queued := len(q.buf) - q.head
	avail := q.maxBytes - queued
	if avail <= 0 {
		q.mu.Unlock()
		return
	}
	if len(p) > avail {
		p = p[:avail]
	}
	if q.head > 0 && len(q.buf)+len(p) > cap(q.buf) {
		copy(q.buf, q.buf[q.head:])
		q.buf = q.buf[:queued]
		q.head = 0
	}
	q.buf = append(q.buf, p...)
	q.cond.Signal()
	q.mu.Unlock()
}

func (q *stdinQueue) Read(dst []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.buf)-q.head == 0 && !q.closed && !q.writeClosed {
		q.cond.Wait()
	}
	if q.closed {
		return 0, io.EOF
	}
	avail := len(q.buf) - q.head
	if avail == 0 {
		return 0, io.EOF
	}
	n := copy(dst, q.buf[q.head:])
	q.head += n
	if q.head == len(q.buf) {
		q.head = 0
		if cap(q.buf) > 16*1024 {
			q.buf = nil
		} else {
			q.buf = q.buf[:0]
		}
	}
	return n, nil
}

func (q *stdinQueue) CloseWrite() {
	q.mu.Lock()
	if !q.writeClosed {
		q.writeClosed = true
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

func (q *stdinQueue) Close() error {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.buf = nil
		q.head = 0
		q.cond.Broadcast()
	}
	q.mu.Unlock()
	return nil
}

type ptyGeometry struct {
	Term       string
	Cols, Rows uint32
	Width, H   uint32
}

type streamDataWriter struct {
	stream *ext.ShellStream
}

func (w streamDataWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.stream.WriteData(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// shellSession runs one interactive muxer /_shell session over an upgraded
// ext.ShellStream.
type shellSession struct {
	srv    *Server
	shell  string
	req    ext.ShellRequest
	stream *ext.ShellStream
	inR    *stdinQueue
	out    io.Writer

	mu     sync.Mutex
	pty    ptyGeometry
	cmd    *exec.Cmd
	ptmx   ptyHandle
	done   chan struct{}
	exited bool

	focusMu     sync.Mutex
	proto       muxer.ProtoStream
	protoSwitch chan string
	protoCancel context.CancelFunc
	protoDone   bool
	protoReady  bool
	focused     bool

	inputCond *sync.Cond

	attachSwitch   chan string
	attachRetarget muxer.AttachRetargeter
	attachIn       io.WriteCloser
	attachCmd      string

	closing     int
	closingDone chan struct{}

	hangingUp bool
	ctx       context.Context
	cancel    context.CancelFunc

	ptmxMu sync.RWMutex

	selectedUnit string
	keepSize     bool
	sizeGen      uint64

	ctrlMu            sync.Mutex
	ctrlCond          *sync.Cond
	ctrlQueue         []ctrlTask
	ctrlWorkerStarted bool
	ctrlClosed        bool
	ctrlWorkerDone    chan struct{}
}

func parseKeepSize(v string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true":
		return true, true
	case "0", "false", "":
		return false, true
	default:
		return false, false
	}
}

func validInitialTab(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if len(v) == 0 || len(v) > 256 {
		return "", false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return "", false
		}
	}
	return v, true
}

func cellPixelSize(cols, rows, width, height uint32) (uint16, uint16) {
	if cols == 0 || rows == 0 || width == 0 || height == 0 {
		return 0, 0
	}
	cw := width / cols
	ch := height / rows
	if cw == 0 || ch == 0 || cw > 0xffff || ch > 0xffff {
		return 0, 0
	}
	return uint16(cw), uint16(ch)
}

// HandleShell implements ext.ShellHandler for POST /_shell.
// If no active muxer applies (or on Windows for Unix-only PTY muxers), it
// returns without calling accept() so pkg/ext responds 204 No Content and tunn
// falls back to its local bare PTY / ConPTY.
func (s *Server) HandleShell(ctx context.Context, req ext.ShellRequest, accept func() (*ext.ShellStream, error)) {
	shell := s.shell()
	initialTab := ""
	keepSize := false
	if req.TunnEnv != nil {
		if raw, ok := req.TunnEnv[initialTabEnvName]; ok {
			if tab, valid := validInitialTab(raw); valid {
				initialTab = tab
			}
		}
		if raw, ok := req.TunnEnv[keepSizeEnvName]; ok {
			if ks, valid := parseKeepSize(raw); valid {
				keepSize = ks
			}
		}
	}

	probeCtx, probeCancel := context.WithTimeout(ctx, stateTimeout)
	src, usePTY := s.resolveShellMode(probeCtx, shell, initialTab)
	probeCancel()
	if src == nil && !usePTY {
		// Decline with 204 No Content -> tunn runs bare PTY/ConPTY.
		return
	}

	stream, err := accept()
	if err != nil {
		return
	}

	sessCtx, sessCancel := context.WithCancel(ctx)
	inQ := newStdinQueue(maxStdinBufferBytes)
	sess := &shellSession{
		srv:    s,
		shell:  shell,
		req:    req,
		stream: stream,
		inR:    inQ,
		out:    streamDataWriter{stream: stream},
		pty: ptyGeometry{
			Term:  req.Term,
			Cols:  req.Cols,
			Rows:  req.Rows,
			Width: req.Width,
			H:     req.Height,
		},
		done:         make(chan struct{}),
		ctx:          sessCtx,
		cancel:       sessCancel,
		selectedUnit: initialTab,
		keepSize:     keepSize,
	}

	s.registerSession(sess)
	defer s.unregisterSession(sess)

	// Start frame reader goroutine: routes 0x00 DATA -> bounded non-blocking inQ
	// and 0x01 CTRL -> ctrl handlers so FrameCtrl and EOF detection never stall.
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer inQ.CloseWrite()
		for {
			ft, payload, rerr := stream.ReadFrame()
			if rerr != nil {
				sess.hangup()
				return
			}
			switch ft {
			case ext.FrameData:
				if len(payload) > 0 {
					inQ.Enqueue(payload)
				}
			case ext.FrameCtrl:
				ctrl, derr := ext.DecodeCtrl(payload)
				if derr != nil {
					continue
				}
				if ctrl.Op == ext.ShellCtrlOpReq {
					sess.handleCtrlReq(ctrl)
				}
			}
		}
	}()

	stopCtxCancel := context.AfterFunc(ctx, func() {
		sess.hangup()
		_ = stream.Close()
	})
	defer stopCtxCancel()

	if src != nil {
		sess.runProtoEnsure(src)
	} else {
		sess.runShellAttach()
	}

	sess.stopCtrlWorker()
	_ = inQ.Close()
	_ = stream.Close()
	<-readerDone
	sessCancel()
}

// resolveShellMode decides whether HandleShell accepts via in-process
// ProtoSource (hc/rex, works on Unix and Windows) or via Unix PTY (tmux,
// zellij, herdr, tuios). Returns (nil, false) when no active muxer applies.
func (s *Server) resolveShellMode(ctx context.Context, shell, initialTab string) (muxer.ProtoSource, bool) {
	q := muxer.Query{Shell: shell, Unit: initialTab}
	if shell != "" {
		if p := s.resolveMuxerProvider(ctx, q); p != nil && p.Muxer != nil {
			if ps, ok := p.Muxer.(muxer.ProtoSource); ok {
				return ps, false
			}
			if ptySupported {
				return nil, true
			}
			return nil, false
		}
		return nil, false
	}
	// No configured shell: only accept when hosted inside a ProtoSource muxer
	// (e.g. HC_SOCKET / REX_SERVER) with an explicit initial tab request.
	if initialTab != "" {
		if p := s.resolveMuxerProvider(ctx, q); p != nil && p.Muxer != nil {
			if ps, ok := p.Muxer.(muxer.ProtoSource); ok {
				return ps, false
			}
		}
	}
	return nil, false
}

func (s *shellSession) sessionCtxLocked() context.Context {
	if s.ctx == nil {
		s.ctx, s.cancel = context.WithCancel(context.Background())
	}
	return s.ctx
}

func (s *shellSession) boundedCtx(d time.Duration) (context.Context, context.CancelFunc) {
	s.mu.Lock()
	base := s.sessionCtxLocked()
	s.mu.Unlock()
	return context.WithTimeout(base, d)
}

func (s *shellSession) inputCondLocked() *sync.Cond {
	if s.inputCond == nil {
		s.inputCond = sync.NewCond(&s.mu)
	}
	return s.inputCond
}

func (s *shellSession) broadcastInputLocked() {
	if s.inputCond != nil {
		s.inputCond.Broadcast()
	}
}

func (s *shellSession) hangup() {
	s.mu.Lock()
	if s.hangingUp {
		s.mu.Unlock()
		return
	}
	s.hangingUp = true
	cancel := s.cancel
	protoCancel := s.protoCancel
	ps := s.proto
	s.proto = nil
	s.protoReady = false
	s.broadcastInputLocked()
	hangupChild := s.prepareChildHangupLocked()
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if protoCancel != nil {
		protoCancel()
	}
	if ps != nil {
		_ = ps.Close()
	}
	if hangupChild != nil {
		hangupChild()
	}
	if s.inR != nil {
		_ = s.inR.Close()
	}
}

func (s *shellSession) finish(err error) {
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
			if code < 0 {
				code = 1
			}
		} else {
			code = 1
		}
	}
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return
	}
	s.exited = true
	s.mu.Unlock()

	_ = s.stream.WriteCtrl(ext.ShellCtrl{
		Op:   ext.ShellCtrlOpExit,
		Code: code,
	})
	_ = s.stream.Close()
}

func (s *shellSession) sendReply(id uint64, wantReply, ok bool) {
	if !wantReply {
		return
	}
	_ = s.stream.WriteCtrl(ext.ShellCtrl{
		Op: ext.ShellCtrlOpReply,
		ID: id,
		OK: ok,
	})
}

func (s *shellSession) handleCtrlReq(ctrl ext.ShellCtrl) {
	var raw []byte
	if ctrl.PayloadB64 != "" {
		var err error
		raw, err = base64.StdEncoding.DecodeString(ctrl.PayloadB64)
		if err != nil {
			s.sendReply(ctrl.ID, ctrl.WantReply, false)
			return
		}
	}

	switch ctrl.Type {
	case "window-change":
		cols, rows, width, height, ok := decodeWindowChange(raw)
		if ok {
			s.resizePixels(cols, rows, width, height)
		}
		s.sendReply(ctrl.ID, ctrl.WantReply, ok)
	case "signal":
		name, ok := decodeSSHString(raw)
		if ok && name != "" {
			s.signal(name)
		}
		s.sendReply(ctrl.ID, ctrl.WantReply, ok)
	case "select@tunn.sh":
		unit, ok := decodeSSHString(raw)
		if !ok || strings.TrimSpace(unit) == "" {
			s.sendReply(ctrl.ID, ctrl.WantReply, false)
			return
		}
		s.enqueueCtrl(ctrlTask{
			id:        ctrl.ID,
			wantReply: ctrl.WantReply,
			kind:      "select",
			unit:      unit,
		})
	case "focus@tunn.sh":
		s.enqueueCtrl(ctrlTask{
			id:        ctrl.ID,
			wantReply: ctrl.WantReply,
			kind:      "focus",
		})
	case "blur@tunn.sh":
		s.enqueueCtrl(ctrlTask{
			id:        ctrl.ID,
			wantReply: ctrl.WantReply,
			kind:      "blur",
		})
	case "release-size@tunn.sh":
		s.mu.Lock()
		s.keepSize = true
		s.sizeGen++
		gen := s.sizeGen
		s.mu.Unlock()
		s.enqueueCtrl(ctrlTask{
			id:        ctrl.ID,
			wantReply: ctrl.WantReply,
			kind:      "release-size",
			sizeGen:   gen,
		})
	default:
		s.sendReply(ctrl.ID, ctrl.WantReply, false)
	}
}

func (s *shellSession) resizePixels(cols, rows, width, height uint32) {
	if cols == 0 || rows == 0 {
		return
	}
	s.ptmxMu.RLock()
	s.mu.Lock()
	s.keepSize = false
	s.sizeGen++
	s.pty.Cols, s.pty.Rows = cols, rows
	s.pty.Width, s.pty.H = width, height
	ptmx := s.ptmx
	ps := s.proto
	s.mu.Unlock()
	if ptmx != nil {
		resizePty(ptmx, cols, rows, width, height)
	}
	s.ptmxMu.RUnlock()
	if ps != nil {
		cellW, cellH := cellPixelSize(cols, rows, width, height)
		if pr, ok := ps.(muxer.ProtoPixelResizer); ok && cellW > 0 && cellH > 0 {
			_ = pr.ResizePixels(uint16(cols), uint16(rows), cellW, cellH)
		} else {
			_ = ps.Resize(uint16(cols), uint16(rows))
		}
	}
}
