package resume

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"
)

// errBusyServer is a transient handshake rejection (the server is at its
// session or handshake limit); the client retries after a backoff.
var errBusyServer = errors.New("resume: server busy")

// DialFunc opens one candidate transport to the peer's resume listener.
type DialFunc func() (net.Conn, error)

// Client is the caller-side handle to a logical resumed session. It owns the
// session id and secret, dials the peer with DialFunc, opens the session once
// and reattaches it on every later transport, reconnecting with a fast backoff
// until the session is closed or its grace window elapses. Conn exposes the
// stable byte stream to the caller (e.g. OpenSSH's stdio).
type Client struct {
	cfg    Config
	sid    SID
	secret []byte
	s      *session
	dial   DialFunc

	opened    bool
	ready     chan struct{}
	readyOnce sync.Once
}

// NewClient creates a client session. cfg may be zero; ClientDefaults fills it.
func NewClient(dial DialFunc, cfg Config) (*Client, error) {
	cfg = cfg.merge(ClientDefaults())
	id, err := newSID()
	if err != nil {
		return nil, err
	}
	secret, err := newSecret()
	if err != nil {
		return nil, err
	}
	return &Client{
		cfg:    cfg,
		sid:    id,
		secret: secret,
		s:      newSession(id, secret, cfg, roleClient),
		dial:   dial,
		ready:  make(chan struct{}),
	}, nil
}

// SID returns the session id.
func (c *Client) SID() SID { return c.sid }

// Conn returns the stable net.Conn view of the session. It is valid for the
// lifetime of the Client: reads and writes block while the transport is down and
// resume when it is reattached.
func (c *Client) Conn() net.Conn { return newVirtualConn(c.s) }

// Ready is closed once the first transport has been opened.
func (c *Client) Ready() <-chan struct{} { return c.ready }

// Close terminates the session gracefully.
func (c *Client) Close() error {
	c.s.closeGraceful()
	return nil
}

// Run maintains the session: it dials, opens or reattaches, serves the
// transport, and reconnects after a drop until the session is closed (by
// Run's ctx, a peer CLOSE, or an unrecoverable reattach). It returns the
// session's terminal error (io.EOF for a graceful peer CLOSE).
func (c *Client) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	attempt := 0
	var graceStart time.Time
	for {
		if c.s.isClosed() {
			return c.s.closeErrOf()
		}
		if err := ctx.Err(); err != nil {
			c.s.terminate(err)
			return err
		}

		tr, derr := c.dial()
		if derr == nil {
			br, herr := c.handshake(tr)
			if herr == nil {
				attempt = 0
				graceStart = time.Time{}
				c.readyOnce.Do(func() { close(c.ready) })
				gen := c.s.genOf()
				c.startWatchdog(tr, gen)
				c.s.serve(tr, br, gen)
				if c.s.isClosed() {
					return c.s.closeErrOf()
				}
				derr = errors.New("resume: transport detached")
			} else if isFatal(herr) {
				c.s.terminate(herr)
				return herr
			} else {
				derr = herr
			}
		}

		if c.s.isClosed() {
			return c.s.closeErrOf()
		}
		if graceStart.IsZero() {
			graceStart = time.Now()
		}
		if time.Since(graceStart) > c.cfg.GraceTTL {
			c.s.terminate(ErrGraceExpired)
			return ErrGraceExpired
		}
		d := c.backoffFor(attempt)
		attempt++
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			c.s.terminate(ctx.Err())
			return ctx.Err()
		case <-c.s.done:
			t.Stop()
			return c.s.closeErrOf()
		}
	}
}

// backoffFor returns the reconnect delay for the given attempt index.
func (c *Client) backoffFor(attempt int) time.Duration {
	b := c.cfg.Backoff
	if len(b) == 0 {
		return 0
	}
	if attempt >= len(b) {
		return b[len(b)-1]
	}
	return b[attempt]
}

// isFatal reports whether a handshake error means the session is gone for good
// and reconnecting cannot help.
func isFatal(err error) bool {
	return errors.Is(err, ErrInvalidSession)
}

// handshake performs OPEN (first time) or the REATTACH challenge-response, then
// installs the transport generation. On success it returns the buffered reader
// (shared with the read loop so no bytes are lost) and the session is connected.
func (c *Client) handshake(tr net.Conn) (*bufio.Reader, error) {
	if c.cfg.HandshakeTimeout > 0 {
		_ = tr.SetDeadline(time.Now().Add(c.cfg.HandshakeTimeout))
	}
	br := bufio.NewReader(tr)
	if err := writeMagic(tr); err != nil {
		tr.Close()
		return nil, err
	}
	fail := func(err error) (*bufio.Reader, error) {
		tr.Close()
		return nil, err
	}

	if !c.opened {
		payload := make([]byte, 0, SidLen+SecretLen)
		payload = append(payload, c.sid[:]...)
		payload = append(payload, c.secret...)
		if err := writeFrame(tr, frameOpen, payload); err != nil {
			return fail(err)
		}
		typ, pl, err := readFrame(br)
		if err != nil {
			return fail(err)
		}
		if typ == frameInvalid {
			return fail(invalidFrom(pl))
		}
		if typ != frameOK {
			return fail(errBadFrame)
		}
		c.opened = true
		_ = tr.SetDeadline(time.Time{})
		c.s.setOpen(tr)
		return br, nil
	}

	// REATTACH.
	_, _, recv := c.s.offsets()
	payload := make([]byte, 0, SidLen+8)
	payload = append(payload, c.sid[:]...)
	var ob [8]byte
	binary.BigEndian.PutUint64(ob[:], recv)
	payload = append(payload, ob[:]...)
	if err := writeFrame(tr, frameReattach, payload); err != nil {
		return fail(err)
	}
	typ, pl, err := readFrame(br)
	if err != nil {
		return fail(err)
	}
	if typ == frameInvalid {
		return fail(invalidFrom(pl))
	}
	if typ != frameChallenge || len(pl) != NonceLen {
		return fail(errBadFrame)
	}
	tag := authMAC(c.secret, pl, c.sid[:], recv)
	if err := writeFrame(tr, frameAuth, tag); err != nil {
		return fail(err)
	}
	typ, pl, err = readFrame(br)
	if err != nil {
		return fail(err)
	}
	if typ == frameInvalid {
		return fail(invalidFrom(pl))
	}
	if typ != frameOK || len(pl) != 8 {
		return fail(errBadFrame)
	}
	serverRecv := binary.BigEndian.Uint64(pl)
	if _, ok := c.s.setReattach(tr, serverRecv); !ok {
		return fail(ErrInvalidSession)
	}
	_ = tr.SetDeadline(time.Time{})
	return br, nil
}

// invalidFrom maps a frameInvalid reason to an error. Busy/limit rejections are
// transient (retry); everything else means the session is gone.
func invalidFrom(pl []byte) error {
	if len(pl) == 1 && (pl[0] == codeBusy || pl[0] == codeFull) {
		return errBusyServer
	}
	return ErrInvalidSession
}

// startWatchdog runs a heartbeat for one transport generation: it pings the peer
// every PingInterval and, if nothing has been received for DeadTimeout, severs
// the transport so Run reconnects.
func (c *Client) startWatchdog(tr net.Conn, gen uint64) {
	go func() {
		t := time.NewTicker(c.cfg.PingInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				connected, g := c.s.connectedAndGen()
				if !connected || g != gen {
					return
				}
				if time.Since(c.s.lastRecvTime()) > c.cfg.DeadTimeout {
					tr.Close()
					return
				}
				c.s.queuePing()
			case <-c.s.done:
				return
			}
		}
	}()
}
