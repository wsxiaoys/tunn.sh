package tnet

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/relayproto"
)

const (
	defaultPairingRelay = "wss://tunn.sh"
	pairingAppHost      = "app.tunn.sh"
)

// ErrNotPaired is returned by room operations when the Client was opened
// without a Signer and no persisted state (or after Logout) and has not been
// paired yet.
var ErrNotPaired = errors.New("tnet: client not paired")

// PairError is returned by Client.Pair when the relay rejects pairing with a
// structured protocol error.
type PairError struct {
	Code    string
	Message string
}

func (e *PairError) Error() string {
	if e == nil {
		return ""
	}
	switch {
	case e.Code != "" && e.Message != "":
		return fmt.Sprintf("tnet: pair %s: %s", e.Code, e.Message)
	case e.Message != "":
		return fmt.Sprintf("tnet: pair: %s", e.Message)
	case e.Code != "":
		return fmt.Sprintf("tnet: pair %s", e.Code)
	default:
		return "tnet: pair failed"
	}
}

// PairOptions configures a Client.Pair handshake.
type PairOptions struct {
	// Link is the pairing link shown by `ssh tunn.sh`, e.g.
	// "https://app.tunn.sh/#t=<secret>[&relay=<ws-url>]".
	Link string
	// Label is the suggested device name shown in the room's approval prompt.
	// When empty, Pair falls back to Status.Self, os.Hostname(), and runtime.GOOS.
	Label string
	// OnPending is invoked if the relay places the pairing request in pending
	// state awaiting room approval, receiving the device key's SHA256 fingerprint.
	OnPending func(fingerprint string)
}

type pairOp struct {
	cancel context.CancelFunc
	gen    uint64
}

type parsedPairingLink struct {
	secret            string
	origin            string
	pairURL           string
	relayHost         string
	explicitRelayHost string
}

func parsePairingLink(raw string) (parsedPairingLink, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return parsedPairingLink{}, errors.New("tnet: pairing link is empty")
	}
	u, err := url.Parse(text)
	if err != nil {
		return parsedPairingLink{}, fmt.Errorf("tnet: invalid pairing link: %w", err)
	}
	if u.Scheme != "https" ||
		strings.ToLower(u.Hostname()) != pairingAppHost ||
		(u.Path != "" && u.Path != "/") {
		return parsedPairingLink{}, errors.New("tnet: invalid pairing link: expected https://app.tunn.sh/#t=...")
	}

	frag, err := url.ParseQuery(u.Fragment)
	if err != nil {
		return parsedPairingLink{}, fmt.Errorf("tnet: malformed pairing link fragment: %w", err)
	}
	secret := strings.TrimSpace(frag.Get("t"))
	if secret == "" {
		return parsedPairingLink{}, errors.New("tnet: pairing link missing token")
	}

	relayRaw := strings.TrimSpace(frag.Get("relay"))
	explicitRelay := relayRaw != ""
	if !explicitRelay {
		relayRaw = defaultPairingRelay
	}
	pairURL, relayHost, relayHostname, err := parsePairRelayURL(relayRaw)
	if err != nil {
		return parsedPairingLink{}, err
	}
	var explicitRelayHost string
	if explicitRelay {
		explicitRelayHost = relayHostname
	}

	return parsedPairingLink{
		secret:            secret,
		origin:            pairingOrigin(u),
		pairURL:           pairURL,
		relayHost:         relayHost,
		explicitRelayHost: explicitRelayHost,
	}, nil
}

func pairingOrigin(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if port != "" && port != "443" {
		return fmt.Sprintf("https://%s:%s", host, port)
	}
	return "https://" + host
}

func parsePairRelayURL(relay string) (pairURL, relayHost, relayHostname string, err error) {
	ru, err := url.Parse(relay)
	if err != nil || (ru.Scheme != "ws" && ru.Scheme != "wss") || ru.Hostname() == "" {
		return "", "", "", errors.New("tnet: pairing link names an invalid relay (expected ws:// or wss://)")
	}
	base := strings.TrimRight(relay, "/")
	full := base + relayproto.PathPair
	pu, err := url.Parse(full)
	if err != nil {
		return "", "", "", fmt.Errorf("tnet: invalid pairing relay URL: %w", err)
	}
	relayHost = wsHostHeader(pu)
	pu.Host = relayHost
	return pu.String(), relayHost, pu.Hostname(), nil
}

func wsHostHeader(u *url.URL) string {
	host := u.Hostname()
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	defaultPort := "80"
	if u.Scheme == "wss" || u.Scheme == "https" {
		defaultPort = "443"
	}
	if port := u.Port(); port != "" && port != defaultPort {
		return host + ":" + port
	}
	return host
}

// Paired reports whether the client currently holds a paired identity.
func (c *Client) Paired() bool {
	c.mu.RLock()
	p := c.paired
	c.mu.RUnlock()
	return p
}

