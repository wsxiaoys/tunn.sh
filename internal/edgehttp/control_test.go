package edgehttp

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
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

func newTestP256Signer(t *testing.T, curve elliptic.Curve) (gossh.Signer, string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer, store.KeyString(signer.PublicKey()), gossh.FingerprintSHA256(signer.PublicKey())
}

func dialAndHelloWithSigner(t *testing.T, ctx context.Context, f *pairFixture, signer gossh.Signer, keyLine string, opts helloOpts, fullWireSig bool) *websocket.Conn {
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

	var sigBytes []byte
	if signer != nil {
		sig, err := signer.Sign(rand.Reader, relayproto.SignInMessage(ch.Nonce, signOrigin, signHost))
		if err != nil {
			t.Fatalf("sign challenge: %v", err)
		}
		if fullWireSig {
			sigBytes = gossh.Marshal(sig)
		} else {
			sigBytes = append([]byte(nil), sig.Blob...)
		}
		if opts.tamperSig {
			sigBytes[len(sigBytes)-1] ^= 0xff
		}
	}
	typ := opts.msgType
	if typ == "" {
		typ = relayproto.TypeHello
	}
	hello := relayproto.Msg{
		Type:  typ,
		Key:   keyLine,
		Sig:   sigBytes,
		Token: opts.token,
		Label: opts.label,
	}
	if err := wsjson.Write(ctx, c, hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	return c
}

func TestPairSignInECDSAP256AndInvalidKeys(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t, "X-Real-IP")
	ctx := testCtx(t)

	p256Signer, p256Key, p256FP := newTestP256Signer(t, elliptic.P256())
	otherP256, _, _ := newTestP256Signer(t, elliptic.P256())
	p384Signer, p384Key, _ := newTestP256Signer(t, elliptic.P384())
	p521Signer, p521Key, _ := newTestP256Signer(t, elliptic.P521())
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaSigner, err := gossh.NewSignerFromKey(rsaPriv)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey := store.KeyString(rsaSigner.PublicKey())

	// 1. Pair a new ecdsa-sha2-nistp256 device using standard ssh.Signature.Blob format.
	link := f.reg.Create(f.room, pair.KindDevice)
	cPair := dialAndHelloWithSigner(t, ctx, f, p256Signer, p256Key, helloOpts{token: link.Secret, label: "iPhone SE"}, false)
	pend := readMsg(t, ctx, cPair)
	if pend.Type != relayproto.TypePending || pend.Fingerprint != p256FP {
		t.Fatalf("pending = %+v, want fp %q", pend, p256FP)
	}
	if err := link.Approve(func(c pair.Claim) (string, error) {
		dev, err := f.m.EnrollDevice(f.room, c.Key, c.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	welcome := readMsg(t, ctx, cPair)
	if welcome.Type != relayproto.TypeWelcome || welcome.Room != f.room || welcome.Name != "iphone-se" || welcome.Jump != "tunn.sh" {
		t.Fatalf("welcome: %+v", welcome)
	}
	expectClosedNormal(t, ctx, cPair)

	// 2. Re-sign-in with paired P-256 device succeeds with both sig.Blob and full SSH wire signature.
	for _, fullWire := range []bool{false, true} {
		c := dialAndHelloWithSigner(t, ctx, f, p256Signer, p256Key, helloOpts{}, fullWire)
		w := readMsg(t, ctx, c)
		if w.Type != relayproto.TypeWelcome || w.Room != f.room || w.Name != "iphone-se" {
			t.Fatalf("re-signin (fullWire=%v): %+v", fullWire, w)
		}
		expectClosedNormal(t, ctx, c)
	}

	// 3. Reject invalid signatures, mismatched origin/host, wrong signer, unsupported curves/algos, and bad key syntax.
	rejectCases := []struct {
		name     string
		signer   gossh.Signer
		keyLine  string
		opts     helloOpts
		fullWire bool
	}{
		{"tampered_p256_blob_sig", p256Signer, p256Key, helloOpts{tamperSig: true}, false},
		{"tampered_p256_wire_sig", p256Signer, p256Key, helloOpts{tamperSig: true}, true},
		{"wrong_p256_signer", otherP256, p256Key, helloOpts{}, false},
		{"wrong_origin", p256Signer, p256Key, helloOpts{signOrigin: "https://evil.example"}, false},
		{"wrong_host", p256Signer, p256Key, helloOpts{signHost: "evil.tunn.sh"}, false},
		{"empty_sig", nil, p256Key, helloOpts{}, false},
		{"unsupported_p384_curve", p384Signer, p384Key, helloOpts{}, false},
		{"unsupported_p521_curve", p521Signer, p521Key, helloOpts{}, false},
		{"unsupported_rsa_key", rsaSigner, rsaKey, helloOpts{}, false},
		{"malformed_key_line", p256Signer, "ecdsa-sha2-nistp256 not-base64!!!", helloOpts{}, false},
	}
	for i, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.clientIP = fmt.Sprintf("198.51.100.%d", 10+i)
			c := dialAndHelloWithSigner(t, ctx, f, tc.signer, tc.keyLine, opts, tc.fullWire)
			expectErrorCode(t, ctx, c, relayproto.CodeDenied)
		})
	}

	// 4. Revoking the P-256 device immediately denies subsequent sign-in.
	if err := f.m.RemoveDevice(f.room, "iphone-se"); err != nil {
		t.Fatal(err)
	}
	expectErrorCode(t, ctx, dialAndHelloWithSigner(t, ctx, f, p256Signer, p256Key, helloOpts{clientIP: "198.51.100.99"}, false), relayproto.CodeDenied)
}

