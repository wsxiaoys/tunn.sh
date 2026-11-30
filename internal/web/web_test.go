package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/webclient"
	"tunn.sh/internal/webnoise"
	"tunn.sh/internal/webproto"
)

const origin = "https://app.example"

type fixture struct {
	m    *mesh.Mesh
	reg  *pair.Registry
	room string
	url  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, _ := store.Open("")
	m := mesh.New(st)
	r, err := st.CreateRoom(sshKey(t))
	if err != nil {
		t.Fatal(err)
	}
	reg := pair.New()
	srv := httptest.NewServer(New(Config{Mesh: m, Pair: reg, Origins: []string{origin}, Jump: "tunn.sh"}).Handler())
	t.Cleanup(srv.Close)
	return &fixture{m: m, reg: reg, room: r.ID, url: "ws" + strings.TrimPrefix(srv.URL, "http")}
}

func sshKey(t *testing.T) string {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	pk, _ := gossh.NewPublicKey(pub)
	return store.KeyString(pk)
}

func (f *fixture) device() webclient.Device {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	return webclient.Device{Key: priv, Relay: f.url, Origin: origin}
}

// pairDevice pairs d, approving like the TUI does.
func (f *fixture) pairDevice(t *testing.T, d webclient.Device, label string) *webclient.Control {
	t.Helper()
	l := f.reg.Create(f.room, pair.KindDevice)
	go func() {
		for !l.Done() {
			if c, ok := l.Pending(); ok {
				_ = l.Approve(func(c pair.Claim) (string, error) {
					mem, err := f.m.AddDevice(f.room, c.Key, c.Label)
					return mem.Name, err
				})
				_ = c
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	ctl, err := d.Connect(ctx(t), l.Secret, label, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ctl
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

// node is a fake node: a yamux tunnel served by the mesh, whose web streams
// end in an echoing Noise responder with host key hk.
type node struct {
	sess *yamux.Session
	hk   ed25519.PrivateKey
}

func connectNode(t *testing.T, m *mesh.Mesh, key string, streams []string) *node {
	t.Helper()
	_, hk, _ := ed25519.GenerateKey(rand.Reader)
	a, b := net.Pipe()
	go m.Serve(a, key, "")
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, _ := yamux.Client(b, cfg)
	st, _ := sess.OpenStream()
	ctrl := proto.NewConn(st)
	hkPub, _ := gossh.NewPublicKey(hk.Public())
	ctrl.Send(proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64", HostKey: store.KeyString(hkPub), Streams: streams})
	w, err := ctrl.Recv()
	if err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("welcome: %+v %v", w, err)
	}
	authorized := func(lines []string) map[string]bool {
		out := map[string]bool{}
		for _, l := range lines {
			pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(l))
			if err == nil {
				if x, err := webnoise.X25519FromSSH(pk); err == nil {
					out[string(x)] = true
				}
			}
		}
		return out
	}
	var keys atomic.Pointer[map[string]bool]
	k0 := authorized(w.AuthorizedKeys)
	keys.Store(&k0)
	go func() {
		for {
			m, err := ctrl.Recv()
			if err != nil {
				return
			}
			if m.Type == proto.TypeKeys {
				k := authorized(m.AuthorizedKeys)
				keys.Store(&k)
			}
		}
	}()
	nk, _ := webnoise.Keypair(hk)
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				h, err := proto.ReadStreamHeader(st)
				if err != nil || h.Kind != proto.StreamWeb {
					return
				}
				c, err := webnoise.Accept(st, nk, func(p []byte) bool { return (*keys.Load())[string(p)] })
				if err != nil {
					return
				}
				serveFakeWeb(c)
			}()
		}
	}()
	t.Cleanup(func() { sess.Close() })
	return &node{sess: sess, hk: hk}
}

// serveFakeWeb is the node half of the web protocol, minimally: it accepts the
// nested yamux session every browser opens (FrameMux) and echoes FrameData on
// each stream, so a test client sees its frames come back.
func serveFakeWeb(c *webnoise.Conn) {
	typ, _, err := c.ReadFrame()
	if err != nil || typ != webproto.FrameMux {
		return
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = false
	sess, err := yamux.Server(&webproto.ByteStream{FC: c}, cfg)
	if err != nil {
		return
	}
	defer sess.Close()
	for {
		st, err := sess.Accept()
		if err != nil {
			return
		}
		go func() {
			defer st.Close()
			fc := &webproto.StreamFrames{RW: st}
			for {
				typ, p, err := fc.ReadFrame()
				if err != nil {
					return
				}
				if typ == webproto.FrameData {
					_ = fc.WriteFrame(webproto.FrameData, append([]byte("echo:"), p...))
				}
			}
		}()
	}
}

func TestPairRoomRevoke(t *testing.T) {
	f := newFixture(t)
	d := f.device()

	// Unknown key without a link: refused.
	if _, err := d.Connect(ctx(t), "", "x", nil); !isCode(err, webproto.CodeDenied) {
		t.Fatalf("unpaired: %v", err)
	}
	// Bad link.
	if _, err := d.Connect(ctx(t), "nope", "x", nil); !isCode(err, webproto.CodePairing) {
		t.Fatalf("bad token: %v", err)
	}
	// Denied by the admin.
	l := f.reg.Create(f.room, pair.KindDevice)
	go func() {
		for {
			if _, ok := l.Pending(); ok {
				l.Deny()
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	if _, err := d.Connect(ctx(t), l.Secret, "x", nil); !isCode(err, webproto.CodePairing) {
		t.Fatalf("denied: %v", err)
	}

	ctl := f.pairDevice(t, d, "Chrome macOS")
	if ctl.Room != f.room || ctl.Name != "chrome-macos" {
		t.Fatalf("welcome: %+v", ctl)
	}
	snap, err := ctl.Next(ctx(t))
	if err != nil || snap.Room != f.room || snap.Me.Name != "chrome-macos" || len(snap.Nodes) != 0 {
		t.Fatalf("first snapshot: %+v %v", snap, err)
	}

	// A node comes online: pushed with its metadata.
	nk := sshKey(t)
	f.m.AddMember(f.room, nk, "tinybox", store.Access{Node: true})
	for {
		snap, err = ctl.Next(ctx(t))
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.Nodes) == 1 && !snap.Nodes[0].Online {
			break
		}
	}
	connectNode(t, f.m, nk, []string{"ssh", "web"})
	for {
		snap, err = ctl.Next(ctx(t))
		if err != nil {
			t.Fatal(err)
		}
		if n := snap.Nodes[0]; n.Online {
			if n.Name != "tinybox" || n.HostKey == "" {
				t.Fatalf("node: %+v", n)
			}
			break
		}
	}

	// Signing in again needs no link.
	ctl2, err := d.Connect(ctx(t), "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if on, _ := f.m.DeviceSeen(d.AuthorizedKey()); !on {
		t.Fatal("device not shown as connected")
	}

	// A signature for another origin is refused (the page's origin is signed).
	other := d
	other.Origin = "https://evil.example"
	if _, err := other.Connect(ctx(t), "", "", nil); err == nil {
		t.Fatal("foreign origin accepted")
	}

	// Revocation closes every socket of the device.
	if err := f.m.RemoveMember(f.room, "chrome-macos"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*webclient.Control{ctl, ctl2} {
		for {
			if _, err := c.Next(ctx(t)); err != nil {
				break
			}
		}
	}
	if _, err := d.Connect(ctx(t), "", "", nil); !isCode(err, webproto.CodeDenied) {
		t.Fatalf("revoked sign-in: %v", err)
	}
}

func TestTerminalRelay(t *testing.T) {
	f := newFixture(t)
	d := f.device()
	f.pairDevice(t, d, "firefox-linux").Close()

	nk, old := sshKey(t), sshKey(t)
	f.m.AddMember(f.room, nk, "tinybox", store.Access{Node: true})
	f.m.AddMember(f.room, old, "oldbox", store.Access{Node: true})
	n := connectNode(t, f.m, nk, []string{"ssh", "web"})
	connectNode(t, f.m, old, []string{"ssh"})
	hk, _ := gossh.NewPublicKey(n.hk.Public())

	term, err := d.Open(ctx(t), "tinybox", store.KeyString(hk), webproto.Size{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	term.WriteFrame(webproto.FrameData, []byte("hi"))
	if f := <-term.Frames; f.Type != webproto.FrameData || string(f.Payload) != "echo:hi" {
		t.Fatalf("echo: %+v", f)
	}

	// Pinned key mismatch: the handshake fails.
	wrong, _ := gossh.NewPublicKey(f.device().Key.Public())
	if _, err := d.Open(ctx(t), "tinybox", store.KeyString(wrong), webproto.Size{Cols: 80, Rows: 24}); err == nil {
		t.Fatal("wrong pinned key accepted")
	}
	// Old client, unknown node, stranger.
	if _, err := d.Open(ctx(t), "oldbox", store.KeyString(hk), webproto.Size{Cols: 80, Rows: 24}); !isCode(err, webproto.CodeOutdated) {
		t.Fatalf("old node: %v", err)
	}
	if _, err := d.Open(ctx(t), "nope", store.KeyString(hk), webproto.Size{Cols: 80, Rows: 24}); !isCode(err, webproto.CodeDenied) {
		t.Fatalf("unknown node: %v", err)
	}
	if _, err := f.device().Open(ctx(t), "tinybox", store.KeyString(hk), webproto.Size{Cols: 80, Rows: 24}); !isCode(err, webproto.CodeDenied) {
		t.Fatalf("stranger: %v", err)
	}

	// Revoking the device cuts its live terminal.
	f.m.RemoveMember(f.room, "firefox-linux")
	select {
	case _, open := <-term.Frames:
		if open {
			t.Fatal("unexpected frame")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("terminal still open after revocation")
	}
}

func TestOriginAllowlist(t *testing.T) {
	f := newFixture(t)
	d := f.device()
	d.Origin = "https://evil.example"
	if _, err := d.Connect(ctx(t), "", "", nil); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("foreign origin: %v", err)
	}
}

// TestRootByHost: the apex gets the landing page, any other host
// (relay.tunn.sh) the plain-text pointer to the app.
func TestRootByHost(t *testing.T) {
	h := New(Config{}).Handler()
	get := func(host string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	for _, host := range []string{"tunn.sh", "tunn.sh:443", "TUNN.SH."} {
		w := get(host)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
			!strings.Contains(w.Body.String(), "ssh tunn.sh") {
			t.Fatalf("%s: %d %q %.80q", host, w.Code, w.Header().Get("Content-Type"), w.Body.String())
		}
		if csp := w.Header().Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'none'") {
			t.Fatalf("%s: csp %q", host, csp)
		}
	}

	w := get("relay.tunn.sh")
	if w.Code != http.StatusOK || w.Body.String() != "relay.tunn.sh — open https://app.tunn.sh\n" || w.Header().Get("Content-Security-Policy") != "" {
		t.Fatalf("relay: %d %q", w.Code, w.Body.String())
	}
}

func isCode(err error, code string) bool {
	var e *webclient.Error
	return errors.As(err, &e) && e.Code == code
}

// TestHealthzRegion: /healthz carries the edge's region when it has one and
// sets nothing when it has none, so `tunn netcheck` can read the landing
// region off the relay itself.
func TestHealthzRegion(t *testing.T) {
	for _, region := range []string{"", "sin"} {
		h := New(Config{EdgeRegion: region}).Handler()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusOK || w.Body.String() != "ok\n" {
			t.Fatalf("region %q: %d %q", region, w.Code, w.Body.String())
		}
		if got := w.Header().Get(webproto.RegionHeader); got != region {
			t.Errorf("region %q: %s = %q, want %q", region, webproto.RegionHeader, got, region)
		}
	}
}
