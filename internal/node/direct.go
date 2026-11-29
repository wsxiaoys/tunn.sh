package node

import (
	"context"
	"fmt"
	"io"
	"net"
	"time"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
)

// directPrefaceTimeout bounds how long a direct connection may take to finish
// its preface exchange before the node hangs up, so a port scanner or a stray
// service cannot pin a goroutine.
const directPrefaceTimeout = 5 * time.Second

// directLink is the node's direct (rung 1, LAN) listener: a TCP socket separate
// from the relay path, whose connections open with the versioned direct-link
// preface (proto.ReadDirectHello → proto.WriteDirectAck) and only then become an
// inner SSH session. It is separate from the relay path so the preface never
// touches the yamux stream header the relay path carries.
//
// The listener lives for the life of the process (bound once in Run), so a
// caller's direct session survives a relay reconnect; the candidate port it
// advertises is therefore stable across reconnects.
type directLink struct {
	ln             net.Listener
	port           int
	srv            *innerServer
	log            io.Writer
	prefaceTimeout time.Duration
}

// listenDirect binds the direct listener on an ephemeral port. A bind failure
// is not fatal: the node still serves over the relay, it just advertises no
// host candidates. Returns nil in that case (all methods are nil-safe).
func listenDirect(srv *innerServer, log io.Writer) *directLink {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		fmt.Fprintf(log, "tunn.sh: direct listener: %v (direct links disabled)\n", err)
		return nil
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		ln.Close()
		fmt.Fprintf(log, "tunn.sh: direct listener: unexpected addr %T (direct links disabled)\n", ln.Addr())
		return nil
	}
	return &directLink{ln: ln, port: addr.Port, srv: srv, log: log, prefaceTimeout: directPrefaceTimeout}
}

// candidates returns the node's host candidates for its hello — the machine's
// usable local addresses paired with the listener's port — or nil when the
// listener is absent. Re-enumerated on every hello (initial and each reconnect).
func (d *directLink) candidates() []proto.Candidate {
	if d == nil {
		return nil
	}
	addrs := netiface.List()
	out := make([]proto.Candidate, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, proto.Candidate{Type: "host", Host: a.IP.String(), Port: d.port})
	}
	return out
}

// serve accepts direct connections until ctx is cancelled (which closes the
// listener).
func (d *directLink) serve(ctx context.Context) {
	go func() {
		<-ctx.Done()
		_ = d.ln.Close()
	}()
	for {
		c, err := d.ln.Accept()
		if err != nil {
			return
		}
		go d.handle(c)
	}
}

// handle validates the direct-link preface, answers the ack, then hands the
// socket to the inner SSH server. Both preface read and ack write are bounded;
// the deadline is cleared before the hand-off so the SSH handshake is not rushed.
func (d *directLink) handle(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(d.prefaceTimeout))
	if _, err := proto.ReadDirectHello(c); err != nil {
		_ = c.Close()
		return
	}
	if err := proto.WriteDirectAck(c, proto.DirectVersion); err != nil {
		_ = c.Close()
		return
	}
	_ = c.SetDeadline(time.Time{})
	d.srv.serveConn(c)
}

// Close stops the direct listener.
func (d *directLink) Close() error {
	if d == nil {
		return nil
	}
	return d.ln.Close()
}
