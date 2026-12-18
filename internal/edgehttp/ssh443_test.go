package edgehttp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// signer returns a fresh ed25519 SSH signer.
func signer(t *testing.T) gossh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// authHeader signs r's upgrade message with s and returns the X-Tunn-Auth value.
func authHeader(t *testing.T, s gossh.Signer, r *http.Request, ts string) string {
	t.Helper()
	sig, err := s.Sign(rand.Reader, []byte(sshAuthMessage(r, ts)))
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(s.PublicKey().Marshal()) + "." + ts + "." +
		base64.RawURLEncoding.EncodeToString(gossh.Marshal(sig))
}

// rsaSigner returns a fresh 2048-bit RSA SSH signer.
func rsaSigner(t *testing.T) gossh.Signer {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// upgradeRequest is a GET / WebSocket upgrade as the root handler sees it.
func upgradeRequest() *http.Request {
	r := httptest.NewRequest(http.MethodGet, "https://tunn.sh/", nil)
	r.Host = "tunn.sh"
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	return r
}

// TestSSHUpgradeAuth: the root upgrade credential (M-ssh-443) accepts a fresh
// signature by any single-role key the room knows, including paired app keys
// (store.KindApp), and rejects unknown or tampered credentials.
func TestSSHUpgradeAuth(t *testing.T) {
	t.Parallel()
	st, _ := store.Open("")
	m := mesh.New(st)
	admin := signer(t)
	room, err := st.CreateRoom(store.KeyString(admin.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	node := signer(t)
	if _, err := st.AddNode(room.ID, store.KeyString(node.PublicKey()), "tinybox"); err != nil {
		t.Fatal(err)
	}
	rsaMember := rsaSigner(t)
	if _, err := st.AddNode(room.ID, store.KeyString(rsaMember.PublicKey()), "rsa-laptop"); err != nil {
		t.Fatal(err)
	}
	device := signer(t)
	if _, err := st.AddDevice(room.ID, store.KeyString(device.PublicKey()), "chrome", store.KindApp); err != nil {
		t.Fatal(err)
	}
	stranger := signer(t)
	s := New(Config{Mesh: m, HandleSSH: func(net.Conn) {}})

	now := time.Now().Unix()
	ts := func(d time.Duration) string { return strconv.FormatInt(now+int64(d/time.Second), 10) }
	signed := func(sg gossh.Signer, when string) *http.Request {
		r := upgradeRequest()
		r.Header.Set(sshAuthHeader, authHeader(t, sg, r, when))
		return r
	}
	header := func(pub gossh.PublicKey, when, sigB64 string) *http.Request {
		r := upgradeRequest()
		r.Header.Set(sshAuthHeader, base64.RawURLEncoding.EncodeToString(pub.Marshal())+"."+when+"."+sigB64)
		return r
	}

	cases := []struct {
		name string
		req  *http.Request
		want bool
	}{
		{"admin key", signed(admin, ts(0)), true},
		{"node key", signed(node, ts(0)), true},
		{"rsa key", signed(rsaMember, ts(0)), true},
		{"rsa-sha2-256 key", func() *http.Request {
			r := upgradeRequest()
			as, ok := rsaMember.(gossh.AlgorithmSigner)
			if !ok {
				t.Fatal("rsa signer does not implement AlgorithmSigner")
			}
			when := ts(0)
			sig, err := as.SignWithAlgorithm(rand.Reader, []byte(sshAuthMessage(r, when)), gossh.KeyAlgoRSASHA256)
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set(sshAuthHeader, base64.RawURLEncoding.EncodeToString(rsaMember.PublicKey().Marshal())+"."+when+"."+
				base64.RawURLEncoding.EncodeToString(gossh.Marshal(sig)))
			return r
		}(), true},
		{"skew within window", signed(admin, ts(-25*time.Second)), true},
		{"paired app key", signed(device, ts(0)), true},
		{"unknown key", signed(stranger, ts(0)), false},
		{"stale timestamp", signed(admin, ts(-time.Hour)), false},
		{"future timestamp", signed(admin, ts(time.Hour)), false},
		{"tampered signature", header(admin.PublicKey(), ts(0),
			base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))), false},
		{"signature for another host", func() *http.Request {
			r := signed(admin, ts(0))
			r.Host = "evil.tunn.sh"
			return r
		}(), false},
		{"missing header", upgradeRequest(), false},
		{"missing parts", func() *http.Request {
			r := upgradeRequest()
			r.Header.Set(sshAuthHeader, "abc.def")
			return r
		}(), false},
		{"bad base64", func() *http.Request {
			r := upgradeRequest()
			r.Header.Set(sshAuthHeader, "!!.123.!!")
			return r
		}(), false},
		{"bad timestamp", header(admin.PublicKey(), "later",
			base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))), false},
		{"admin via subprotocol", func() *http.Request {
			r := upgradeRequest()
			r.Header.Set("Sec-WebSocket-Protocol", authHeader(t, admin, r, ts(0)))
			return r
		}(), true},
		{"unknown key via subprotocol", func() *http.Request {
			r := upgradeRequest()
			r.Header.Set("Sec-WebSocket-Protocol", authHeader(t, stranger, r, ts(0)))
			return r
		}(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, got := s.verifyUpgradeAuth(tc.req)
			if got != tc.want {
				t.Fatalf("verifyUpgradeAuth = %v, want %v", got, tc.want)
			}
			if tc.want && res.Room.ID != room.ID {
				t.Fatalf("verifyUpgradeAuth room = %q, want %q", res.Room.ID, room.ID)
			}
			if !tc.want && (res.Room.ID != "" || res.Device != nil || res.Node != nil) {
				t.Fatalf("verifyUpgradeAuth failure returned non-zero LookupResult: %+v", res)
			}
		})
	}
}

