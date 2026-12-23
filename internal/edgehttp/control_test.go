package edgehttp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/relayproto"
	"tunn.sh/internal/store"
)

const testOrigin = "https://app.example"

type pairFixture struct {
	m        *mesh.Mesh
	reg      *pair.Registry
	room     string
	adminKey testDevice
	url      string
	host     string
}

type testDevice struct {
	pub     ed25519.PublicKey
	priv    ed25519.PrivateKey
	authKey string
	fp      string
}

func newTestDevice(t *testing.T) testDevice {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return testDevice{
		pub:     pub,
		priv:    priv,
		authKey: store.KeyString(pk),
		fp:      gossh.FingerprintSHA256(pk),
	}
}

func newPairFixture(t *testing.T, ipHeader string) *pairFixture {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	admin := newTestDevice(t)
	r, err := st.CreateRoom(admin.authKey)
	if err != nil {
		t.Fatal(err)
	}
	reg := pair.New()
	srv := httptest.NewServer(New(Config{
		Mesh:     m,
		Pair:     reg,
		Origins:  []string{testOrigin},
		Jump:     "tunn.sh",
		IPHeader: ipHeader,
	}).Handler())
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &pairFixture{
		m:        m,
		reg:      reg,
		room:     r.ID,
		adminKey: admin,
		url:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		host:     u.Host,
	}
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

type helloOpts struct {
	origin     string
	signOrigin string
	signHost   string
	token      string
	label      string
	clientIP   string
	tamperSig  bool
	msgType    string
}

// dialAndHello connects to /v1/pair, reads the challenge, and sends hello.
func dialAndHello(t *testing.T, ctx context.Context, f *pairFixture, dev testDevice, opts helloOpts) *websocket.Conn {
	t.Helper()
	origin := opts.origin
	if origin == "" {
		origin = testOrigin
	}
	signOrigin := opts.signOrigin
	if signOrigin == "" {
		signOrigin = origin
	}
	signHost := opts.signHost
	if signHost == "" {
		signHost = f.host
	}
	hdr := http.Header{"Origin": {origin}}
	if opts.clientIP != "" {
		hdr.Set("X-Real-IP", opts.clientIP)
	}
	c, resp, err := websocket.Dial(ctx, f.url+relayproto.PathPair, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial %s: %v (resp %v)", relayproto.PathPair, err, resp)
	}
	t.Cleanup(func() { c.CloseNow() })

	var ch relayproto.Msg
	if err := wsjson.Read(ctx, c, &ch); err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	if ch.Type != relayproto.TypeChallenge || len(ch.Nonce) != relayproto.NonceSize {
		t.Fatalf("unexpected challenge: %+v", ch)
	}

	sig := ed25519.Sign(dev.priv, relayproto.SignInMessage(ch.Nonce, signOrigin, signHost))
	if opts.tamperSig {
		sig[0] ^= 0xff
	}
	typ := opts.msgType
	if typ == "" {
		typ = relayproto.TypeHello
	}
	hello := relayproto.Msg{
		Type:  typ,
		Key:   dev.authKey,
		Sig:   sig,
		Token: opts.token,
		Label: opts.label,
	}
	if err := wsjson.Write(ctx, c, hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	return c
}

func readMsg(t *testing.T, ctx context.Context, c *websocket.Conn) relayproto.Msg {
	t.Helper()
	var m relayproto.Msg
	if err := wsjson.Read(ctx, c, &m); err != nil {
		t.Fatalf("read msg: %v", err)
	}
	return m
}

func expectErrorCode(t *testing.T, ctx context.Context, c *websocket.Conn, wantCode string) {
	t.Helper()
	m := readMsg(t, ctx, c)
	if m.Type != relayproto.TypeError || m.Code != wantCode {
		t.Fatalf("got %+v, want error code %q", m, wantCode)
	}
}

func expectClosed(t *testing.T, ctx context.Context, c *websocket.Conn) {
	t.Helper()
	var m relayproto.Msg
	if err := wsjson.Read(ctx, c, &m); err == nil {
		t.Fatalf("expected socket to close, got %+v", m)
	}
}

// expectClosedNormal asserts the peer completed the close handshake with a
// normal (1000) close frame, not just that the TCP connection went away.
func expectClosedNormal(t *testing.T, ctx context.Context, c *websocket.Conn) {
	t.Helper()
	var m relayproto.Msg
	err := wsjson.Read(ctx, c, &m)
	if err == nil {
		t.Fatalf("expected socket to close, got %+v", m)
	}
	if code := websocket.CloseStatus(err); code != websocket.StatusNormalClosure {
		t.Fatalf("close status = %v (err %v); want %v", code, err, websocket.StatusNormalClosure)
	}
}

func TestOriginAllowlist(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t, "")
	ctx := testCtx(t)

	for _, tc := range []struct {
		name   string
		origin string
	}{
		{"missing origin", ""},
		{"foreign origin", "https://evil.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hdr := http.Header{}
			if tc.origin != "" {
				hdr.Set("Origin", tc.origin)
			}
			_, resp, err := websocket.Dial(ctx, f.url+relayproto.PathPair, &websocket.DialOptions{HTTPHeader: hdr})
			if err == nil {
				t.Fatalf("origin %q accepted", tc.origin)
			}
			if resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("origin %q status: %v (err %v)", tc.origin, resp, err)
			}
		})
	}
}

