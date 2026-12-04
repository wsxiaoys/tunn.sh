package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/relayproto"
	"tunn.sh/internal/store"
)

const testOrigin = "https://app.example"

type controlFixture struct {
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

func newControlFixture(t *testing.T, ipHeader string) *controlFixture {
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
	return &controlFixture{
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

// dialAndHello connects to /v1/control, reads the challenge, and sends hello.
func dialAndHello(t *testing.T, ctx context.Context, f *controlFixture, dev testDevice, opts helloOpts) *websocket.Conn {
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
	c, resp, err := websocket.Dial(ctx, f.url+relayproto.PathControl, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial %s: %v (resp %v)", relayproto.PathControl, err, resp)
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

// connectFakeNode connects a minimal yamux node to m and advertises its metadata.
func connectFakeNode(t *testing.T, m *mesh.Mesh, key string, streams []string) string {
	t.Helper()
	hkPubRaw, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hkPub, err := gossh.NewPublicKey(hkPubRaw)
	if err != nil {
		t.Fatal(err)
	}
	hkStr := store.KeyString(hkPub)

	a, b := net.Pipe()
	go m.Serve(a, key, "")
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := proto.NewConn(st)
	if err := ctrl.Send(proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		HostKey:  hkStr,
		Streams:  streams,
	}); err != nil {
		t.Fatal(err)
	}
	w, err := ctrl.Recv()
	if err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("node welcome: %+v %v", w, err)
	}
	return hkStr
}

func TestOriginAllowlist(t *testing.T) {
	f := newControlFixture(t, "")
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
			_, resp, err := websocket.Dial(ctx, f.url+relayproto.PathControl, &websocket.DialOptions{HTTPHeader: hdr})
			if err == nil {
				t.Fatalf("origin %q accepted", tc.origin)
			}
			if resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("origin %q status: %v (err %v)", tc.origin, resp, err)
			}
		})
	}
}

func TestControlSignInValidation(t *testing.T) {
	f := newControlFixture(t, "")
	ctx := testCtx(t)

	app := newTestDevice(t)
	if _, err := f.m.AddDevice(f.room, app.authKey, "iphone"); err != nil {
		t.Fatal(err)
	}
	stranger := newTestDevice(t)

	// Valid pre-paired app sign-in succeeds and receives welcome + room snapshot.
	c := dialAndHello(t, ctx, f, app, helloOpts{})
	welcome := readMsg(t, ctx, c)
	if welcome.Type != relayproto.TypeWelcome || welcome.Room != f.room || welcome.Name != "iphone" {
		t.Fatalf("welcome: %+v", welcome)
	}
	snap := readMsg(t, ctx, c)
	if snap.Type != relayproto.TypeRoom || snap.Room != f.room || snap.Me == nil || snap.Me.Name != "iphone" || snap.Jump != "tunn.sh" {
		t.Fatalf("snapshot: %+v", snap)
	}
	_ = c.CloseNow()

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
		{"non-app room key", f.adminKey, helloOpts{}, relayproto.CodeDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := dialAndHello(t, ctx, f, tc.dev, tc.opts)
			expectErrorCode(t, ctx, conn, tc.code)
		})
	}
}