// TestUpgradeAuthDualRole verifies the defense-in-depth rule that a key holding
// both paired-app (KindApp) and node roles is rejected by upgradeAuthAllowed,
// and that the store itself refuses to create that state.
func TestUpgradeAuthDualRole(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		res  store.LookupResult
		want bool
	}{
		{
			name: "paired app only",
			res:  store.LookupResult{Device: &store.Device{Name: "ios", Kind: store.KindApp}},
			want: true,
		},
		{
			name: "node only",
			res:  store.LookupResult{Node: &store.Node{Name: "box"}},
			want: true,
		},
		{
			name: "ssh device only",
			res:  store.LookupResult{Device: &store.Device{Name: "laptop", Kind: store.KindSSH}},
			want: true,
		},
		{
			name: "ssh device and node",
			res: store.LookupResult{
				Device: &store.Device{Name: "laptop", Kind: store.KindSSH},
				Node:   &store.Node{Name: "laptop"},
			},
			want: true,
		},
		{
			name: "paired app and node",
			res: store.LookupResult{
				Device: &store.Device{Name: "ios", Kind: store.KindApp},
				Node:   &store.Node{Name: "box"},
			},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := upgradeAuthAllowed(tc.res); got != tc.want {
				t.Fatalf("upgradeAuthAllowed(%+v) = %v, want %v", tc.res, got, tc.want)
			}
		})
	}

	// Store invariant: a node key cannot also be added as KindApp, and a
	// KindApp key cannot also be added as a node.
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	admin := signer(t)
	room, err := st.CreateRoom(store.KeyString(admin.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	node := signer(t)
	if _, err := st.AddNode(room.ID, store.KeyString(node.PublicKey()), "box"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddDevice(room.ID, store.KeyString(node.PublicKey()), "app", store.KindApp); !errors.Is(err, store.ErrNoAccess) {
		t.Fatalf("AddDevice(node key, KindApp) = %v, want ErrNoAccess", err)
	}
	app := signer(t)
	if _, err := st.AddDevice(room.ID, store.KeyString(app.PublicKey()), "app", store.KindApp); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddNode(room.ID, store.KeyString(app.PublicKey()), "box"); !errors.Is(err, store.ErrNoAccess) {
		t.Fatalf("AddNode(app key) = %v, want ErrNoAccess", err)
	}
}

// TestSSHUpgradeSplice: a valid upgrade reaches the local SSH service and
// carries bytes both ways; an invalid one is an ordinary GET / (200), never a
// 101.
func TestSSHUpgradeSplice(t *testing.T) {
	t.Parallel()

	// A fake SSH service: greet, then report the bytes it receives.
	got := make(chan string, 1)
	handleSSH := func(c net.Conn) {
		defer c.Close()
		_, _ = c.Write([]byte("SSH-2.0-fake\r\n"))
		buf := make([]byte, 32)
		n, err := c.Read(buf)
		if err != nil {
			return
		}
		got <- string(buf[:n])
		_, _ = c.Write([]byte("ok"))
	}

	st, _ := store.Open("")
	m := mesh.New(st)
	admin := signer(t)
	if _, err := st.CreateRoom(store.KeyString(admin.PublicKey())); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{Mesh: m, HandleSSH: handleSSH}).Handler())
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Valid: the upgrade is spliced to the SSH service.
	r := upgradeRequest()
	c, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Host:       "tunn.sh",
		HTTPHeader: http.Header{sshAuthHeader: {authHeader(t, admin, r, strconv.FormatInt(time.Now().Unix(), 10))}},
	})
	if err != nil {
		t.Fatalf("dial: %v (resp %v)", err, resp)
	}
	defer c.CloseNow()

	// Server → client: the service's greeting.
	_, banner, err := c.Read(ctx)
	if err != nil || string(banner) != "SSH-2.0-fake\r\n" {
		t.Fatalf("banner: %q %v", banner, err)
	}
	// Client → server: our bytes reach the service.
	if err := c.Write(ctx, websocket.MessageBinary, []byte("client-hello")); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-got:
		if b != "client-hello" {
			t.Fatalf("ssh service got %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ssh service saw no bytes")
	}
	_, ack, err := c.Read(ctx)
	if err != nil || string(ack) != "ok" {
		t.Fatalf("ack: %q %v", ack, err)
	}

	// Invalid: the same upgrade without a credential is the landing page.
	_, bad, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{Host: "tunn.sh"})
	if err == nil {
		t.Fatal("unauthenticated upgrade accepted")
	}
	if bad == nil || bad.StatusCode != http.StatusOK {
		t.Fatalf("unauthenticated status: %+v", bad)
	}
	if ct := bad.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("unauthenticated content-type: %q", ct)
	}
	body, _ := io.ReadAll(bad.Body)
	if !strings.Contains(string(body), "<title>tunn.sh</title>") {
		t.Fatalf("unauthenticated body: %.80q", body)
	}
}

