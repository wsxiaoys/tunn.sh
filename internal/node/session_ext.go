package node

import (
	"encoding/base64"
	"io"
	"maps"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/pkg/ext"
)

type extShellState uint8

const (
	extShellNone extShellState = iota
	extShellPending
	extShellActive
	extShellFallback
)

const (
	maxTunnEnvVars  = 32
	maxTunnEnvKey   = 64
	maxTunnEnvVal   = 256
	maxExtBufReqs   = 64
	maxExtCtrlQueue = 256
)

func validTunnEnvKey(k string) bool {
	if !strings.HasPrefix(k, "TUNN_") || len(k) <= len("TUNN_") || len(k) > maxTunnEnvKey {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func validTunnEnvVal(v string) bool {
	if len(v) > maxTunnEnvVal {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return false
		}
	}
	return true
}

// recordTunnEnvLocked stores k=v in s.tunnEnv under s.mu, enforcing count bounds.
func (s *session) recordTunnEnvLocked(k, v string) bool {
	if s.tunnEnv == nil {
		s.tunnEnv = make(map[string]string)
	}
	if _, exists := s.tunnEnv[k]; !exists && len(s.tunnEnv) >= maxTunnEnvVars {
		return false
	}
	s.tunnEnv[k] = v
	return true
}

// handleExtShellReq intercepts window-change, signal, and *@tunn.sh requests
// when the session is pending or active on an extension /_shell stream.
// Strictly non-blocking so serve(reqs) never stalls on network I/O or replies.
func (s *session) handleExtShellReq(req *ssh.Request) bool {
	s.mu.Lock()
	switch s.extState {
	case extShellPending:
		if len(s.extBufReqs) >= maxExtBufReqs {
			s.mu.Unlock()
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return true
		}
		s.extBufReqs = append(s.extBufReqs, req)
		s.mu.Unlock()
		return true

	case extShellActive:
		if s.extCtrlStop || s.extStream == nil || !s.enqueueExtCtrlLocked(req) {
			s.mu.Unlock()
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return true
		}
		s.mu.Unlock()
		return true

	default:
		s.mu.Unlock()
		return false
	}
}

// enqueueExtCtrlLocked assigns a monotonic request ID, tracks pending WantReply
// requests asynchronously, and pushes the CTRL frame to the async writer queue.
// Returns false without mutating state when the queue or pending map is full.
// Caller must hold s.mu.
func (s *session) enqueueExtCtrlLocked(req *ssh.Request) bool {
	if len(s.extCtrlQueue) >= maxExtCtrlQueue {
		return false
	}
	if req.WantReply && len(s.extPending) >= maxExtCtrlQueue {
		return false
	}
	s.extNextID++
	id := s.extNextID
	if req.WantReply {
		if s.extPending == nil {
			s.extPending = make(map[uint64]*ssh.Request)
		}
		s.extPending[id] = req
	}
	ctrl := ext.ShellCtrl{
		Op:         ext.ShellCtrlOpReq,
		ID:         id,
		Type:       req.Type,
		PayloadB64: base64.StdEncoding.EncodeToString(req.Payload),
		WantReply:  req.WantReply,
	}
	s.extCtrlQueue = append(s.extCtrlQueue, ctrl)
	if s.extCtrlCond != nil {
		s.extCtrlCond.Signal()
	}
	return true
}

func (s *session) runExtCtrlWriter(stream *ext.ShellStream) {
	defer close(s.extCtrlDone)
	for {
		s.mu.Lock()
		for len(s.extCtrlQueue) == 0 && !s.extCtrlStop {
			s.extCtrlCond.Wait()
		}
		if s.extCtrlStop {
			s.extCtrlQueue = nil
			s.mu.Unlock()
			return
		}
		ctrl := s.extCtrlQueue[0]
		s.extCtrlQueue = s.extCtrlQueue[1:]
		if len(s.extCtrlQueue) == 0 {
			s.extCtrlQueue = nil
		}
		s.mu.Unlock()

		if err := stream.WriteCtrl(ctrl); err != nil {
			_ = stream.Close()
			return
		}
	}
}

func (s *session) buildExtShellRequest() ext.ShellRequest {
	s.mu.Lock()
	var req ext.ShellRequest
	if s.pty != nil {
		req.Term = s.pty.Term
		req.Cols = s.pty.Cols
		req.Rows = s.pty.Rows
		req.Width = s.pty.Width
		req.Height = s.pty.H
	}
	if len(s.tunnEnv) > 0 {
		req.TunnEnv = make(map[string]string, len(s.tunnEnv))
		maps.Copy(req.TunnEnv, s.tunnEnv)
	}
	if len(s.env) > 0 {
		req.Env = append([]string(nil), s.env...)
	}
	agentSock := s.agentSock
	s.mu.Unlock()

	if agentSock != "" {
		req.Env = append(req.Env, "SSH_AUTH_SOCK="+agentSock)
	}
	for _, kv := range sshEnv(s.addrConn()) {
		if v, ok := strings.CutPrefix(kv, "SSH_CLIENT="); ok {
			req.SSHClient = v
		} else if v, ok := strings.CutPrefix(kv, "SSH_CONNECTION="); ok {
			req.SSHConnection = v
		}
	}
	return req
}

func (s *session) runExtShell() {
	req := s.buildExtShellRequest()

	s.mu.Lock()
	hsCtx := s.sessionCtxLocked()
	s.mu.Unlock()

	var (
		stream   *ext.ShellStream
		accepted bool
		err      error
	)
	if s.srv != nil && s.srv.extHost != nil {
		stream, accepted, err = s.srv.extHost.OpenShell(hsCtx, "app", req)
	}

	if err != nil || !accepted || stream == nil {
		s.mu.Lock()
		s.extState = extShellFallback
		buffered := s.extBufReqs
		s.extBufReqs = nil
		hangingUp := s.hangingUp
		s.mu.Unlock()

		if hangingUp {
			for _, breq := range buffered {
				if breq.WantReply {
					_ = breq.Reply(false, nil)
				}
			}
			close(s.done)
			return
		}
		s.replayFallbackBufferedReqs(buffered)
		s.runLocalPTY()
		return
	}

	s.mu.Lock()
	if s.hangingUp {
		buffered := s.extBufReqs
		s.extBufReqs = nil
		s.extState = extShellFallback
		s.mu.Unlock()
		_ = stream.Close()
		for _, breq := range buffered {
			if breq.WantReply {
				_ = breq.Reply(false, nil)
			}
		}
		close(s.done)
		return
	}
	s.extState = extShellActive
	s.extStream = stream
	s.extPending = make(map[uint64]*ssh.Request)
	s.extCtrlCond = sync.NewCond(&s.mu)
	s.extCtrlDone = make(chan struct{})
	s.extCtrlStop = false
	buffered := s.extBufReqs
	s.extBufReqs = nil
	var dropped []*ssh.Request
	for _, breq := range buffered {
		if !s.enqueueExtCtrlLocked(breq) {
			dropped = append(dropped, breq)
		}
	}
	s.mu.Unlock()
	for _, breq := range dropped {
		if breq.WantReply {
			_ = breq.Reply(false, nil)
		}
	}

	go s.runExtCtrlWriter(stream)

	// Stdin pump: SSH channel -> ext 0x00 DATA frames.
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, rerr := s.ch.Read(buf)
			if n > 0 {
				if werr := stream.WriteData(buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				if rerr != io.EOF {
					_ = stream.Close()
				}
				return
			}
		}
	}()

	exitCode := 1
	gotExit := false
	for {
		ft, payload, rerr := stream.ReadFrame()
		if rerr != nil {
			break
		}
		switch ft {
		case ext.FrameData:
			if len(payload) > 0 {
				if _, werr := s.ch.Write(payload); werr != nil {
					_ = stream.Close()
				}
			}
		case ext.FrameCtrl:
			ctrl, derr := ext.DecodeCtrl(payload)
			if derr != nil {
				continue
			}
			switch ctrl.Op {
			case ext.ShellCtrlOpReply:
				s.mu.Lock()
				pendingReq := s.extPending[ctrl.ID]
				delete(s.extPending, ctrl.ID)
				s.mu.Unlock()
				if pendingReq != nil && pendingReq.WantReply {
					_ = pendingReq.Reply(ctrl.OK, nil)
				}
			case ext.ShellCtrlOpExit:
				exitCode = ctrl.Code
				gotExit = true
				goto done
			}
		}
	}

done:
	s.mu.Lock()
	s.extCtrlStop = true
	if s.extCtrlCond != nil {
		s.extCtrlCond.Broadcast()
	}
	s.extStream = nil
	pending := s.extPending
	s.extPending = nil
	ctrlDone := s.extCtrlDone
	s.mu.Unlock()

	_ = stream.Close()
	if ctrlDone != nil {
		<-ctrlDone
	}
	for _, pendingReq := range pending {
		if pendingReq != nil && pendingReq.WantReply {
			_ = pendingReq.Reply(false, nil)
		}
	}
	close(s.done)
	if !gotExit {
		exitCode = 1
	}
	s.exit(exitCode)
}

