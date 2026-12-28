package relayssh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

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
	run := func(rc *relayConn) (term link.RelayResp, emitted bool, err error) {
		var (
			appErr  error
			stopped bool
		)
		streamErr := c.signalOpStream(rc, ctx, link.RelaySignalTimeout, proto.SignalOpRelay, c.cfg.Target, req, func(resp proto.SignalResp) bool {
			if !resp.OK {
				appErr = link.NewSignalError(resp.Code, resp.Error)
				return false
			}
			var frame link.RelayResp
			if err := json.Unmarshal(resp.Payload, &frame); err != nil {
				appErr = fmt.Errorf("relay: %w", err)
				return false
			}
			if len(frame.Relays) > 0 {
				emitted = true
				if onOffer != nil {
					for _, off := range frame.Relays {
						if !onOffer(off) {
							stopped = true
							return false
						}
					}
				}
			}
			if !resp.More {
				term = frame
			}
			return true
		})
		if appErr != nil {
			return link.RelayResp{}, emitted, appErr
		}
		if streamErr != nil {
			return link.RelayResp{}, emitted, streamErr
		}
		if stopped {
			return link.RelayResp{OK: true}, emitted, nil
		}
		return term, emitted, nil
	}

	rc, err := c.connect(ctx)
	if err != nil {
		return link.RelayResp{}, err
	}
	term, emitted, err := run(rc)
	if err == nil || ctx.Err() != nil || !relayConnDead(err) {
		return term, wrapRelayRefusal(err)
	}
	if errors.Is(err, errRelayConnStalled) {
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
	var offers []link.RelayOffer
	term, err := c.RelayStream(ctx, req, func(off link.RelayOffer) bool {
		offers = append(offers, off)
		return true
	})
	if err != nil {
		return link.RelayResp{}, err
	}
	if len(offers) > 0 {
		term.OK = true
		term.Relays = offers
	}
	return term, nil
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