func TestPairRoomRevoke(t *testing.T) {
	f := newControlFixture(t, "")
	ctx := testCtx(t)
	dev := newTestDevice(t)

	// Unknown key without a link: refused.
	expectErrorCode(t, ctx, dialAndHello(t, ctx, f, dev, helloOpts{label: "x"}), relayproto.CodeDenied)

	// Bad pairing token: rejected with CodePairing.
	expectErrorCode(t, ctx, dialAndHello(t, ctx, f, dev, helloOpts{token: "nope", label: "x"}), relayproto.CodePairing)

	// Denied by the admin: pending is sent, then CodePairing.
	denyLink := f.reg.Create(f.room, pair.KindDevice)
	go func() {
		for !denyLink.Done() {
			if _, ok := denyLink.Pending(); ok {
				denyLink.Deny()
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	cDeny := dialAndHello(t, ctx, f, dev, helloOpts{token: denyLink.Secret, label: "x"})
	pend := readMsg(t, ctx, cDeny)
	if pend.Type != relayproto.TypePending || pend.Fingerprint != dev.fp {
		t.Fatalf("pending on deny: %+v", pend)
	}
	expectErrorCode(t, ctx, cDeny, relayproto.CodePairing)

	// Approved pairing: creates a store.KindApp member and enters the room stream.
	link := f.reg.Create(f.room, pair.KindDevice)
	go func() {
		for !link.Done() {
			if _, ok := link.Pending(); ok {
				_ = link.Approve(func(c pair.Claim) (string, error) {
					mem, err := f.m.AddDevice(f.room, c.Key, c.Label)
					return mem.Name, err
				})
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	ctl := dialAndHello(t, ctx, f, dev, helloOpts{token: link.Secret, label: "iPhone 16"})
	pend = readMsg(t, ctx, ctl)
	if pend.Type != relayproto.TypePending || pend.Fingerprint != dev.fp {
		t.Fatalf("pending: %+v", pend)
	}
	welcome := readMsg(t, ctx, ctl)
	if welcome.Type != relayproto.TypeWelcome || welcome.Room != f.room || welcome.Name != "iphone-16" {
		t.Fatalf("welcome: %+v", welcome)
	}
	snap := readMsg(t, ctx, ctl)
	if snap.Type != relayproto.TypeRoom || snap.Room != f.room || snap.Me == nil || snap.Me.Name != "iphone-16" || snap.Jump != "tunn.sh" || len(snap.Nodes) != 0 {
		t.Fatalf("first snapshot: %+v", snap)
	}

	// Stored member is KindApp.
	_, storedMem, ok, err := f.m.Store.Lookup(dev.authKey)
	if err != nil || !ok || storedMem.Kind != store.KindApp {
		t.Fatalf("stored member: ok=%v mem=%+v err=%v", ok, storedMem, err)
	}

	// A node is added, then comes online: pushed with its metadata and jump host.
	nodeDev := newTestDevice(t)
	if _, err := f.m.AddMember(f.room, nodeDev.authKey, "tinybox", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	for {
		snap = readMsg(t, ctx, ctl)
		if snap.Type == relayproto.TypeRoom && len(snap.Nodes) == 1 && !snap.Nodes[0].Online {
			if snap.Jump != "tunn.sh" || snap.Nodes[0].Name != "tinybox" {
				t.Fatalf("offline node snapshot: %+v", snap)
			}
			break
		}
	}
	hk := connectFakeNode(t, f.m, nodeDev.authKey, []string{"ssh"})
	for {
		snap = readMsg(t, ctx, ctl)
		if snap.Type == relayproto.TypeRoom && len(snap.Nodes) == 1 && snap.Nodes[0].Online {
			n := snap.Nodes[0]
			if n.Name != "tinybox" || n.HostKey != hk || n.Platform != "linux/amd64" || snap.Jump != "tunn.sh" {
				t.Fatalf("online node snapshot: %+v", snap)
			}
			break
		}
	}

	// Signing in again needs no token.
	ctl2 := dialAndHello(t, ctx, f, dev, helloOpts{})
	if w2 := readMsg(t, ctx, ctl2); w2.Type != relayproto.TypeWelcome || w2.Room != f.room || w2.Name != "iphone-16" {
		t.Fatalf("reconnect welcome: %+v", w2)
	}
	_ = readMsg(t, ctx, ctl2) // initial snapshot
	if on, _ := f.m.DeviceSeen(dev.authKey); !on {
		t.Fatal("device not shown as connected")
	}

	// Revocation closes every open control socket of the device.
	if err := f.m.RemoveMember(f.room, "iphone-16"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*websocket.Conn{ctl, ctl2} {
		for {
			var m relayproto.Msg
			err := wsjson.Read(ctx, c, &m)
			if err != nil {
				break
			}
			if m.Type == relayproto.TypeError {
				if m.Code != relayproto.CodeRevoked {
					t.Fatalf("unexpected error on revoke: %+v", m)
				}
				break
			}
		}
	}

	// A revoked device can no longer sign in.
	expectErrorCode(t, ctx, dialAndHello(t, ctx, f, dev, helloOpts{}), relayproto.CodeDenied)
}

func TestPairingRateLimiter(t *testing.T) {
	f := newControlFixture(t, "X-Real-IP")
	ctx := testCtx(t)
	dev := newTestDevice(t)

	// 10 pairing attempts per minute from one IP are allowed (each fails with CodePairing).
	for i := range 10 {
		c := dialAndHello(t, ctx, f, dev, helloOpts{token: "bad", clientIP: "198.51.100.1"})
		m := readMsg(t, ctx, c)
		if m.Type != relayproto.TypeError || m.Code != relayproto.CodePairing {
			t.Fatalf("attempt %d: got %+v, want %q", i+1, m, relayproto.CodePairing)
		}
	}

	// The 11th attempt from the same IP is rate-limited.
	expectErrorCode(t, ctx, dialAndHello(t, ctx, f, dev, helloOpts{token: "bad", clientIP: "198.51.100.1"}), relayproto.CodeLimited)

	// A different IP has its own bucket and is not limited.
	expectErrorCode(t, ctx, dialAndHello(t, ctx, f, dev, helloOpts{token: "bad", clientIP: "198.51.100.2"}), relayproto.CodePairing)
}
