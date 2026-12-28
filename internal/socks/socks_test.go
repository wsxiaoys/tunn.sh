package socks

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
)

type noopDialer struct{}

func (noopDialer) Dial(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
	return nil, nil, errors.New("unused dialer")
}

type funcDialer func(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error)

func (f funcDialer) Dial(ctx context.Context, node string, key ssh.PublicKey) (*ssh.Client, func(), error) {
	return f(ctx, node, key)
}

func testSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func testHostKeyLine(t *testing.T) string {
	t.Helper()
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testSigner(t).PublicKey())))
}

// startFakeSSHNode runs a minimal in-process SSH server serving direct-tcpip
// channels to 127.0.0.1:<port> (optionally rejecting all channels).
func startFakeSSHNode(t *testing.T, authorized ssh.PublicKey, rejectChannels bool) (addr, hostKeyLine string, dialer Dialer) {
	t.Helper()
	hostSigner := testSigner(t)
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return nil, errors.New("unauthorized")
			}
			return nil, nil
		},
	}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					_ = c.Close()
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if rejectChannels || nc.ChannelType() != "direct-tcpip" {
						_ = nc.Reject(ssh.ConnectionFailed, "refused")
						continue
					}
					var d struct {
						Host     string
						Port     uint32
						OrigHost string
						OrigPort uint32
					}
					if err := ssh.Unmarshal(nc.ExtraData(), &d); err != nil {
						_ = nc.Reject(ssh.ConnectionFailed, "bad payload")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						continue
					}
					go ssh.DiscardRequests(creqs)
					backend, err := net.DialTimeout("tcp", net.JoinHostPort(d.Host, strconv.Itoa(int(d.Port))), 3*time.Second)
					if err != nil {
						_ = ch.Close()
						continue
					}
					go func() {
						defer ch.Close()
						defer backend.Close()
						done := make(chan struct{})
						go func() {
							_, _ = io.Copy(backend, ch)
							close(done)
						}()
						_, _ = io.Copy(ch, backend)
						<-done
					}()
				}
			}(c)
		}
	}()

	addr = ln.Addr().String()
	hostKeyLine = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey())))
	return addr, hostKeyLine, nil
}

func newDirectSSHDialer(signer ssh.Signer, nodeAddr string) Dialer {
	return funcDialer(func(ctx context.Context, _ string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
		var d net.Dialer
		raw, err := d.DialContext(ctx, "tcp", nodeAddr)
		if err != nil {
			return nil, nil, err
		}
		ccfg := &ssh.ClientConfig{
			User:            "tunn",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: ssh.FixedHostKey(hostKey),
		}
		cl, err := exitdial.DialSSHConn(ctx, raw, nodeAddr, ccfg, 5*time.Second)
		if err != nil {
			return nil, nil, err
		}
		return cl, func() { _ = cl.Close() }, nil
	})
}

type stubExitSession struct {
	mu      sync.Mutex
	targets []string
	closed  atomic.Bool
	backend string
}

func (f *stubExitSession) DialTCP(_ context.Context, host string, port uint16) (net.Conn, error) {
	f.mu.Lock()
	f.targets = append(f.targets, net.JoinHostPort(host, strconv.Itoa(int(port))))
	backend := f.backend
	f.mu.Unlock()
	if backend == "" {
		return nil, errors.New("no backend")
	}
	return net.Dial("tcp", backend)
}

func (f *stubExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("unused")
}

func (f *stubExitSession) Close() error {
	f.closed.Store(true)
	return nil
}

func TestStartRequiresDialer(t *testing.T) {
	t.Parallel()
	if _, err := Start(Config{}); err == nil {
		t.Fatal("Start(Config{}) = nil, want error for missing Dialer")
	}
}

func TestStartCredentialsAndNoAuth(t *testing.T) {
	t.Parallel()

	a, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatalf("Start(a): %v", err)
	}
	defer a.Close()

	b, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatalf("Start(b): %v", err)
	}
	defer b.Close()

	for _, s := range []*Server{a, b} {
		if len(s.Username()) != tokenBytes*2 || len(s.Password()) != tokenBytes*2 {
			t.Fatalf("credentials not %d-byte hex: %q / %q", tokenBytes, s.Username(), s.Password())
		}
		if s.Username() == s.Password() {
			t.Fatal("username and password must differ")
		}
		if !strings.HasPrefix(s.Addr(), "127.0.0.1:") {
			t.Fatalf("Addr = %q, want 127.0.0.1:<port>", s.Addr())
		}
	}
	if a.Username() == b.Username() || a.Password() == b.Password() {
		t.Fatal("two Starts minted identical credentials")
	}

	noAuth, err := Start(Config{Dialer: noopDialer{}, NoAuth: true})
	if err != nil {
		t.Fatalf("Start(NoAuth): %v", err)
	}
	defer noAuth.Close()
	if noAuth.Username() != "" || noAuth.Password() != "" {
		t.Fatalf("NoAuth credentials = (%q, %q), want empty", noAuth.Username(), noAuth.Password())
	}
}