func TestPairSignInValidation(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t, "")
	ctx := testCtx(t)

	app := newTestDevice(t)
	if _, err := f.m.EnrollDevice(f.room, app.authKey, "iphone"); err != nil {
		t.Fatal(err)
	}
	nodeOnly := newTestDevice(t)
	if _, err := f.m.AddNode(f.room, nodeOnly.authKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	stranger := newTestDevice(t)

	// Valid pre-paired device sign-in succeeds, receives welcome with jump, and closes.
	c := dialAndHello(t, ctx, f, app, helloOpts{})
	welcome := readMsg(t, ctx, c)
	if welcome.Type != relayproto.TypeWelcome || welcome.Room != f.room || welcome.Name != "iphone" || welcome.Jump != "tunn.sh" {
		t.Fatalf("welcome: %+v", welcome)
	}
	expectClosedNormal(t, ctx, c)

	cases := []struct {
		name string
		dev  testDevice
		opts helloOpts
		code string
	}{
		{"tampered signature", app, helloOpts{tamperSig: true}, relayproto.CodeDenied},
		{"wrong signed origin", app, helloOpts{signOrigin: "https://evil.example"}, relayproto.CodeDenied},
		{"wrong signed host", app, helloOpts{signHost: "evil.tunn.sh"}, relayproto.CodeDenied},
		{"non-hello message", app, helloOpts{msgType: "ping"}, relayproto.CodeBad},
		{"unknown key without token", stranger, helloOpts{}, relayproto.CodeDenied},
		{"node-only room key", nodeOnly, helloOpts{}, relayproto.CodeDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := dialAndHello(t, ctx, f, tc.dev, tc.opts)
			expectErrorCode(t, ctx, conn, tc.code)
		})
	}
}