// Pair executes the relay `/v1/pair` WebSocket pairing handshake using opts.Link,
// persists the resulting state to Config.Store / Config.Dir when configured,
// and activates the paired identity on this Client.
func (c *Client) Pair(ctx context.Context, opts PairOptions) (Status, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Status{}, err
		}
	}
	if c.ctx.Err() != nil {
		return Status{}, ErrClosed
	}

	link, err := parsePairingLink(opts.Link)
	if err != nil {
		return Status{}, err
	}

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	pairCtx, cancel := context.WithCancel(baseCtx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()

	c.mu.Lock()
	if c.closed || c.ctx.Err() != nil {
		c.mu.Unlock()
		return Status{}, ErrClosed
	}
	if c.activePair != nil {
		c.mu.Unlock()
		return Status{}, errors.New("tnet: pairing already in progress")
	}
	startGen := c.authGen
	signer := c.signer
	privPEM := c.privateKeyPEM
	defaultLabel := c.status.Self
	existingRelay := c.relay
	op := &pairOp{cancel: cancel, gen: startGen}
	c.activePair = op
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.activePair == op {
			c.activePair = nil
		}
		c.mu.Unlock()
	}()

	if signer == nil {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return Status{}, fmt.Errorf("tnet: generate ed25519 key: %w", err)
		}
		signer, err = ssh.NewSignerFromKey(priv)
		if err != nil {
			return Status{}, fmt.Errorf("tnet: build signer: %w", err)
		}
		privPEM, err = encodeEd25519PrivateKeyPEM(priv)
		if err != nil {
			return Status{}, err
		}
	}

	label := resolvePairLabel(opts.Label, defaultLabel)

	dialer := &net.Dialer{
		Timeout:  15 * time.Second,
		Control:  c.socketControl,
		Resolver: c.directResolver(),
	}
	tr := &http.Transport{
		DialContext:       dialer.DialContext,
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()

	wsConn, _, err := websocket.Dial(pairCtx, link.pairURL, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: tr},
		HTTPHeader: http.Header{"Origin": {link.origin}},
	})
	if err != nil {
		return Status{}, c.pairErr(ctx, fmt.Errorf("tnet: dial pair relay: %w", err))
	}
	defer wsConn.CloseNow()

	var ch relayproto.Msg
	if err := wsjson.Read(pairCtx, wsConn, &ch); err != nil {
		return Status{}, c.pairErr(ctx, err)
	}
	if ch.Type != relayproto.TypeChallenge || len(ch.Nonce) == 0 {
		return Status{}, fmt.Errorf("tnet: unexpected pair challenge: type=%q nonce_len=%d", ch.Type, len(ch.Nonce))
	}

	signMsg := relayproto.SignInMessage(ch.Nonce, link.origin, link.relayHost)
	sig, err := signer.Sign(rand.Reader, signMsg)
	if err != nil {
		return Status{}, fmt.Errorf("tnet: sign pair challenge: %w", err)
	}

	hello := relayproto.Msg{
		Type:  relayproto.TypeHello,
		Key:   strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))),
		Sig:   sig.Blob,
		Token: link.secret,
		Label: label,
	}
	if err := wsjson.Write(pairCtx, wsConn, hello); err != nil {
		return Status{}, c.pairErr(ctx, err)
	}

	var welcome relayproto.Msg
	for {
		var m relayproto.Msg
		if err := wsjson.Read(pairCtx, wsConn, &m); err != nil {
			return Status{}, c.pairErr(ctx, err)
		}
		switch m.Type {
		case relayproto.TypePending:
			if opts.OnPending != nil {
				opts.OnPending(m.Fingerprint)
			}
		case relayproto.TypeWelcome:
			welcome = m
			goto gotWelcome
		case relayproto.TypeError:
			return Status{}, &PairError{
				Code:    m.Code,
				Message: m.Error,
			}
		}
	}