// TestSSHUpgradeSubprotocol: the credential may ride the first
// Sec-WebSocket-Protocol token (a browser cannot set headers), and the server
// must echo the selected subprotocol or a browser drops the connection.
func TestSSHUpgradeSubprotocol(t *testing.T) {
	t.Parallel()
	handleSSH := func(c net.Conn) {
		defer c.Close()
		_, _ = c.Write([]byte("SSH-2.0-fake\r\n"))
	}

	st, _ := store.Open("")
	m := mesh.New(st)
	admin := signer(t)
	if _, err := st.CreateRoom(store.KeyString(admin.PublicKey())); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{Mesh: m, HandleSSH: handleSSH}).Handler())
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tok := authHeader(t, admin, upgradeRequest(), strconv.FormatInt(time.Now().Unix(), 10))
	c, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{Host: "tunn.sh", Subprotocols: []string{tok}})
	if err != nil {
		t.Fatalf("dial: %v (resp %v)", err, resp)
	}
	defer c.CloseNow()
	if got := c.Subprotocol(); got != tok {
		t.Fatalf("negotiated subprotocol %q, want the credential echoed", got)
	}
	if _, banner, err := c.Read(ctx); err != nil || string(banner) != "SSH-2.0-fake\r\n" {
		t.Fatalf("banner: %q %v", banner, err)
	}
}

