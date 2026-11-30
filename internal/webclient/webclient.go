// Package webclient is a Go device client for relay.tunn.sh — what the page
// at app.tunn.sh does, for tests: sign in (or pair) with a device key, read
// room snapshots, and open Noise web terminals on nodes.
package webclient

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/webnoise"
	"tunn.sh/internal/webproto"
)

// Device is a browser identity.
type Device struct {
	Key    ed25519.PrivateKey
	Relay  string // "ws://127.0.0.1:8080"
	Origin string // sent as the Origin header and signed
}

// AuthorizedKey is the device's public key line.
func (d Device) AuthorizedKey() string {
	return webnoise.AuthorizedKey(d.Key.Public().(ed25519.PublicKey))
}

// Error is a relay error message.
type Error struct{ Code, Msg string }

func (e *Error) Error() string { return e.Code + ": " + e.Msg }

func (d Device) dial(ctx context.Context, path string) (*websocket.Conn, error) {
	c, _, err := websocket.Dial(ctx, d.Relay+path, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {d.Origin}},
	})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(1 << 20)
	return c, nil
}

// read reads one message, turning relay errors into *Error.
func read(ctx context.Context, c *websocket.Conn) (webproto.Msg, error) {
	var m webproto.Msg
	if err := wsjson.Read(ctx, c, &m); err != nil {
		return m, err
	}
	if m.Type == webproto.TypeError {
		return m, &Error{m.Code, m.Error}
	}
	return m, nil
}

// signIn answers the challenge.
func (d Device) signIn(ctx context.Context, c *websocket.Conn, token, label string) error {
	ch, err := read(ctx, c)
	if err != nil {
		return err
	}
	if ch.Type != webproto.TypeChallenge {
		return fmt.Errorf("expected challenge, got %q", ch.Type)
	}
	sig := ed25519.Sign(d.Key, webproto.SignInMessage(ch.Nonce, d.Origin, strings.TrimPrefix(strings.TrimPrefix(d.Relay, "ws://"), "wss://")))
	return wsjson.Write(ctx, c, webproto.Msg{Type: webproto.TypeHello, Key: d.AuthorizedKey(), Sig: sig, Token: token, Label: label})
}

// Control is a signed-in control socket.
type Control struct {
	c       *websocket.Conn
	Room    string
	Name    string
	Pending string // fingerprint shown while pairing
}

// Connect signs in on the control socket. With a token, an unknown device
// pairs: onPending (if set) runs when the relay waits for the admin.
func (d Device) Connect(ctx context.Context, token, label string, onPending func(fingerprint string)) (*Control, error) {
	c, err := d.dial(ctx, webproto.PathControl)
	if err != nil {
		return nil, err
	}
	if err := d.signIn(ctx, c, token, label); err != nil {
		c.CloseNow()
		return nil, err
	}
	ctl := &Control{c: c}
	for {
		m, err := read(ctx, c)
		if err != nil {
			c.CloseNow()
			return nil, err
		}
		switch m.Type {
		case webproto.TypePending:
			ctl.Pending = m.Fingerprint
			if onPending != nil {
				onPending(m.Fingerprint)
			}
		case webproto.TypeWelcome:
			ctl.Room, ctl.Name = m.Room, m.Name
			return ctl, nil
		default:
			c.CloseNow()
			return nil, fmt.Errorf("unexpected %q", m.Type)
		}
	}
}

// Next returns the next room snapshot.
func (c *Control) Next(ctx context.Context) (webproto.Msg, error) {
	m, err := read(ctx, c.c)
	if err == nil && m.Type != webproto.TypeRoom {
		return m, fmt.Errorf("unexpected %q", m.Type)
	}
	return m, err
}

// Close closes the socket.
func (c *Control) Close() { c.c.Close(websocket.StatusNormalClosure, "") }

// Terminal is an open web terminal. Read frames from Frames (closed when
// the session ends); write with WriteFrame. Its frames ride one stream of the
// session's nested yamux session (webproto.FrameMux), as the page's do.
type Terminal struct {
	fc     webproto.FrameConn
	ws     *websocket.Conn
	nc     net.Conn
	Frames <-chan Frame
}