func TestPairRoomRevoke(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t, "")
	ctx := testCtx(t)
	dev := newTestDevice(t)

	// Unknown key without a link: refused.
	expectErrorCode(t, ctx, dialAndHello(t, ctx, f, dev, helloOpts{label: "x"}), relayproto.CodeDenied)

	// Bad pairing token: rejected with CodePairing.
	expectErrorCode(t, ctx, dialAndHello(t, ctx, f, dev, helloOpts{token: "nope", label: "x"}), relayproto.CodePairing)

	// Denied by the admin: pending is sent, then CodePairing.
	denyLink := f.reg.Create(f.room, pair.KindDevice)
	cDeny := dialAndHello(t, ctx, f, dev, helloOpts{token: denyLink.Secret, label: "x"})
	pend := readMsg(t, ctx, cDeny)
	if pend.Type != relayproto.TypePending || pend.Fingerprint != dev.fp {
		t.Fatalf("pending on deny: %+v", pend)
	}
	denyLink.Deny()
	expectErrorCode(t, ctx, cDeny, relayproto.CodePairing)

	// Approved pairing: enrolls a device, sends welcome with jump, and closes.
	link := f.reg.Create(f.room, pair.KindDevice)
	cPair := dialAndHello(t, ctx, f, dev, helloOpts{token: link.Secret, label: "iPhone 16"})
	pend = readMsg(t, ctx, cPair)
	if pend.Type != relayproto.TypePending || pend.Fingerprint != dev.fp {
		t.Fatalf("pending: %+v", pend)
	}
	if err := link.Approve(func(c pair.Claim) (string, error) {
		dev, err := f.m.EnrollDevice(f.room, c.Key, c.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	welcome := readMsg(t, ctx, cPair)
	if welcome.Type != relayproto.TypeWelcome || welcome.Room != f.room || welcome.Name != "iphone-16" || welcome.Jump != "tunn.sh" {
		t.Fatalf("welcome: %+v", welcome)
	}
	expectClosed(t, ctx, cPair)

	// Stored key is a Device.
	res, ok, err := f.m.Store.Lookup(dev.authKey)
	if err != nil || !ok || !res.IsDevice() {
		t.Fatalf("stored device: ok=%v res=%+v err=%v", ok, res, err)
	}

	// Signing in again needs no token; welcome carries jump and the socket closes.
	cPair2 := dialAndHello(t, ctx, f, dev, helloOpts{})
	if w2 := readMsg(t, ctx, cPair2); w2.Type != relayproto.TypeWelcome || w2.Room != f.room || w2.Name != "iphone-16" || w2.Jump != "tunn.sh" {
		t.Fatalf("reconnect welcome: %+v", w2)
	}
	expectClosed(t, ctx, cPair2)

	// A revoked device can no longer sign in.
	if err := f.m.RemoveDevice(f.room, "iphone-16"); err != nil {
		t.Fatal(err)
	}
	expectErrorCode(t, ctx, dialAndHello(t, ctx, f, dev, helloOpts{}), relayproto.CodeDenied)
}

func TestPairingRateLimiter(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t, "X-Real-IP")
	ctx := testCtx(t)
	dev := newTestDevice(t)

	dialRateLimited := func(ip string) {
		t.Helper()
		hdr := http.Header{
			"Origin":    {testOrigin},
			"X-Real-IP": {ip},
		}
		_, resp, err := websocket.Dial(ctx, f.url+relayproto.PathPair, &websocket.DialOptions{HTTPHeader: hdr})
		if err == nil {
			t.Fatalf("ip %q: expected HTTP 429, got upgraded WebSocket", ip)
		}
		if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("ip %q: got resp %v (err %v), want status %d", ip, resp, err, http.StatusTooManyRequests)
		}
	}

	// 10 pairing attempts per minute from one IP are allowed (each fails with CodePairing).
	for i := range 10 {
		c := dialAndHello(t, ctx, f, dev, helloOpts{token: "bad", clientIP: "198.51.100.1"})
		m := readMsg(t, ctx, c)
		if m.Type != relayproto.TypeError || m.Code != relayproto.CodePairing {
			t.Fatalf("attempt %d: got %+v, want %q", i+1, m, relayproto.CodePairing)
		}
	}

	// The 11th attempt from the same IP is rejected pre-upgrade with HTTP 429.
	dialRateLimited("198.51.100.1")

	// A different IP has its own bucket and is not limited.
	expectErrorCode(t, ctx, dialAndHello(t, ctx, f, dev, helloOpts{token: "bad", clientIP: "198.51.100.2"}), relayproto.CodePairing)

	// IPv6 addresses in the same /64 share a bucket.
	for i := range 10 {
		ip := fmt.Sprintf("2001:db8:abcd:1234::%x", i+1)
		c := dialAndHello(t, ctx, f, dev, helloOpts{token: "bad", clientIP: ip})
		m := readMsg(t, ctx, c)
		if m.Type != relayproto.TypeError || m.Code != relayproto.CodePairing {
			t.Fatalf("ipv6 attempt %d (%s): got %+v, want %q", i+1, ip, m, relayproto.CodePairing)
		}
	}
	dialRateLimited("2001:db8:abcd:1234::ff")

	// A different IPv6 /64 has its own bucket and is not limited.
	expectErrorCode(t, ctx, dialAndHello(t, ctx, f, dev, helloOpts{token: "bad", clientIP: "2001:db8:abcd:1235::1"}), relayproto.CodePairing)
}