func TestSetExitLookupAndPinnedKeyValidation(t *testing.T) {
	t.Parallel()

	hk := testHostKeyLine(t)
	var dialed []exit.ExitNode
	sess := &stubExitSession{}

	s, err := Start(Config{
		Dialer: noopDialer{},
		Nodes: []NodeEntry{
			{Name: "tokyo-vps", HostKey: hk},
			{Name: "unpinned", HostKey: ""},
			{Name: "badkey", HostKey: "not-a-valid-key"},
		},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
				dialed = append(dialed, node)
				return exit.DialResult{Session: sess, PathKind: "direct-wan"}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	if _, err := s.SetExit(context.Background(), "missing"); err == nil || !strings.Contains(err.Error(), "unknown exit node") {
		t.Fatalf("SetExit(missing) err = %v, want unknown exit node", err)
	}
	if _, err := s.SetExit(context.Background(), "unpinned"); err == nil || !strings.Contains(err.Error(), "no pinned host key") {
		t.Fatalf("SetExit(unpinned) err = %v, want no pinned host key", err)
	}
	if _, err := s.SetExit(context.Background(), "badkey"); err == nil || !strings.Contains(err.Error(), "no pinned host key") {
		t.Fatalf("SetExit(badkey) err = %v, want no pinned host key", err)
	}

	st, err := s.SetExit(context.Background(), "  TOKYO-VPS  ")
	if err != nil || st != exit.StatusDirectWAN {
		t.Fatalf("SetExit(TOKYO-VPS) = (%q, %v), want (direct-wan, nil)", st, err)
	}
	if len(dialed) != 1 || dialed[0].Name != "tokyo-vps" || dialed[0].HostKey != hk {
		t.Fatalf("dialed = %+v, want tokyo-vps with pinned host key", dialed)
	}

	st, err = s.SetExit(context.Background(), "")
	if err != nil || st != exit.StatusIdle || !sess.closed.Load() {
		t.Fatalf("SetExit(clear) = (%q, %v), closed=%v", st, err, sess.closed.Load())
	}

	// Guard against nil exitClient.
	bare := &Server{}
	if _, err := bare.SetExit(context.Background(), "tokyo-vps"); err == nil {
		t.Fatal("nil exitClient SetExit returned nil error")
	}
}

func TestSetRewriteHostsAndOriginKey(t *testing.T) {
	t.Parallel()

	s, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	s.SetRewriteHosts([]string{
		"  Laptop.TUNN:5173  ",
		"http://dev.tunn",
		"example.com:5173",
		"a.b.tunn:5173",
	})

	for _, tc := range []struct {
		host string
		port string
		want bool
	}{
		{"laptop.tunn", "5173", true},
		{"LAPTOP.TUNN.", "5173", true},
		{"laptop.tunn", "8080", false},
		{"dev.tunn", "80", true},
		{"dev.tunn", "", true},
		{"example.com", "5173", false},
		{"a.b.tunn", "5173", false},
	} {
		if got := s.shouldRewriteHost(tc.host, tc.port); got != tc.want {
			t.Errorf("shouldRewriteHost(%q, %q) = %v, want %v", tc.host, tc.port, got, tc.want)
		}
	}
	if !s.shouldRewriteTunn("LAPTOP.TUNN.", 5173) || s.shouldRewriteTunn("laptop.tunn", 8080) {
		t.Fatal("shouldRewriteTunn mismatch")
	}
	if got := rewriteOriginKey("dev.tunn", ""); got != "dev.tunn:80" {
		t.Fatalf("rewriteOriginKey(dev.tunn, \"\") = %q, want dev.tunn:80", got)
	}
	if got := rewriteOriginKey("example.com", "80"); got != "" {
		t.Fatalf("rewriteOriginKey(example.com, 80) = %q, want empty", got)
	}

	s.SetRewriteHosts(nil)
	if s.shouldRewriteHost("laptop.tunn", "5173") {
		t.Fatal("shouldRewriteHost still true after SetRewriteHosts(nil)")
	}
}

func TestDialTunnErrorMapping(t *testing.T) {
	t.Parallel()

	signer := testSigner(t)
	rejectAddr, rejectHK, _ := startFakeSSHNode(t, signer.PublicKey(), true)

	s, err := Start(Config{
		Dialer: newDirectSSHDialer(signer, rejectAddr),
		Nodes: []NodeEntry{
			{Name: "refused", HostKey: rejectHK},
			{Name: "unpinned", HostKey: ""},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	// NodeErrChannel (SSH direct-tcpip rejected) maps to SOCKS5RepConnectionRefused.
	_, err = s.dialTunn(context.Background(), "refused", 80)
	var se *exit.SOCKS5ReplyError
	if !errors.As(err, &se) || se.Code != exit.SOCKS5RepConnectionRefused {
		t.Fatalf("channel rejection err = %v (se=%+v), want SOCKS5RepConnectionRefused", err, se)
	}

	// Non-channel error (unknown/unpinned/dial failure) maps to SOCKS5RepHostUnreachable.
	for _, node := range []string{"missing", "unpinned"} {
		se = nil
		_, err = s.dialTunn(context.Background(), node, 80)
		if !errors.As(err, &se) || se.Code != exit.SOCKS5RepHostUnreachable {
			t.Fatalf("dialTunn(%q) err = %v (se=%+v), want SOCKS5RepHostUnreachable", node, err, se)
		}
	}
}

func TestResetErrorMappingAndLifecycle(t *testing.T) {
	t.Parallel()

	hk := testHostKeyLine(t)
	sess := &stubExitSession{}
	var resetCalls atomic.Int32

	s, err := Start(Config{
		Dialer: noopDialer{},
		Nodes:  []NodeEntry{{Name: "tokyo-vps", HostKey: hk}},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{Session: sess, PathKind: "direct"}, nil
			},
			OnReset: func() { resetCalls.Add(1) },
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}

	addrBefore := s.Addr()
	addrAfter, err := s.Reset()
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if addrAfter != addrBefore || s.Addr() != addrBefore {
		t.Fatalf("Reset addr = %q (s.Addr=%q), want %q", addrAfter, s.Addr(), addrBefore)
	}
	if !sess.closed.Load() || s.exitClient.SelectedNode().Name != "tokyo-vps" || resetCalls.Load() != 1 {
		t.Fatalf("post-Reset state: closed=%v selected=%q resetCalls=%d", sess.closed.Load(), s.exitClient.SelectedNode().Name, resetCalls.Load())
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := s.Reset(); !errors.Is(err, errClosed) {
		t.Fatalf("Reset after Close err = %v, want errClosed", err)
	}
	if c, err := net.Dial("tcp", addrBefore); err == nil {
		_ = c.Close()
		t.Fatal("listener still accepting after Close")
	}
}

func TestExitAndBypassWiring(t *testing.T) {
	t.Parallel()

	hk1 := testHostKeyLine(t)
	hk2 := testHostKeyLine(t)
	shared := exit.NewDegradedRelayTracker(time.Minute)
	var resetCalls atomic.Int32
	sess := &stubExitSession{}
	literalIP := netip.MustParseAddr("198.51.100.99")
	dynIP := netip.MustParseAddr("198.51.100.55")

	s, err := Start(Config{
		Dialer:      noopDialer{},
		Nodes:       []NodeEntry{{Name: "tokyo-vps", HostKey: hk1}},
		DirectHosts: []string{literalIP.String()},
		ExitClientConfig: exit.ClientConfig{
			DegradedRelays: shared,
			Dial: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{Session: sess, PathKind: "direct-wan"}, nil
			},
			OnReset: func() { resetCalls.Add(1) },
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	// Shared DegradedRelays pointer is wired into exitClient.
	if s.exitClient.DegradedRelays() != shared {
		t.Fatal("socks exitClient did not share injected DegradedRelayTracker")
	}

	// SetExitRoute / ExitRoute delegate to MixedServer.
	if got, err := s.SetExitRoute("bypass:86"); err != nil || got != "bypass:86" || s.ExitRoute() != "bypass:86" {
		t.Fatalf("SetExitRoute = (%q, %v), ExitRoute=%q", got, err, s.ExitRoute())
	}

	// DirectHosts and AddBypassIP / IsBypassIP wiring (+ nil-receiver safety).
	if !s.IsBypassIP(literalIP) {
		t.Fatalf("IsBypassIP(%s) = false, want true", literalIP)
	}
	s.AddBypassIP(dynIP)
	if !s.IsBypassIP(dynIP) {
		t.Fatalf("IsBypassIP(%s) = false after AddBypassIP", dynIP)
	}
	var nilSrv *Server
	nilSrv.AddBypassIP(dynIP)
	if nilSrv.IsBypassIP(dynIP) {
		t.Fatal("nil Server.IsBypassIP returned true")
	}

	// ResetExit invokes OnReset; UpdateNodes with rotated key clears selected exit.
	if _, err := s.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}
	s.ResetExit()
	if resetCalls.Load() != 1 {
		t.Fatalf("ResetExit OnReset calls = %d, want 1", resetCalls.Load())
	}
	s.UpdateNodes([]NodeEntry{{Name: "tokyo-vps", HostKey: hk2}})
	if s.exitClient.SelectedNode().Name != "" {
		t.Fatalf("SelectedNode after key rotation = %q, want empty", s.exitClient.SelectedNode().Name)
	}
}

func TestEndToEndWiringSmoke(t *testing.T) {
	t.Parallel()

	// Backend HTTP server reachable both directly and via the fake SSH node.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "ok:%s:%s", r.Host, r.URL.Path)
	}))
	defer backend.Close()
	_, backendPortStr, _ := net.SplitHostPort(backend.Listener.Addr().String())
	backendPort, _ := strconv.Atoi(backendPortStr)

	signer := testSigner(t)
	nodeAddr, nodeHK, _ := startFakeSSHNode(t, signer.PublicKey(), false)
	exitSess := &stubExitSession{backend: backend.Listener.Addr().String()}

	s, err := Start(Config{
		Dialer: newDirectSSHDialer(signer, nodeAddr),
		Nodes:  []NodeEntry{{Name: "laptop", HostKey: nodeHK}},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{Session: exitSess, PathKind: "direct-wan"}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	// 1. Authenticated HTTP proxy routes <node>.tunn through NodePool (with Host rewrite).
	s.SetRewriteHosts([]string{"laptop.tunn:" + backendPortStr})
	proxyURL := &url.URL{
		Scheme: "http",
		User:   url.UserPassword(s.Username(), s.Password()),
		Host:   s.Addr(),
	}
	httpClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := httpClient.Get("http://laptop.tunn:" + backendPortStr + "/via-node")
	if err != nil {
		t.Fatalf("HTTP GET laptop.tunn: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	want := "ok:localhost:" + backendPortStr + ":/via-node"
	if string(body) != want {
		t.Fatalf("HTTP laptop.tunn body = %q, want %q", string(body), want)
	}

	// 2. Authenticated SOCKS5 routes public host through selected exit node.
	if _, err := s.SetExit(context.Background(), "laptop"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}
	conn, err := net.DialTimeout("tcp", s.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = conn.Write([]byte{0x05, 1, 0x02})
	var m [2]byte
	if _, err := io.ReadFull(conn, m[:]); err != nil || m != [2]byte{0x05, 0x02} {
		t.Fatalf("SOCKS5 method = %x, err=%v", m, err)
	}
	auth := append([]byte{0x01, byte(len(s.Username()))}, s.Username()...)
	auth = append(auth, byte(len(s.Password())))
	auth = append(auth, s.Password()...)
	_, _ = conn.Write(auth)
	var ar [2]byte
	if _, err := io.ReadFull(conn, ar[:]); err != nil || ar != [2]byte{0x01, 0x00} {
		t.Fatalf("SOCKS5 auth = %x, err=%v", ar, err)
	}
	req := append([]byte{0x05, 0x01, 0x00, 0x03, byte(len("example.com"))}, "example.com"...)
	var pbuf [2]byte
	binary.BigEndian.PutUint16(pbuf[:], uint16(backendPort))
	req = append(req, pbuf[:]...)
	_, _ = conn.Write(req)
	var rep [10]byte
	if _, err := io.ReadFull(conn, rep[:]); err != nil || rep[1] != 0x00 {
		t.Fatalf("SOCKS5 CONNECT reply = %x, err=%v", rep, err)
	}
	_, _ = fmt.Fprintf(conn, "GET /via-exit HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	eResp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("ReadResponse via exit: %v", err)
	}
	eBody, _ := io.ReadAll(eResp.Body)
	_ = eResp.Body.Close()
	if string(eBody) != "ok:example.com:/via-exit" {
		t.Fatalf("exit body = %q, want ok:example.com:/via-exit", string(eBody))
	}

	// 3. NoAuth wiring smoke: unauthenticated HTTP proxy passes direct loopback traffic.
	noAuth, err := Start(Config{Dialer: noopDialer{}, NoAuth: true})
	if err != nil {
		t.Fatalf("Start(NoAuth): %v", err)
	}
	defer noAuth.Close()
	noAuthClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: noAuth.Addr()}),
		},
	}
	nResp, err := noAuthClient.Get(backend.URL + "/noauth")
	if err != nil {
		t.Fatalf("NoAuth GET: %v", err)
	}
	nBody, _ := io.ReadAll(nResp.Body)
	_ = nResp.Body.Close()
	if !strings.HasSuffix(string(nBody), ":/noauth") {
		t.Fatalf("NoAuth body = %q, want suffix :/noauth", string(nBody))
	}
	// Ensure base64 helper isn't needed elsewhere; verify Basic auth still fails with wrong password.
	hc, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer hc.Close()
	badAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("wrong:creds"))
	_, _ = fmt.Fprintf(hc, "GET %s/ HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", backend.URL, backend.Listener.Addr().String(), badAuth)
	bResp, err := http.ReadResponse(bufio.NewReader(hc), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = bResp.Body.Close()
	if bResp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("bad creds status = %d, want 407", bResp.StatusCode)
	}
}