// TestSSHUpgradeRemoteAddr verifies that serveSSH passes the real client
// RemoteAddr from r.RemoteAddr and Config.IPHeader (IPv4, IPv6, host:port, and
// fallback when IPHeader is absent or invalid) to Config.HandleSSH.
func TestSSHUpgradeRemoteAddr(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		ipHeader   string
		headerVal  string
		wantIP     string
		wantHasPrt bool
	}{
		{
			name:       "r.RemoteAddr when IPHeader empty",
			wantIP:     "127.0.0.1",
			wantHasPrt: true,
		},
		{
			name:      "IPHeader IPv4",
			ipHeader:  "X-Real-IP",
			headerVal: "203.0.113.42",
			wantIP:    "203.0.113.42",
		},
		{
			name:      "IPHeader IPv4 with port and whitespace",
			ipHeader:  "X-Real-IP",
			headerVal: "  203.0.113.43:54321  ",
			wantIP:    "203.0.113.43",
		},
		{
			name:      "IPHeader IPv6",
			ipHeader:  "X-Real-IP",
			headerVal: "2001:db8::9",
			wantIP:    "2001:db8::9",
		},
		{
			name:      "IPHeader IPv6 with port",
			ipHeader:  "X-Real-IP",
			headerVal: "[2001:db8::a]:44321",
			wantIP:    "2001:db8::a",
		},
		{
			name:       "IPHeader absent falls back to r.RemoteAddr",
			ipHeader:   "X-Real-IP",
			headerVal:  "",
			wantIP:     "127.0.0.1",
			wantHasPrt: true,
		},
		{
			name:       "IPHeader invalid falls back to r.RemoteAddr",
			ipHeader:   "X-Real-IP",
			headerVal:  "not-an-ip",
			wantIP:     "127.0.0.1",
			wantHasPrt: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, _ := store.Open("")
			m := mesh.New(st)
			admin := signer(t)
			if _, err := st.CreateRoom(store.KeyString(admin.PublicKey())); err != nil {
				t.Fatal(err)
			}
			gotAddr := make(chan net.Addr, 1)
			srv := httptest.NewServer(New(Config{
				Mesh:     m,
				IPHeader: tc.ipHeader,
				HandleSSH: func(c net.Conn) {
					defer c.Close()
					gotAddr <- c.RemoteAddr()
				},
			}).Handler())
			t.Cleanup(srv.Close)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			r := upgradeRequest()
			hdr := http.Header{
				sshAuthHeader: {authHeader(t, admin, r, strconv.FormatInt(time.Now().Unix(), 10))},
			}
			if tc.headerVal != "" {
				hdr.Set(tc.ipHeader, tc.headerVal)
			}
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
			c, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
				Host:       "tunn.sh",
				HTTPHeader: hdr,
			})
			if err != nil {
				t.Fatalf("dial: %v (resp %v)", err, resp)
			}
			defer c.CloseNow()

			select {
			case addr := <-gotAddr:
				ta, ok := addr.(*net.TCPAddr)
				if !ok {
					t.Fatalf("RemoteAddr type = %T (%v), want *net.TCPAddr", addr, addr)
				}
				if got := ta.IP.String(); got != tc.wantIP {
					t.Fatalf("RemoteAddr IP = %q, want %q", got, tc.wantIP)
				}
				if tc.wantHasPrt && ta.Port == 0 {
					t.Fatalf("RemoteAddr port = 0, want non-zero TCP peer port")
				}
			case <-ctx.Done():
				t.Fatal("HandleSSH was not called")
			}
		})
	}

	// Unit-test sshRemoteAddr edge cases directly (bare IP, IPv6 RemoteAddr, fallback).
	s := New(Config{})
	fallback := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 9999}
	for _, tc := range []struct {
		remote string
		want   string
	}{
		{"[2001:db8::1]:2222", "[2001:db8::1]:2222"},
		{"198.51.100.5", "198.51.100.5:0"},
		{"unparseable", "192.0.2.1:9999"},
	} {
		r := httptest.NewRequest(http.MethodGet, "https://tunn.sh/", nil)
		r.RemoteAddr = tc.remote
		if got := s.sshRemoteAddr(r, fallback).String(); got != tc.want {
			t.Errorf("sshRemoteAddr(%q) = %q, want %q", tc.remote, got, tc.want)
		}
	}
}
