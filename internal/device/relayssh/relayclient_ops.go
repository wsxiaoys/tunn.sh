package relayssh

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/dial"
)

// ── peer-relay signaling ─────────────────────────────────────────────────────

// Relay runs the in-room peer-relay signaling on the shared relay connection
// over the multiplexed `signal` stream.
func (c *RelayClient) Relay(ctx context.Context, req proto.RelayReq) (proto.RelayResp, error) {
	return withRelay(c, ctx, func(rc *relayConn) (proto.RelayResp, error) {
		resp, err := c.signalOp(rc, ctx, dial.RelaySignalTimeout, proto.SignalOpRelay, c.cfg.Target, req)
		if err != nil {
			return proto.RelayResp{}, err
		}
		if !resp.OK {
			return proto.RelayResp{}, proto.NewSignalError(resp.Code, resp.Error)
		}
		var out proto.RelayResp
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			return proto.RelayResp{}, fmt.Errorf("relay: %w", err)
		}
		return out, nil
	})
}

// DialRelay opens the relay fallback stream: a direct-tcpip channel to the
// target's inner ssh port. OpenChannel returns only once the relay has accepted
// the channel, which it does only after the node stream is open, so a returned
// stream is a ready path.
func (c *RelayClient) DialRelay(ctx context.Context) (dial.Duplex, error) {
	return withRelay(c, ctx, func(rc *relayConn) (dial.Duplex, error) {
		dest := c.cfg.Target
		if c.resumeFallback.Load() {
			dest = proto.ResumeTargetPrefix + dest
		}
		payload := ssh.Marshal(directTCPIP{
			DestAddr:   dest,
			DestPort:   c.innerPort(),
			OriginAddr: "127.0.0.1",
		})
		rc.acquire()
		oc, err := setup(c, ctx, rc, func() (openedChannel, error) {
			ch, reqs, err := rc.client.OpenChannel("direct-tcpip", payload)
			return openedChannel{ch: ch, reqs: reqs}, err
		})
		if err != nil {
			rc.release()
			return nil, err
		}
		go ssh.DiscardRequests(oc.reqs)
		return newChannelPipe(oc.ch, rc.release), nil
	})
}

// Resolve asks the relay for the target's metadata over the multiplexed
// `signal` stream.
func (c *RelayClient) Resolve(ctx context.Context) (proto.ResolveInfo, error) {
	return withRelay(c, ctx, func(rc *relayConn) (proto.ResolveInfo, error) {
		resp, err := c.signalOp(rc, ctx, diag.ResolveTimeout, proto.SignalOpResolve, c.cfg.Target, nil)
		if err != nil {
			return proto.ResolveInfo{}, err
		}
		if !resp.OK {
			return proto.ResolveInfo{}, proto.NewSignalError(resp.Code, resp.Error)
		}
		var info proto.ResolveInfo
		if err := json.Unmarshal(resp.Payload, &info); err != nil {
			return proto.ResolveInfo{}, err
		}
		return info, nil
	})
}

// DialDiag opens the relay diagnostic session (`diag <target>`) on the shared
// relay connection and returns its stdin/stdout as a duplex.
func (c *RelayClient) DialDiag(ctx context.Context) (diag.Stream, error) {
	return withRelay(c, ctx, func(rc *relayConn) (diag.Stream, error) {
		rc.acquire()
		ok := false
		defer func() {
			if !ok {
				rc.release()
			}
		}()
		sess, err := setup(c, ctx, rc, rc.client.NewSession)
		if err != nil {
			return nil, err
		}
		stdin, err := setup(c, ctx, rc, sess.StdinPipe)
		if err != nil {
			_ = sess.Close()
			return nil, err
		}
		stdout, err := setup(c, ctx, rc, sess.StdoutPipe)
		if err != nil {
			_ = sess.Close()
			return nil, err
		}
		errb := &syncBuffer{}
		sess.Stderr = errb
		if err := c.setupStep(ctx, rc, func() error { return sess.Start("diag " + c.cfg.Target) }); err != nil {
			_ = sess.Close()
			return nil, err
		}
		ok = true
		return &sessionDiag{sess: sess, stdin: stdin, stdout: stdout, errb: errb, onClose: rc.release}, nil
	})
}

// sessionDiag is one live diagnostic session on the in-process relay client.
type sessionDiag struct {
	sess      *ssh.Session
	stdin     io.WriteCloser
	stdout    io.Reader
	errb      *syncBuffer
	closeOnce sync.Once
	onClose   func()
}

func (d *sessionDiag) Read(b []byte) (int, error)  { return d.stdout.Read(b) }
func (d *sessionDiag) Write(b []byte) (int, error) { return d.stdin.Write(b) }
func (d *sessionDiag) CloseWrite() error           { return d.stdin.Close() }
func (d *sessionDiag) Close() error {
	err := d.sess.Close()
	d.closeOnce.Do(func() {
		if d.onClose != nil {
			d.onClose()
		}
	})
	return err
}
func (d *sessionDiag) Reason() string { return strings.TrimSpace(d.errb.String()) }