func (s *session) replayFallbackBufferedReqs(buffered []*ssh.Request) {
	hasLocalMuxer := s.protoSource() != nil || (s.srv != nil && s.srv.shell != "")
	for _, req := range buffered {
		switch req.Type {
		case "window-change":
			var w struct{ Cols, Rows, Width, Height uint32 }
			if ssh.Unmarshal(req.Payload, &w) == nil {
				s.mu.Lock()
				if s.pty != nil && w.Cols > 0 && w.Rows > 0 {
					s.pty.Cols, s.pty.Rows = w.Cols, w.Rows
					s.pty.Width, s.pty.H = w.Width, w.Height
				}
				s.mu.Unlock()
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		case "signal":
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		case "select@tunn.sh":
			if !hasLocalMuxer {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			var sel struct{ Unit string }
			if ssh.Unmarshal(req.Payload, &sel) != nil || strings.TrimSpace(sel.Unit) == "" {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			s.enqueueCtrl(ctrlTask{req: req, kind: "select", unit: sel.Unit})
		case "focus@tunn.sh":
			if !hasLocalMuxer {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			s.enqueueCtrl(ctrlTask{req: req, kind: "focus"})
		case "blur@tunn.sh":
			if !hasLocalMuxer {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			s.enqueueCtrl(ctrlTask{req: req, kind: "blur"})
		case "release-size@tunn.sh":
			if !hasLocalMuxer {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			s.mu.Lock()
			s.keepSize = true
			s.sizeGen++
			gen := s.sizeGen
			s.mu.Unlock()
			s.enqueueCtrl(ctrlTask{req: req, kind: "release-size", sizeGen: gen})
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}