// Frame is one received frame.
type Frame struct {
	Type    byte
	Payload []byte
}

// ReadFrame and WriteFrame speak the web frame protocol on this terminal's
// yamux stream.
func (t *Terminal) ReadFrame() (byte, []byte, error) { return t.fc.ReadFrame() }
func (t *Terminal) WriteFrame(typ byte, payload []byte) error {
	return t.fc.WriteFrame(typ, payload)
}

// Close ends the terminal.
func (t *Terminal) Close() { _ = t.nc.Close() }

func (t *Terminal) pump() {
	ch := make(chan Frame, 64)
	t.Frames = ch
	go func() {
		defer close(ch)
		for {
			typ, p, err := t.fc.ReadFrame()
			if err != nil {
				return
			}
			ch <- Frame{typ, p}
		}
	}()
}

// ErrNoise marks an Open that failed at the Noise handshake: the node did not
// complete it — it refused the browser's key (a browser key the node has not
// authorized, or has not yet learned after a just-authorized key propagated) or
// closed the stream mid-handshake. A caller may retry such an open; the node
// accepts a key only once its key set has caught up.
var ErrNoise = errors.New("noise handshake with the node")

// noiseErr tags the Noise-step failure with ErrNoise while keeping the cause.
type noiseErr struct{ cause error }

func (e noiseErr) Error() string { return e.cause.Error() }
func (e noiseErr) Unwrap() error { return e.cause }

func (e noiseErr) Is(target error) bool { return target == ErrNoise }

// Open opens a web terminal on node, whose host key (authorized_keys form,
// from the room snapshot) is the pinned Noise responder key.
func (d Device) Open(ctx context.Context, node, hostKey string, size webproto.Size) (*Terminal, error) {
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(strings.TrimSpace(hostKey)))
	if err != nil {
		return nil, fmt.Errorf("host key: %w", err)
	}
	peer, err := webnoise.X25519FromSSH(pk)
	if err != nil {
		return nil, err
	}
	kp, err := webnoise.Keypair(d.Key)
	if err != nil {
		return nil, err
	}
	c, err := d.dial(ctx, webproto.PathStream)
	if err != nil {
		return nil, fmt.Errorf("open: dial: %w", err)
	}
	if err := d.signIn(ctx, c, "", ""); err != nil {
		c.CloseNow()
		return nil, fmt.Errorf("open: signin: %w", err)
	}
	if err := wsjson.Write(ctx, c, webproto.Msg{Type: webproto.TypeOpen, Node: node}); err != nil {
		c.CloseNow()
		return nil, fmt.Errorf("open: request: %w", err)
	}
	m, err := read(ctx, c)
	if err != nil {
		c.CloseNow()
		return nil, fmt.Errorf("open: ready: %w", err)
	}
	if m.Type != webproto.TypeReady {
		c.CloseNow()
		return nil, fmt.Errorf("open: ready: expected ready, got %q", m.Type)
	}
	nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	conn, err := webnoise.Dial(nc, kp, peer)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("open: noise: %w", noiseErr{err})
	}
	// Every web terminal is a nested yamux session: FrameMux first, then one
	// yamux stream per logical stream. The node refuses anything else.
	if err := conn.WriteFrame(webproto.FrameMux, nil); err != nil {
		nc.Close()
		return nil, fmt.Errorf("open: mux: %w", err)
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = false // the client drives yamux pings
	sess, err := yamux.Client(&webproto.ByteStream{FC: conn}, cfg)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("open: session: %w", err)
	}
	stream, err := sess.OpenStream()
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("open: stream: %w", err)
	}
	t := &Terminal{fc: &webproto.StreamFrames{RW: stream}, ws: c, nc: nc}
	if err := t.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(size)); err != nil {
		nc.Close()
		return nil, fmt.Errorf("open: size: %w", err)
	}
	t.pump()
	return t, nil
}