gotWelcome:
	_ = wsConn.Close(websocket.StatusNormalClosure, "")

	newRelay := strings.TrimSpace(welcome.Jump)
	if newRelay == "" && !c.explicitRelay && link.explicitRelayHost != "" {
		newRelay = link.explicitRelayHost
	}
	if newRelay == "" {
		newRelay = existingRelay
	}
	if newRelay == "" {
		newRelay = defaultRelay
	}

	c.storeMu.Lock()

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		c.storeMu.Unlock()
		return Status{}, ErrClosed
	}
	if c.authGen != startGen || pairCtx.Err() != nil {
		c.mu.RUnlock()
		c.storeMu.Unlock()
		return Status{}, c.pairErr(ctx, context.Canceled)
	}
	newHostKey := c.hostKey
	newHostKeyPin := c.hostKeyPin
	newHostKeyLine := c.hostKeyLine
	if newRelay != c.relay && !c.explicitHostKeyPin {
		newHostKey = nil
		newHostKeyPin = ""
		newHostKeyLine = ""
	}
	c.mu.RUnlock()

	if c.store != nil && privPEM != "" {
		data, err := marshalPersistedState(persistedState{
			PrivateKeyPEM: privPEM,
			Relay:         newRelay,
			Room:          welcome.Room,
			DeviceName:    welcome.Name,
			HostKeyPin:    newHostKeyLine,
		})
		if err != nil {
			c.storeMu.Unlock()
			return Status{}, err
		}
		if err := c.store.Save(pairCtx, data); err != nil {
			c.storeMu.Unlock()
			return Status{}, c.pairErr(ctx, fmt.Errorf("tnet: save state: %w", err))
		}
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.storeMu.Unlock()
		return Status{}, ErrClosed
	}
	if c.authGen != startGen {
		c.mu.Unlock()
		c.storeMu.Unlock()
		return Status{}, c.pairErr(ctx, context.Canceled)
	}
	c.signer = signer
	c.privateKeyPEM = privPEM
	c.relay = newRelay
	c.hostKey = newHostKey
	c.hostKeyPin = newHostKeyPin
	c.hostKeyLine = newHostKeyLine

	c.degradedRelays.Clear()
	d := c.newDialer(newRelay, signer, newHostKey, newHostKeyPin)
	c.dialer = d
	c.nodeDialer = d
	c.dialExitFn = d.DialExit
	c.dialExitPeerRelayFn = d.DialExitPeerRelay
	c.dialExitDirectFn = d.DialExitDirect
	oldNodePool := c.nodePool
	c.nodePool = exitdial.NewNodePool(exitdial.NodePoolConfig{Dialer: &clientNodeDialer{c: c}})
	c.nodes = nil
	c.status = Status{
		Relay: newRelay,
		Room:  welcome.Room,
		Self:  welcome.Name,
	}
	c.paired = true
	c.authGen++
	if c.activePair == op {
		c.activePair = nil
	}
	oldPairCancel := c.pairCancel
	c.pairCtx, c.pairCancel = context.WithCancel(c.ctx)
	oldProxies := c.takeProxiesLocked()
	st := c.status
	c.mu.Unlock()

	c.storeMu.Unlock()

	if oldPairCancel != nil {
		oldPairCancel()
	}
	for _, p := range oldProxies {
		_ = p.Close()
	}
	c.pool.Reset()
	if oldNodePool != nil {
		oldNodePool.Close()
	}
	return st, nil
}

// Logout deletes any persisted state from Config.Store / Config.Dir, closes
// active proxies, drops active relay and node pools, and transitions the
// Client back to unpaired state.
func (c *Client) Logout(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if c.ctx.Err() != nil {
		return ErrClosed
	}

	c.storeMu.Lock()

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		c.storeMu.Unlock()
		return ErrClosed
	}
	c.mu.RUnlock()

	if c.store != nil {
		delCtx := ctx
		if delCtx == nil {
			delCtx = c.ctx
		}
		if err := c.store.Delete(delCtx); err != nil {
			c.storeMu.Unlock()
			return fmt.Errorf("tnet: delete state: %w", err)
		}
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.storeMu.Unlock()
		return ErrClosed
	}
	c.signer = nil
	c.privateKeyPEM = ""
	if !c.explicitHostKeyPin {
		c.hostKey = nil
		c.hostKeyPin = ""
		c.hostKeyLine = ""
	}
	c.degradedRelays.Clear()
	d := c.newDialer(c.relay, nil, c.hostKey, c.hostKeyPin)
	c.dialer = d
	c.nodeDialer = d
	c.dialExitFn = d.DialExit
	c.dialExitPeerRelayFn = d.DialExitPeerRelay
	c.dialExitDirectFn = d.DialExitDirect
	oldNodePool := c.nodePool
	c.nodePool = exitdial.NewNodePool(exitdial.NodePoolConfig{Dialer: &clientNodeDialer{c: c}})
	c.paired = false
	c.authGen++
	var oldActivePairCancel context.CancelFunc
	if c.activePair != nil {
		oldActivePairCancel = c.activePair.cancel
		c.activePair = nil
	}
	oldPairCancel := c.pairCancel
	c.pairCancel = nil
	c.pairCtx = nil
	oldProxies := c.takeProxiesLocked()
	c.nodes = nil
	c.status = Status{
		Relay: c.relay,
	}
	c.mu.Unlock()

	c.storeMu.Unlock()

	if oldActivePairCancel != nil {
		oldActivePairCancel()
	}
	if oldPairCancel != nil {
		oldPairCancel()
	}
	for _, p := range oldProxies {
		_ = p.Close()
	}
	c.pool.Reset()
	if oldNodePool != nil {
		oldNodePool.Close()
	}
	return nil
}

func (c *Client) pairErr(callerCtx context.Context, err error) error {
	if callerCtx != nil && callerCtx.Err() != nil {
		return callerCtx.Err()
	}
	if c.ctx.Err() != nil {
		return ErrClosed
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return err
}

func resolvePairLabel(explicit, fallbackSelf string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if s := strings.TrimSpace(fallbackSelf); s != "" {
		return s
	}
	if h, err := os.Hostname(); err == nil {
		if s := strings.TrimSpace(h); s != "" {
			return s
		}
	}
	return runtime.GOOS
}
