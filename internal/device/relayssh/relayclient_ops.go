package relayssh

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

// ── peer-relay signaling ─────────────────────────────────────────────────────

var _ link.RelayStreamTransport = (*RelayClient)(nil)

// RelayStream runs peer-relay / AMP signaling on the shared relay connection
// over the multiplexed `signal` stream, invoking onOffer for each offer as it
// streams in. If the cached connection fails before any offer is delivered, it
// drops/retires that connection and retries once on a fresh dial; a mid-stream
// failure after offers have been delivered retires/drops the dead connection
// and returns the error without re-issuing the request.
func (c *RelayClient) RelayStream(ctx context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
	run := func(rc *relayConn) (link.RelayResp, bool, error) {
		return device.RelayStream(func(onFrame func(proto.SignalResp) bool) error {
			return c.signalOpStream(rc, ctx, link.RelaySignalTimeout, proto.SignalOpRelay, c.cfg.Target, req, onFrame)
		}, onOffer)
	}

	rc, err := c.connect(ctx)
	if err != nil {
		return link.RelayResp{}, err
	}
	term, emitted, err := run(rc)
	if err == nil || ctx.Err() != nil || !relayConnDead(err) {
		return term, wrapRelayRefusal(err)
	}
	if errors.Is(err, errRelayConnStalled) || errors.Is(err, errSignalMuxDead) {
		c.cfg.Pool.retire(rc)
	} else {
		c.cfg.Pool.drop(rc)
	}
	if emitted {
		return link.RelayResp{}, wrapRelayRefusal(err)
	}
	rc, err = c.connect(ctx)
	if err != nil {
		return link.RelayResp{}, wrapRelayRefusal(err)
	}
	term, _, err = run(rc)
	return term, wrapRelayRefusal(err)
}

// Relay runs peer-relay / AMP signaling on the shared relay connection over
// the multiplexed `signal` stream, aggregating all streamed offers until the
// terminal response.
func (c *RelayClient) Relay(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
	return device.AggregateRelayOffers(ctx, req, c.RelayStream)
}

// DialRelay opens the relay fallback stream: a direct-tcpip channel to the
// target's inner ssh port. OpenChannel returns only once the relay has accepted
// the channel, which it does only after the node stream is open, so a returned
// stream is a ready path.
func (c *RelayClient) DialRelay(ctx context.Context) (link.Duplex, error) {
	return withRelay(c, ctx, func(rc *relayConn) (link.Duplex, error) {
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
			return proto.ResolveInfo{}, link.NewSignalError(resp.Code, resp.Error)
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
		stdin, err := sess.StdinPipe()
		if err != nil {
			go func() { _ = sess.Close() }()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
		stdout, err := sess.StdoutPipe()
		if err != nil {
			go func() { _ = sess.Close() }()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
		stderr, err := sess.StderrPipe()
		if err != nil {
			go func() { _ = sess.Close() }()
			return nil, err
		}
		if err := c.setupStep(ctx, rc, func() error { return sess.Start("diag " + c.cfg.Target) }); err != nil {
			go func() { _ = sess.Close() }()
			return nil, err
		}
		errb := &syncBuffer{}
		stderrDone := make(chan struct{})
		go func() {
			_, _ = io.Copy(errb, stderr)
			close(stderrDone)
		}()
		ok = true
		return &sessionDiag{sess: sess, stdin: stdin, stdout: stdout, errb: errb, stderrDone: stderrDone, onClose: rc.release}, nil
	})
}

// sessionDiag is one live diagnostic session on the in-process relay client.
type sessionDiag struct {
	sess       *ssh.Session
	stdin      io.WriteCloser
	stdout     io.Reader
	errb       *syncBuffer
	stderrDone <-chan struct{}
	closeOnce  sync.Once
	onClose    func()
}

func (d *sessionDiag) Read(b []byte) (int, error) {
	n, err := d.stdout.Read(b)
	if err == io.EOF && d.stderrDone != nil {
		<-d.stderrDone
	}
	return n, err
}
func (d *sessionDiag) Write(b []byte) (int, error) { return d.stdin.Write(b) }
func (d *sessionDiag) CloseWrite() error           { return d.stdin.Close() }
func (d *sessionDiag) Close() error {
	d.closeOnce.Do(func() {
		if d.sess != nil {
			sess := d.sess
			go func() { _ = sess.Close() }()
		}
		if d.onClose != nil {
			d.onClose()
		}
	})
	return nil
}
func (d *sessionDiag) Reason() string { return strings.TrimSpace(d.errb.String()) }