func TestOriginWildcardRejectsEmptyOrigin(t *testing.T) {
	t.Parallel()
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
	app := newTestDevice(t)
	if _, err := m.EnrollDevice(r.ID, app.authKey, "phone"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{
		Mesh:    m,
		Pair:    pair.New(),
		Origins: []string{"*"},
		Jump:    "tunn.sh",
	}).Handler())
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx := testCtx(t)

	// Wildcard Origins must still reject missing/empty Origin header with 403.
	for _, tc := range []struct {
		name string
		hdr  http.Header
	}{
		{"missing_origin_header", http.Header{}},
		{"empty_origin_header", http.Header{"Origin": {""}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, resp, err := websocket.Dial(ctx, wsURL+relayproto.PathPair, &websocket.DialOptions{HTTPHeader: tc.hdr})
			if err == nil {
				t.Fatalf("%s: expected 403, got upgraded WebSocket", tc.name)
			}
			if resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s: status = %v (err %v), want 403", tc.name, resp, err)
			}
		})
	}

	// Non-empty Origin succeeds when wildcard is configured.
	f := &pairFixture{m: m, room: r.ID, url: wsURL, host: u.Host}
	c := dialAndHello(t, ctx, f, app, helloOpts{origin: "https://any-client.example"})
	w := readMsg(t, ctx, c)
	if w.Type != relayproto.TypeWelcome || w.Room != r.ID || w.Name != "phone" {
		t.Fatalf("wildcard non-empty origin welcome = %+v", w)
	}
	expectClosedNormal(t, ctx, c)
}

func TestPairPostApprovalRoomAndRoleGuard(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t, "X-Real-IP")
	ctx := testCtx(t)

	// Create a second room to test cross-room enrollment mismatch during approval.
	otherAdmin := newTestDevice(t)
	otherRoom, err := f.m.Store.CreateRoom(otherAdmin.authKey)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("approved_into_wrong_room_rejected", func(t *testing.T) {
		dev := newTestDevice(t)
		link := f.reg.Create(f.room, pair.KindDevice)
		c := dialAndHello(t, ctx, f, dev, helloOpts{
			token:    link.Secret,
			label:    "cross-room",
			clientIP: "198.51.100.51",
		})
		pend := readMsg(t, ctx, c)
		if pend.Type != relayproto.TypePending || pend.Fingerprint != dev.fp {
			t.Fatalf("pending = %+v, want fp %q", pend, dev.fp)
		}
		if err := link.Approve(func(cl pair.Claim) (string, error) {
			enrolled, err := f.m.EnrollDevice(otherRoom.ID, cl.Key, cl.Label)
			return enrolled.Name, err
		}); err != nil {
			t.Fatalf("approve: %v", err)
		}
		expectErrorCode(t, ctx, c, relayproto.CodePairing)
		expectClosed(t, ctx, c)
	})

	t.Run("approved_as_node_not_device_rejected", func(t *testing.T) {
		dev := newTestDevice(t)
		link := f.reg.Create(f.room, pair.KindDevice)
		c := dialAndHello(t, ctx, f, dev, helloOpts{
			token:    link.Secret,
			label:    "rogue-node",
			clientIP: "198.51.100.52",
		})
		pend := readMsg(t, ctx, c)
		if pend.Type != relayproto.TypePending || pend.Fingerprint != dev.fp {
			t.Fatalf("pending = %+v, want fp %q", pend, dev.fp)
		}
		if err := link.Approve(func(cl pair.Claim) (string, error) {
			n, err := f.m.AddNode(f.room, cl.Key, "rogue-node")
			return n.Name, err
		}); err != nil {
			t.Fatalf("approve: %v", err)
		}
		expectErrorCode(t, ctx, c, relayproto.CodePairing)
		expectClosed(t, ctx, c)
	})
}
