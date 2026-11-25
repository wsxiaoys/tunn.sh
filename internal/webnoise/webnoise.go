// Package webnoise is the web terminal's end-to-end channel (PLAN-M4 §6):
// Noise_IK_25519_ChaChaPoly_SHA256 between a paired browser (initiator, its
// device key) and a node (responder, its SSH host key), both Ed25519 keys
// used in their X25519 form.
//
// Only the node and test clients import this package: the tunn.sh server
// must not link a Noise implementation, so it cannot decrypt terminals even
// by mistake (checked in deps_test.go).
//
// Wire format: every Noise message is a 2-byte big-endian length followed by
// that many bytes. Each transport plaintext is one frame: a type byte
// (webproto.Frame*) and its payload.
package webnoise

import (
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"filippo.io/edwards25519"
	"github.com/flynn/noise"
	"golang.org/x/crypto/curve25519"

	"tunn.sh/internal/webproto"
)

// Suite is the Noise cipher suite.
var Suite = noise.NewCipherSuite(noise.DH25519, noise.CipherChaChaPoly, noise.HashSHA256)

// X25519Private is the X25519 private key of an Ed25519 key (RFC 8032 scalar:
// SHA-512 of the seed, first half, clamped).
func X25519Private(priv ed25519.PrivateKey) []byte {
	h := sha512.Sum512(priv.Seed())
	s := h[:32]
	s[0] &= 248
	s[31] &= 127
	s[31] |= 64
	return append([]byte(nil), s...)
}

// X25519Public is the Montgomery form of an Ed25519 public key.
func X25519Public(pub ed25519.PublicKey) ([]byte, error) {
	if len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("bad ed25519 public key")
	}
	p, err := new(edwards25519.Point).SetBytes(pub)
	if err != nil {
		return nil, err
	}
	return p.BytesMontgomery(), nil
}

// Keypair is the Noise static keypair of an Ed25519 key.
func Keypair(priv ed25519.PrivateKey) (noise.DHKey, error) {
	x := X25519Private(priv)
	pub, err := curve25519.X25519(x, curve25519.Basepoint)
	if err != nil {
		return noise.DHKey{}, err
	}
	return noise.DHKey{Private: x, Public: pub}, nil
}

func config(initiator bool, static noise.DHKey, peer []byte, random io.Reader) noise.Config {
	return noise.Config{
		CipherSuite:   Suite,
		Random:        random,
		Pattern:       noise.HandshakeIK,
		Initiator:     initiator,
		Prologue:      []byte(webproto.NoisePrologue),
		StaticKeypair: static,
		PeerStatic:    peer,
	}
}

// Conn is an established Noise session carrying frames.
type Conn struct {
	rw   io.ReadWriter
	wmu  sync.Mutex
	send *noise.CipherState
	recv *noise.CipherState
	peer []byte // peer's X25519 static key
}

// Peer is the X25519 static key of the other side.
func (c *Conn) Peer() []byte { return c.peer }

// ErrUnauthorized is returned by Accept when authorize refused the peer.
var ErrUnauthorized = errors.New("webnoise: initiator key not authorized")

// Accept runs the responder side. authorize sees the initiator's X25519
// static key before anything is sent back; refusing it ends the handshake
// with no reply.
func Accept(rw io.ReadWriter, static noise.DHKey, authorize func(peer []byte) bool) (*Conn, error) {
	return accept(rw, static, authorize, nil)
}

func accept(rw io.ReadWriter, static noise.DHKey, authorize func([]byte) bool, random io.Reader) (*Conn, error) {
	hs, err := noise.NewHandshakeState(config(false, static, nil, random))
	if err != nil {
		return nil, err
	}
	msg, err := readMsg(rw)
	if err != nil {
		return nil, err
	}
	if _, _, _, err := hs.ReadMessage(nil, msg); err != nil {
		return nil, fmt.Errorf("webnoise: handshake: %w", err)
	}
	peer := append([]byte(nil), hs.PeerStatic()...)
	if !authorize(peer) {
		return nil, ErrUnauthorized
	}
	out, cs1, cs2, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	if err := writeMsg(rw, out); err != nil {
		return nil, err
	}
	return &Conn{rw: rw, send: cs2, recv: cs1, peer: peer}, nil
}

// Dial runs the initiator side against a responder whose X25519 static key
// is known (the node's host key, pinned).
func Dial(rw io.ReadWriter, static noise.DHKey, peer []byte) (*Conn, error) {
	return dial(rw, static, peer, nil)
}

func dial(rw io.ReadWriter, static noise.DHKey, peer []byte, random io.Reader) (*Conn, error) {
	hs, err := noise.NewHandshakeState(config(true, static, peer, random))
	if err != nil {
		return nil, err
	}
	out, _, _, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	if err := writeMsg(rw, out); err != nil {
		return nil, err
	}
	msg, err := readMsg(rw)
	if err != nil {
		return nil, err
	}
	_, cs1, cs2, err := hs.ReadMessage(nil, msg)
	if err != nil {
		return nil, fmt.Errorf("webnoise: handshake: %w", err)
	}
	return &Conn{rw: rw, send: cs1, recv: cs2, peer: append([]byte(nil), peer...)}, nil
}

// WriteFrame encrypts and sends one frame. Safe for concurrent use.
func (c *Conn) WriteFrame(typ byte, payload []byte) error {
	if 1+len(payload)+16 > webproto.MaxNoiseMsg {
		return errors.New("webnoise: frame too large")
	}
	pt := make([]byte, 0, 1+len(payload))
	pt = append(pt, typ)
	pt = append(pt, payload...)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	ct, err := c.send.Encrypt(nil, nil, pt)
	if err != nil {
		return err
	}
	return writeMsg(c.rw, ct)
}

// ReadFrame receives and decrypts one frame. Not safe for concurrent use.
func (c *Conn) ReadFrame() (typ byte, payload []byte, err error) {
	ct, err := readMsg(c.rw)
	if err != nil {
		return 0, nil, err
	}
	pt, err := c.recv.Decrypt(nil, nil, ct)
	if err != nil {
		return 0, nil, fmt.Errorf("webnoise: %w", err)
	}
	if len(pt) == 0 {
		return 0, nil, errors.New("webnoise: empty frame")
	}
	return pt[0], pt[1:], nil
}

func writeMsg(w io.Writer, b []byte) error {
	if len(b) > webproto.MaxNoiseMsg {
		return errors.New("webnoise: message too large")
	}
	buf := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(buf, uint16(len(b)))
	copy(buf[2:], b)
	_, err := w.Write(buf)
	return err
}

func readMsg(r io.Reader) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	b := make([]byte, binary.BigEndian.Uint16(hdr[:]))
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}
