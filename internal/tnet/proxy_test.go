package tnet

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
)

// fakeSSHNode is a minimal in-process SSH server accepting direct-tcpip
// channels and forwarding them to 127.0.0.1:<port> so ListenProxy tests can
// exercise the full .tunn routing path without any relay or external network.
type fakeSSHNode struct {
	addr        string
	hostKeyLine string
	pubKey      ssh.PublicKey
}

func startFakeSSHNode(t *testing.T, authorized ssh.PublicKey) *fakeSSHNode {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate fake node key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new fake node signer: %v", err)
	}
	cfg := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-fake-tnet-node",
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return nil, errors.New("unauthorized key")
			}
			return nil, nil
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake ssh node: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFakeSSHConn(c, cfg)
		}
	}()

	return &fakeSSHNode{
		addr:        ln.Addr().String(),
		hostKeyLine: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey()))),
		pubKey:      hostSigner.PublicKey(),
	}
}

func serveFakeSSHConn(c net.Conn, cfg *ssh.ServerConfig) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		_ = c.Close()
		return
	}
	defer sc.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "direct-tcpip" {
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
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
		target := net.JoinHostPort(d.Host, strconv.Itoa(int(d.Port)))
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go ssh.DiscardRequests(creqs)
		backend, err := net.DialTimeout("tcp", target, 5*time.Second)
		if err != nil {
			_ = ch.Close()
			continue
		}
		go func() {
			defer ch.Close()
			defer backend.Close()
			done := make(chan struct{}, 2)
			go func() {
				_, _ = io.Copy(backend, ch)
				if tc, ok := backend.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
				done <- struct{}{}
			}()
			go func() {
				_, _ = io.Copy(ch, backend)
				_ = ch.CloseWrite()
				done <- struct{}{}
			}()
			<-done
			<-done
		}()
	}
}

// localSSHNodeDialer implements exitdial.NodeDialer by dialing a map of
// in-process fakeSSHNode instances.
type localSSHNodeDialer struct {
	signer ssh.Signer
	mu     sync.Mutex
	nodes  map[string]*fakeSSHNode
	dials  atomic.Int32
}

func (d *localSSHNodeDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	d.dials.Add(1)
	d.mu.Lock()
	fn, ok := d.nodes[node]
	d.mu.Unlock()
	if !ok {
		return nil, nil, fmt.Errorf("unknown fake node %q", node)
	}
	var dialer net.Dialer
	raw, err := dialer.DialContext(ctx, "tcp", fn.addr)
	if err != nil {
		return nil, nil, err
	}
	cc, chans, reqs, err := ssh.NewClientConn(raw, fn.addr, &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(d.signer)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		_ = raw.Close()
		return nil, nil, err
	}
	client := ssh.NewClient(cc, chans, reqs)
	return client, func() { _ = client.Close() }, nil
}

func socks5HTTPGet(t *testing.T, proxyAddr string, methods []byte, sendUserPass bool, user, pass, targetHost string, targetPort uint16, path string) string {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", proxyAddr, err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))

	greeting := append([]byte{0x05, byte(len(methods))}, methods...)
	if _, err := c.Write(greeting); err != nil {
		t.Fatalf("write greeting: %v", err)
	}
	var chosen [2]byte
	if _, err := io.ReadFull(c, chosen[:]); err != nil {
		t.Fatalf("read method reply: %v", err)
	}
	wantMethod := byte(0x00)
	if sendUserPass {
		wantMethod = 0x02
	}
	if chosen != [2]byte{0x05, wantMethod} {
		t.Fatalf("chosen method = %x, want [05 %02x]", chosen, wantMethod)
	}
	if sendUserPass {
		var authReq []byte
		authReq = append(authReq, 0x01, byte(len(user)))
		authReq = append(authReq, user...)
		authReq = append(authReq, byte(len(pass)))
		authReq = append(authReq, pass...)
		if _, err := c.Write(authReq); err != nil {
			t.Fatalf("write RFC 1929 auth: %v", err)
		}
		var authRep [2]byte
		if _, err := io.ReadFull(c, authRep[:]); err != nil {
			t.Fatalf("read RFC 1929 reply: %v", err)
		}
		if authRep != [2]byte{0x01, 0x00} {
			t.Fatalf("auth reply = %x, want [01 00]", authRep)
		}
	}

	var req []byte
	req = append(req, 0x05, 0x01, 0x00, 0x03, byte(len(targetHost)))
	req = append(req, targetHost...)
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], targetPort)
	req = append(req, portBuf[:]...)
	if _, err := c.Write(req); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	var rep [10]byte
	if _, err := io.ReadFull(c, rep[:]); err != nil {
		t.Fatalf("read CONNECT reply: %v", err)
	}
	if rep[0] != 0x05 || rep[1] != 0x00 {
		t.Fatalf("CONNECT reply = %x, want [05 00]", rep[:2])
	}

	_, err = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s:%d\r\nConnection: close\r\n\r\n", path, targetHost, targetPort)
	if err != nil {
		t.Fatalf("write HTTP GET: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read HTTP response: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

func TestListenProxyDefaultAddrAndNoNetworkIO(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	c.roomInfoFn = func(context.Context, relayssh.RelayClientConfig) ([]byte, string, error) {
		t.Fatal("ListenProxy must not call relay RoomInfo")
		return nil, "", nil
	}
	c.nodeDialer = &localSSHNodeDialer{signer: signer, nodes: map[string]*fakeSSHNode{}}
	c.dialExitFn = func(context.Context, exit.ExitNode) (exit.DialResult, error) {
		t.Fatal("ListenProxy must not dial exit")
		return exit.DialResult{}, nil
	}

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy(\"\"): %v", err)
	}
	defer p.Close()

	host, portStr, err := net.SplitHostPort(p.Addr())
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", p.Addr(), err)
	}
	if host != "127.0.0.1" {
		t.Fatalf("Addr host = %q, want 127.0.0.1", host)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		t.Fatalf("Addr port = %q, want > 0", portStr)
	}

	// Already-canceled context fails without starting.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.ListenProxy(canceledCtx, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListenProxy(canceled) err = %v, want context.Canceled", err)
	}

	// Closed client fails with ErrClosed.
	if err := c.Close(); err != nil {
		t.Fatalf("Client.Close: %v", err)
	}
	if _, err := c.ListenProxy(context.Background(), ""); !errors.Is(err, ErrClosed) {
		t.Fatalf("ListenProxy(closed client) err = %v, want ErrClosed", err)
	}
}

func TestListenProxyAddrValidation(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	rejected := []string{
		"0.0.0.0:0",
		"192.168.1.5:0",
		"127.0.0.1:8080",
		":0",
		"example.com:0",
		"127.0.0.1",
		"[::1]:0",
		"localhost:0",
		"::1:0",
		"not:valid:addr",
		"127.0.0.1:abc",
	}
	for _, addr := range rejected {
		p, err := c.ListenProxy(context.Background(), addr)
		if err == nil {
			_ = p.Close()
			t.Errorf("ListenProxy(%q) succeeded, want error", addr)
			continue
		}
		if !strings.Contains(err.Error(), addr) {
			t.Errorf("ListenProxy(%q) err = %q, want error mentioning %q", addr, err.Error(), addr)
		}
	}

	accepted := []string{
		"",
		"127.0.0.1:0",
	}
	for _, addr := range accepted {
		p, err := c.ListenProxy(context.Background(), addr)
		if err != nil {
			t.Errorf("ListenProxy(%q) failed: %v", addr, err)
			continue
		}
		host, portStr, splitErr := net.SplitHostPort(p.Addr())
		if splitErr != nil || host != "127.0.0.1" || portStr == "0" || portStr == "" {
			t.Errorf("ListenProxy(%q) Addr() = %q, want 127.0.0.1:<non-zero>", addr, p.Addr())
		}
		_ = p.Close()
	}
}

func TestListenProxyEndToEndRoutingAndReset(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "host=%s path=%s", r.Host, r.URL.Path)
	}))
	defer backend.Close()
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}

	signer, _ := newEd25519Signer(t)
	fn := startFakeSSHNode(t, signer.PublicKey())

	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	c.nodeDialer = &localSSHNodeDialer{
		signer: signer,
		nodes:  map[string]*fakeSSHNode{"laptop": fn},
	}
	c.SetNodes([]Node{{Name: "laptop", Status: "online", HostKey: fn.hostKeyLine}})

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	defer p.Close()

	// 1. SOCKS5 client offering ONLY 0x00 (no auth).
	got := socks5HTTPGet(t, p.Addr(), []byte{0x00}, false, "", "", "laptop.tunn", uint16(portNum), "/socks00")
	want := fmt.Sprintf("host=laptop.tunn:%d path=/socks00", portNum)
	if got != want {
		t.Fatalf("SOCKS5 0x00 body = %q, want %q", got, want)
	}

	// 2. SOCKS5 client offering ONLY 0x02 with empty username/password.
	got = socks5HTTPGet(t, p.Addr(), []byte{0x02}, true, "", "", "laptop.tunn", uint16(portNum), "/socks02")
	want = fmt.Sprintf("host=laptop.tunn:%d path=/socks02", portNum)
	if got != want {
		t.Fatalf("SOCKS5 0x02 body = %q, want %q", got, want)
	}

	// 3. HTTP proxy absolute-URI request without Proxy-Authorization.
	proxyURL := &url.URL{Scheme: "http", Host: p.Addr()}
	httpClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := httpClient.Get("http://laptop.tunn:" + portStr + "/http-plain")
	if err != nil {
		t.Fatalf("HTTP proxy GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	want = fmt.Sprintf("host=laptop.tunn:%d path=/http-plain", portNum)
	if string(body) != want {
		t.Fatalf("HTTP proxy body = %q, want %q", string(body), want)
	}

	// 4. Reset rebinds a loopback address and continues serving requests.
	newAddr, err := p.Reset()
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	rHost, rPortStr, err := net.SplitHostPort(newAddr)
	if err != nil {
		t.Fatalf("Reset SplitHostPort(%q): %v", newAddr, err)
	}
	rPort, err := strconv.Atoi(rPortStr)
	if err != nil || rHost != "127.0.0.1" || rPort <= 0 {
		t.Fatalf("Reset addr = %q, want 127.0.0.1:<non-zero>", newAddr)
	}
	got = socks5HTTPGet(t, newAddr, []byte{0x00}, false, "", "", "laptop.tunn", uint16(portNum), "/after-reset")
	want = fmt.Sprintf("host=laptop.tunn:%d path=/after-reset", portNum)
	if got != want {
		t.Fatalf("post-Reset body = %q, want %q", got, want)
	}
}

func TestListenProxyDelegatingMethods(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "host=%s", r.Host)
	}))
	defer backend.Close()
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}

	signer, _ := newEd25519Signer(t)
	fn := startFakeSSHNode(t, signer.PublicKey())

	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	c.nodeDialer = &localSSHNodeDialer{
		signer: signer,
		nodes:  map[string]*fakeSSHNode{"box": fn},
	}
	exitDialErr := errors.New("stub exit dial failed")
	var exitDialed atomic.Int32
	c.dialExitFn = func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
		exitDialed.Add(1)
		if node.Name != "box" {
			return exit.DialResult{}, fmt.Errorf("unexpected exit node %q", node.Name)
		}
		return exit.DialResult{}, exitDialErr
	}

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	defer p.Close()

	// SetExitRoute valid and invalid policies.
	canon, err := p.SetExitRoute("only:86")
	if err != nil || canon != "only:86" {
		t.Fatalf("SetExitRoute(only:86) = (%q, %v), want (\"only:86\", nil)", canon, err)
	}
	canon, err = p.SetExitRoute("all")
	if err != nil || canon != "" {
		t.Fatalf("SetExitRoute(all) = (%q, %v), want (\"\", nil)", canon, err)
	}
	if _, err := p.SetExitRoute("bogus:policy"); err == nil {
		t.Fatal("SetExitRoute(bogus:policy) = nil, want error")
	}

	// SetExit with empty node clears cleanly and returns "idle".
	st, err := p.SetExit(context.Background(), "")
	if err != nil || st != "idle" {
		t.Fatalf("SetExit(\"\") = (%q, %v), want (\"idle\", nil)", st, err)
	}

	// SetExit with unknown node returns error + status string.
	st, err = p.SetExit(context.Background(), "box")
	if err == nil || st == "" {
		t.Fatalf("SetExit(unknown box) = (%q, %v), want non-empty status and error", st, err)
	}

	// UpdateNodes populates the proxy table without mutating Client's table.
	p.UpdateNodes([]Node{{Name: "box", Status: "online", HostKey: fn.hostKeyLine}})
	if c.Status().NodeCount != 0 {
		t.Fatalf("Client.Status().NodeCount = %d, want 0 (Proxy.UpdateNodes must not mutate Client)", c.Status().NodeCount)
	}

	// SetExit after UpdateNodes invokes the stub exit dialer.
	st, err = p.SetExit(context.Background(), "box")
	if !errors.Is(err, exitDialErr) {
		t.Fatalf("SetExit(box) err = %v, want %v", err, exitDialErr)
	}
	if st == "" {
		t.Fatal("SetExit(box) returned empty status string")
	}
	if exitDialed.Load() != 1 {
		t.Fatalf("exitDialed = %d, want 1", exitDialed.Load())
	}

	// Positive SetExit path: stub exit dial succeeds and returns active status.
	c.dialExitFn = func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
		exitDialed.Add(1)
		if node.Name != "box" {
			return exit.DialResult{}, fmt.Errorf("unexpected exit node %q", node.Name)
		}
		return exit.DialResult{
			Session:  stubProxyExitSession{},
			PathKind: "direct-wan",
		}, nil
	}
	pOK, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy(positive SetExit): %v", err)
	}
	defer pOK.Close()
	pOK.UpdateNodes([]Node{{Name: "box", Status: "online", HostKey: fn.hostKeyLine}})
	st, err = pOK.SetExit(context.Background(), "box")
	if err != nil || st != "direct-wan" {
		t.Fatalf("SetExit(box positive) = (%q, %v), want (\"direct-wan\", nil)", st, err)
	}
	if exitDialed.Load() != 2 {
		t.Fatalf("exitDialed = %d, want 2", exitDialed.Load())
	}
	st, err = pOK.SetExit(context.Background(), "")
	if err != nil || st != "idle" {
		t.Fatalf("SetExit(clear after positive) = (%q, %v), want (\"idle\", nil)", st, err)
	}

	// SetRewriteHosts rewrites Host header for box.tunn:<port> to localhost:<port>.
	p.SetRewriteHosts([]string{"box.tunn:" + portStr})
	proxyURL := &url.URL{Scheme: "http", Host: p.Addr()}
	httpClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := httpClient.Get("http://box.tunn:" + portStr + "/rewrite")
	if err != nil {
		t.Fatalf("HTTP proxy GET after SetRewriteHosts: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	want := "host=localhost:" + portStr
	if string(body) != want {
		t.Fatalf("rewritten body = %q, want %q", string(body), want)
	}
}

// Not parallel: measures process-wide runtime.NumGoroutine baseline.
func TestListenProxyCloseAndCancelNoGoroutineLeak(t *testing.T) {
	runtime.GC()
	runtime.Gosched()
	base := runtime.NumGoroutine()

	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{
		Signer: signer,
		Logf:   func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	// 1. Explicit Close() is idempotent and stops accepting connections.
	p1, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy p1: %v", err)
	}
	addr1 := p1.Addr()
	if err := p1.Close(); err != nil {
		t.Fatalf("p1 first Close: %v", err)
	}
	if err := p1.Close(); err != nil {
		t.Fatalf("p1 second Close: %v", err)
	}
	if conn, err := net.DialTimeout("tcp", addr1, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatalf("listener %s still accepted connection after Close", addr1)
	}

	// 2. Context cancellation closes the proxy and stops accepting connections.
	pctx, cancel := context.WithCancel(context.Background())
	p2, err := c.ListenProxy(pctx, "")
	if err != nil {
		t.Fatalf("ListenProxy p2: %v", err)
	}
	addr2 := p2.Addr()
	cancel()

	waitUntil(t, 2*time.Second, fmt.Sprintf("listener %s to close after ctx cancel", addr2), func() bool {
		conn, err := net.DialTimeout("tcp", addr2, 100*time.Millisecond)
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	})
	// Calling Close() after ctx cancel is safe and idempotent.
	_ = p2.Close()

	// Goroutine count must return to baseline.
	waitUntil(t, 2*time.Second, fmt.Sprintf("goroutine count <= %d", base), func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= base
	})
}

type stubProxyExitSession struct{}

func (stubProxyExitSession) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, errors.New("unused")
}

func (stubProxyExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("unused")
}

func (stubProxyExitSession) Close() error { return nil }

func TestListenProxyClosesOnClientClose(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	addr := p.Addr()

	// Listener accepts connections while the client is open.
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial live proxy %s: %v", addr, err)
	}
	_ = conn.Close()

	// Closing the parent client closes the live proxy listener.
	if err := c.Close(); err != nil {
		t.Fatalf("Client.Close: %v", err)
	}
	waitUntil(t, 2*time.Second, fmt.Sprintf("listener %s to close after Client.Close", addr), func() bool {
		c2, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return true
		}
		_ = c2.Close()
		return false
	})

	// Explicit Close after Client.Close is safe and idempotent.
	if err := p.Close(); err != nil {
		t.Fatalf("Proxy.Close after Client.Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Proxy.Close after Client.Close: %v", err)
	}

	// ListenProxy on a closed client returns ErrClosed.
	if _, err := c.ListenProxy(context.Background(), ""); !errors.Is(err, ErrClosed) {
		t.Fatalf("ListenProxy(closed client) err = %v, want ErrClosed", err)
	}
}

func TestListenProxySetExitCanceledOnClientClose(t *testing.T) {
	t.Parallel()
	signer, hostKeyLine := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	started := make(chan struct{})
	dialCtxErrCh := make(chan error, 1)
	c.dialExitFn = func(ctx context.Context, _ exit.ExitNode) (exit.DialResult, error) {
		close(started)
		<-ctx.Done()
		dialCtxErrCh <- ctx.Err()
		return exit.DialResult{}, ctx.Err()
	}

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	defer p.Close()
	p.UpdateNodes([]Node{{Name: "exit-box", Status: "online", HostKey: hostKeyLine}})

	errCh := make(chan error, 1)
	go func() {
		_, err := p.SetExit(context.Background(), "exit-box")
		errCh <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SetExit to enter dialExitFn")
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Client.Close: %v", err)
	}

	select {
	case dialErr := <-dialCtxErrCh:
		if !errors.Is(dialErr, context.Canceled) {
			t.Fatalf("dialExitFn ctx.Err() after Client.Close = %v, want context.Canceled", dialErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight dialExitFn context was not canceled when parent Client closed")
	}

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("SetExit returned nil error after Client.Close, want non-nil error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SetExit did not return promptly when parent Client closed")
	}
}

type trackingProxyExitSession struct {
	closed atomic.Bool
}

func (s *trackingProxyExitSession) DialTCP(_ context.Context, host string, port uint16) (net.Conn, error) {
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		req, err := http.ReadRequest(bufio.NewReader(c2))
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
		body := fmt.Sprintf("exit:%s:%d", host, port)
		_, _ = fmt.Fprintf(c2, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	}()
	return c1, nil
}

func (s *trackingProxyExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("unused")
}

func (s *trackingProxyExitSession) Close() error {
	s.closed.Store(true)
	return nil
}

func TestNotifyNetworkChangeResetsProxyExitSessions(t *testing.T) {
	t.Parallel()
	signer, hostKeyLine := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	var (
		mu       sync.Mutex
		sessions []*trackingProxyExitSession
		dials    atomic.Int32
	)
	c.dialExitFn = func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
		dials.Add(1)
		sess := &trackingProxyExitSession{}
		mu.Lock()
		sessions = append(sessions, sess)
		mu.Unlock()
		return exit.DialResult{
			Session:  sess,
			PathKind: "direct-wan",
		}, nil
	}

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	defer p.Close()
	p.UpdateNodes([]Node{{Name: "exit-box", Status: "online", HostKey: hostKeyLine}})

	st, err := p.SetExit(context.Background(), "exit-box")
	if err != nil || st != "direct-wan" {
		t.Fatalf("SetExit(exit-box) = (%q, %v), want (\"direct-wan\", nil)", st, err)
	}
	if dials.Load() != 1 {
		t.Fatalf("dials after SetExit = %d, want 1", dials.Load())
	}
	mu.Lock()
	firstSess := sessions[0]
	mu.Unlock()
	if firstSess.closed.Load() {
		t.Fatal("first exit session unexpectedly closed before NotifyNetworkChange")
	}

	// NotifyNetworkChange must close the active exit session on the proxy.
	c.NotifyNetworkChange()
	if !firstSess.closed.Load() {
		t.Fatal("NotifyNetworkChange did not close active proxy exit session")
	}

	// Subsequent outbound request through the proxy must lazily redial the
	// preserved exit node selection.
	got := socks5HTTPGet(t, p.Addr(), []byte{0x00}, false, "", "", "example.com", 80, "/after-roam")
	if got != "exit:example.com:80" {
		t.Fatalf("post-NotifyNetworkChange body = %q, want %q", got, "exit:example.com:80")
	}
	if dials.Load() != 2 {
		t.Fatalf("dials after post-NotifyNetworkChange request = %d, want 2", dials.Load())
	}
}

type closableProxyExitSession struct {
	trackingProxyExitSession
	closedCh chan struct{}
}

func (s *closableProxyExitSession) Closed() <-chan struct{} { return s.closedCh }

func TestProxyResetClearsExitDegraded(t *testing.T) {
	t.Parallel()
	signer, hostKeyLine := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	sessClosed := make(chan struct{})
	c.dialExitFn = func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
		return exit.DialResult{
			Session:   &closableProxyExitSession{closedCh: sessClosed},
			PathKind:  "peer-relay",
			RelayName: "amp-1",
		}, nil
	}

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	defer p.Close()
	p.UpdateNodes([]Node{{Name: "exit-box", Status: "online", HostKey: hostKeyLine}})

	if _, err := p.SetExit(context.Background(), "exit-box"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}

	// Simulate the active peer-relay session dropping unexpectedly; the proxy's
	// exit.Client and c.dialer share the same degraded-relay tracker.
	close(sessClosed)
	waitUntil(t, 2*time.Second, "ExcludedPeerRelays(exit-box) == [amp-1]", func() bool {
		excl := c.dialer.ExcludedPeerRelays("exit-box")
		return len(excl) == 1 && excl[0] == "amp-1"
	})

	// p.Reset() must clear the shared degraded-relay ledger and invoke OnExitReset.
	if _, err := p.Reset(); err != nil {
		t.Fatalf("p.Reset: %v", err)
	}
	if excl := c.dialer.ExcludedPeerRelays("exit-box"); len(excl) != 0 {
		t.Fatalf("ExcludedPeerRelays(exit-box) after p.Reset() = %v, want empty", excl)
	}

	// Clearing exit via SetExit("") must also clear c.dialer's shared ledger.
	c.degradedRelays.Mark("exit-box", "AMP-2")
	if _, err := p.SetExit(context.Background(), ""); err != nil {
		t.Fatalf("p.SetExit clear: %v", err)
	}
	if excl := c.dialer.ExcludedPeerRelays("exit-box"); len(excl) != 0 {
		t.Fatalf("ExcludedPeerRelays(exit-box) after SetExit(\"\") = %v, want empty", excl)
	}

	// NotifyNetworkChange must clear c.degradedRelays even if c.dialer is nil.
	c.degradedRelays.Mark("exit-box", "AMP-3")
	c.mu.Lock()
	savedDialer := c.dialer
	c.dialer = nil
	c.mu.Unlock()
	c.NotifyNetworkChange()
	c.mu.Lock()
	c.dialer = savedDialer
	c.mu.Unlock()
	if excl := c.degradedRelays.Excluded("exit-box"); len(excl) != 0 {
		t.Fatalf("degradedRelays after NotifyNetworkChange(nil dialer) = %v, want empty", excl)
	}

	// Logout must clear stale degraded-relay entries so they do not leak across rooms.
	c.degradedRelays.Mark("exit-box", "AMP-4")
	if err := c.Logout(context.Background()); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if excl := c.degradedRelays.Excluded("exit-box"); len(excl) != 0 {
		t.Fatalf("degradedRelays after Logout = %v, want empty", excl)
	}
}

func TestListenProxySeedsRelayDirectHostsAndBypassIP(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)

	relayIP := netip.MustParseAddr("198.51.100.77")
	ampIP := netip.MustParseAddr("203.0.113.88")

	var (
		mu         sync.Mutex
		bypassSeen []netip.Addr
	)
	c, err := Open(context.Background(), Config{
		Relay:  "relay.custom.test:2222",
		Signer: signer,
		ResolveDirect: func(ctx context.Context, host string) (netip.Addr, error) {
			if host == "relay.custom.test" {
				return relayIP, nil
			}
			return netip.Addr{}, fmt.Errorf("unexpected host %q", host)
		},
		OnBypassIP: func(ip netip.Addr) {
			mu.Lock()
			bypassSeen = append(bypassSeen, ip)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	p1, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy p1: %v", err)
	}
	defer p1.Close()

	waitUntil(t, 2*time.Second, fmt.Sprintf("relay IP %s seeded into bypass set", relayIP), func() bool {
		return p1.isBypassIP(relayIP)
	})

	// Dynamic OnBypassIP propagates both to Config.OnBypassIP and active proxies.
	c.handleBypassIP(ampIP)
	if !p1.isBypassIP(ampIP) {
		t.Fatalf("p1.isBypassIP(%s) = false after handleBypassIP", ampIP)
	}
	mu.Lock()
	gotSeen := append([]netip.Addr(nil), bypassSeen...)
	mu.Unlock()
	if len(gotSeen) != 1 || gotSeen[0] != ampIP {
		t.Fatalf("Config.OnBypassIP received %v, want [%s]", gotSeen, ampIP)
	}

	// A proxy started after handleBypassIP immediately inherits recorded bypass IPs.
	p2, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy p2: %v", err)
	}
	defer p2.Close()
	if !p2.isBypassIP(ampIP) {
		t.Fatalf("p2.isBypassIP(%s) = false, want true (inherited)", ampIP)
	}
}

func TestProxySetRewriteHostsAndOriginKey(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	defer p.Close()

	p.SetRewriteHosts([]string{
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
		if got := p.shouldRewriteHost(tc.host, tc.port); got != tc.want {
			t.Errorf("shouldRewriteHost(%q, %q) = %v, want %v", tc.host, tc.port, got, tc.want)
		}
	}
	if !p.shouldRewriteTunn("LAPTOP.TUNN.", 5173) || p.shouldRewriteTunn("laptop.tunn", 8080) {
		t.Fatal("shouldRewriteTunn mismatch")
	}
	if got := rewriteOriginKey("dev.tunn", ""); got != "dev.tunn:80" {
		t.Fatalf("rewriteOriginKey(dev.tunn, \"\") = %q, want dev.tunn:80", got)
	}
	if got := rewriteOriginKey("example.com", "80"); got != "" {
		t.Fatalf("rewriteOriginKey(example.com, 80) = %q, want empty", got)
	}

	p.SetRewriteHosts(nil)
	if p.shouldRewriteHost("laptop.tunn", "5173") {
		t.Fatal("shouldRewriteHost still true after SetRewriteHosts(nil)")
	}
}

func TestProxySetExitValidationAndKeyRotation(t *testing.T) {
	t.Parallel()
	signer, hk1 := newEd25519Signer(t)
	_, hk2 := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	var (
		dialed []exit.ExitNode
		last   *trackingProxyExitSession
	)
	c.dialExitFn = func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
		dialed = append(dialed, node)
		last = &trackingProxyExitSession{}
		return exit.DialResult{Session: last, PathKind: "direct-wan"}, nil
	}

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	defer p.Close()

	p.UpdateNodes([]Node{
		{Name: "tokyo-vps", HostKey: hk1},
		{Name: "unpinned", HostKey: ""},
		{Name: "badkey", HostKey: "not-a-valid-key"},
	})

	if _, err := p.SetExit(context.Background(), "missing"); err == nil || !strings.Contains(err.Error(), "unknown exit node") {
		t.Fatalf("SetExit(missing) err = %v, want unknown exit node", err)
	}
	if _, err := p.SetExit(context.Background(), "unpinned"); err == nil || !strings.Contains(err.Error(), "no pinned host key") {
		t.Fatalf("SetExit(unpinned) err = %v, want no pinned host key", err)
	}
	if _, err := p.SetExit(context.Background(), "badkey"); err == nil || !strings.Contains(err.Error(), "no pinned host key") {
		t.Fatalf("SetExit(badkey) err = %v, want no pinned host key", err)
	}

	if got := p.SelectedExitNode(); got != "" {
		t.Fatalf("initial SelectedExitNode() = %q, want empty", got)
	}

	st, err := p.SetExit(context.Background(), "  TOKYO-VPS.tunn  ")
	if err != nil || st != string(exit.StatusDirectWAN) {
		t.Fatalf("SetExit(TOKYO-VPS.tunn) = (%q, %v), want (direct-wan, nil)", st, err)
	}
	if got := p.SelectedExitNode(); got != "tokyo-vps" {
		t.Fatalf("SelectedExitNode() = %q, want tokyo-vps", got)
	}
	if len(dialed) != 1 || dialed[0].Name != "tokyo-vps" || dialed[0].HostKey != hk1 {
		t.Fatalf("dialed = %+v, want tokyo-vps with pinned host key", dialed)
	}

	// Key rotation via UpdateNodes clears active exit session.
	sess1 := last
	p.UpdateNodes([]Node{{Name: "tokyo-vps", HostKey: hk2}})
	if p.SelectedExitNode() != "" || !sess1.closed.Load() {
		t.Fatalf("after key rotation: SelectedExitNode=%q closed=%v, want empty/true", p.SelectedExitNode(), sess1.closed.Load())
	}

	// Guard against nil receiver and nil exitClient.
	var nilProxy *Proxy
	if got := nilProxy.SelectedExitNode(); got != "" {
		t.Fatalf("nil Proxy SelectedExitNode() = %q, want empty", got)
	}
	bare := &Proxy{}
	if got := bare.SelectedExitNode(); got != "" {
		t.Fatalf("nil exitClient SelectedExitNode() = %q, want empty", got)
	}
	if _, err := bare.SetExit(context.Background(), "tokyo-vps"); err == nil {
		t.Fatal("nil exitClient SetExit returned nil error")
	}

	// Reset after Close returns ErrClosed.
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := p.Reset(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Reset after Close err = %v, want ErrClosed", err)
	}
}

func TestProxySetRewriteHostsEvictsActiveTunnel(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "ok:%s", r.Host)
	}))
	defer backend.Close()
	_, backendPortStr, _ := net.SplitHostPort(backend.Listener.Addr().String())

	signer, _ := newEd25519Signer(t)
	fn := startFakeSSHNode(t, signer.PublicKey())
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()
	c.nodeDialer = &localSSHNodeDialer{
		signer: signer,
		nodes:  map[string]*fakeSSHNode{"laptop": fn},
	}
	c.SetNodes([]Node{{Name: "laptop", Status: "online", HostKey: fn.hostKeyLine}})

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	defer p.Close()

	p.SetRewriteHosts([]string{"laptop.tunn:" + backendPortStr})

	conn, err := net.DialTimeout("tcp", p.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	target := "laptop.tunn:" + backendPortStr
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(conn)
	cResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || cResp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT failed: resp=%v err=%v", cResp, err)
	}
	if _, err := fmt.Fprintf(conn, "GET /ping HTTP/1.1\r\nHost: %s\r\n\r\n", target); err != nil {
		t.Fatalf("write GET: %v", err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read GET: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// Toggling rewrite OFF via SetRewriteHosts must evict the open tunnel.
	p.SetRewriteHosts(nil)

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected active *.tunn tunnel to be closed after SetRewriteHosts")
	}
}

type blockingNodeDialer struct {
	started   chan struct{}
	dialErrCh chan error
}

func (b *blockingNodeDialer) Dial(ctx context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	b.dialErrCh <- ctx.Err()
	return nil, nil, ctx.Err()
}

func TestProxyCloseCancelsInFlightNodeDial(t *testing.T) {
	t.Parallel()

	signer, hk := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	bd := &blockingNodeDialer{
		started:   make(chan struct{}, 1),
		dialErrCh: make(chan error, 1),
	}
	c.nodeDialer = bd
	c.SetNodes([]Node{{Name: "laptop", Status: "online", HostKey: hk}})

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}

	conn, err := net.DialTimeout("tcp", p.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "CONNECT laptop.tunn:80 HTTP/1.1\r\nHost: laptop.tunn:80\r\n\r\n"); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}

	select {
	case <-bd.started:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight node dial never started")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close() }()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Proxy.Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Proxy.Close deadlocked with in-flight node dial")
	}

	select {
	case err := <-bd.dialErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight dial ctx err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight node dial was not cancelled by Proxy.Close")
	}
}

func TestProxyDialTunnErrorMapping(t *testing.T) {
	t.Parallel()

	signer, _ := newEd25519Signer(t)
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	scfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(key.Marshal(), signer.PublicKey().Marshal()) {
				return nil, errors.New("unauthorized")
			}
			return nil, nil
		},
	}
	scfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				sc, chans, reqs, err := ssh.NewServerConn(conn, scfg)
				if err != nil {
					_ = conn.Close()
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					_ = nc.Reject(ssh.ConnectionFailed, "refused")
				}
			}(conn)
		}
	}()

	rejectNode := &fakeSSHNode{
		addr:        ln.Addr().String(),
		hostKeyLine: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey()))),
		pubKey:      hostSigner.PublicKey(),
	}

	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()
	c.nodeDialer = &localSSHNodeDialer{
		signer: signer,
		nodes:  map[string]*fakeSSHNode{"refused": rejectNode},
	}
	c.SetNodes([]Node{
		{Name: "refused", Status: "online", HostKey: rejectNode.hostKeyLine},
		{Name: "unpinned", Status: "online", HostKey: ""},
	})

	p, err := c.ListenProxy(context.Background(), "")
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	defer p.Close()

	_, err = p.dialTunn(context.Background(), "refused", 80)
	var se *exit.SOCKS5ReplyError
	if !errors.As(err, &se) || se.Code != exit.SOCKS5RepConnectionRefused {
		t.Fatalf("channel rejection err = %v (se=%+v), want SOCKS5RepConnectionRefused", err, se)
	}

	for _, node := range []string{"missing", "unpinned"} {
		se = nil
		_, err = p.dialTunn(context.Background(), node, 80)
		if !errors.As(err, &se) || se.Code != exit.SOCKS5RepHostUnreachable {
			t.Fatalf("dialTunn(%q) err = %v (se=%+v), want SOCKS5RepHostUnreachable", node, err, se)
		}
	}
}

func assertProxyWatchesClosed(t *testing.T, p *Proxy) {
	t.Helper()
	if p == nil {
		t.Fatal("expected non-nil Proxy to inspect watch state")
	}
	select {
	case <-p.serveDone:
	default:
		t.Fatalf("proxy serveDone is still open after close")
	}
	p.watchMu.Lock()
	closed := p.watchClosed
	stopWatch := p.stopWatch
	stopClientWatch := p.stopClientWatch
	p.watchMu.Unlock()
	if !closed {
		t.Fatalf("proxy watchClosed = false, want true")
	}
	if stopWatch != nil {
		t.Fatalf("proxy stopWatch != nil after Close (AfterFunc leak)")
	}
	if stopClientWatch != nil {
		t.Fatalf("proxy stopClientWatch != nil after Close (AfterFunc leak)")
	}
}

// Not parallel: installs package-level beforeProxyWatchHook test seam.
func TestListenProxyWatchRegistrationRaceDeterministic(t *testing.T) {
	t.Cleanup(func() { beforeProxyWatchHook = nil })

	newClient := func(t *testing.T) *Client {
		t.Helper()
		signer, _ := newEd25519Signer(t)
		c, err := Open(context.Background(), Config{
			Signer: signer,
			Logf:   func(string, ...any) {},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	assertNoClientProxies := func(t *testing.T, c *Client) {
		t.Helper()
		c.mu.RLock()
		n := len(c.proxies)
		c.mu.RUnlock()
		if n != 0 {
			t.Fatalf("len(c.proxies) = %d, want 0", n)
		}
	}

	t.Run("logout_wins_before_watch_registration", func(t *testing.T) {
		c := newClient(t)
		callerCtx, callerCancel := context.WithCancel(context.Background())
		defer callerCancel()

		var raced *Proxy
		beforeProxyWatchHook = func(p *Proxy) {
			raced = p
			if err := c.Logout(context.Background()); err != nil {
				t.Errorf("Logout: %v", err)
			}
		}
		defer func() { beforeProxyWatchHook = nil }()

		p, err := c.ListenProxy(callerCtx, "")
		if p != nil || !errors.Is(err, ErrNotPaired) {
			t.Fatalf("ListenProxy = (%v, %v), want (nil, ErrNotPaired)", p, err)
		}
		assertProxyWatchesClosed(t, raced)
		assertNoClientProxies(t, c)
	})

	t.Run("close_wins_before_watch_registration", func(t *testing.T) {
		c := newClient(t)
		callerCtx, callerCancel := context.WithCancel(context.Background())
		defer callerCancel()

		var raced *Proxy
		beforeProxyWatchHook = func(p *Proxy) {
			raced = p
			if err := c.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}
		defer func() { beforeProxyWatchHook = nil }()

		p, err := c.ListenProxy(callerCtx, "")
		if p != nil || !errors.Is(err, ErrClosed) {
			t.Fatalf("ListenProxy = (%v, %v), want (nil, ErrClosed)", p, err)
		}
		assertProxyWatchesClosed(t, raced)
		assertNoClientProxies(t, c)
	})

	t.Run("direct_proxy_close_before_watch_registration", func(t *testing.T) {
		c := newClient(t)
		callerCtx, callerCancel := context.WithCancel(context.Background())
		defer callerCancel()

		var raced *Proxy
		beforeProxyWatchHook = func(p *Proxy) {
			raced = p
			if err := p.Close(); err != nil {
				t.Errorf("Proxy.Close: %v", err)
			}
		}
		defer func() { beforeProxyWatchHook = nil }()

		p, err := c.ListenProxy(callerCtx, "")
		if p != nil || !errors.Is(err, ErrNotPaired) {
			t.Fatalf("ListenProxy = (%v, %v), want (nil, ErrNotPaired)", p, err)
		}
		assertProxyWatchesClosed(t, raced)
		assertNoClientProxies(t, c)
	})

	t.Run("pair_ctx_canceled_before_watch_registration", func(t *testing.T) {
		c := newClient(t)
		callerCtx, callerCancel := context.WithCancel(context.Background())
		defer callerCancel()

		var raced *Proxy
		beforeProxyWatchHook = func(p *Proxy) {
			raced = p
			c.mu.RLock()
			cancel := c.pairCancel
			c.mu.RUnlock()
			if cancel == nil {
				t.Errorf("expected non-nil pairCancel")
				return
			}
			cancel()
		}
		defer func() { beforeProxyWatchHook = nil }()

		p, err := c.ListenProxy(callerCtx, "")
		if p != nil || !errors.Is(err, ErrNotPaired) {
			t.Fatalf("ListenProxy = (%v, %v), want (nil, ErrNotPaired)", p, err)
		}
		assertProxyWatchesClosed(t, raced)
		assertNoClientProxies(t, c)
	})

	t.Run("caller_ctx_canceled_before_watch_registration", func(t *testing.T) {
		c := newClient(t)
		callerCtx, callerCancel := context.WithCancel(context.Background())

		var raced *Proxy
		beforeProxyWatchHook = func(p *Proxy) {
			raced = p
			callerCancel()
		}
		defer func() { beforeProxyWatchHook = nil }()

		p, err := c.ListenProxy(callerCtx, "")
		if p != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("ListenProxy = (%v, %v), want (nil, context.Canceled)", p, err)
		}
		assertProxyWatchesClosed(t, raced)
		assertNoClientProxies(t, c)
	})

	t.Run("close_priority_over_caller_ctx_cancel", func(t *testing.T) {
		c := newClient(t)
		callerCtx, callerCancel := context.WithCancel(context.Background())

		var raced *Proxy
		beforeProxyWatchHook = func(p *Proxy) {
			raced = p
			callerCancel()
			if err := c.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}
		defer func() { beforeProxyWatchHook = nil }()

		p, err := c.ListenProxy(callerCtx, "")
		if p != nil || !errors.Is(err, ErrClosed) {
			t.Fatalf("ListenProxy = (%v, %v), want (nil, ErrClosed)", p, err)
		}
		assertProxyWatchesClosed(t, raced)
		assertNoClientProxies(t, c)
	})

	t.Run("normal_close_clears_watch_hooks", func(t *testing.T) {
		c := newClient(t)
		callerCtx, callerCancel := context.WithCancel(context.Background())
		defer callerCancel()

		p, err := c.ListenProxy(callerCtx, "")
		if err != nil {
			t.Fatalf("ListenProxy: %v", err)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("Proxy.Close: %v", err)
		}
		assertProxyWatchesClosed(t, p)
		assertNoClientProxies(t, c)
	})
}

func TestListenProxyConcurrentCloseAndLogoutRace(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		wantErr  error
		teardown func(c *Client) error
	}{
		{
			name:    "vs_logout",
			wantErr: ErrNotPaired,
			teardown: func(c *Client) error {
				return c.Logout(context.Background())
			},
		},
		{
			name:    "vs_close",
			wantErr: ErrClosed,
			teardown: func(c *Client) error {
				return c.Close()
			},
		},
	}

	const iterations = 25
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			signer, _ := newEd25519Signer(t)
			for i := 0; i < iterations; i++ {
				c, err := Open(context.Background(), Config{
					Signer: signer,
					Logf:   func(string, ...any) {},
				})
				if err != nil {
					t.Fatalf("iter %d Open: %v", i, err)
				}
				callerCtx, callerCancel := context.WithCancel(context.Background())

				ready := make(chan struct{})
				var (
					p     *Proxy
					lpErr error
					tdErr error
					wg    sync.WaitGroup
				)
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-ready
					p, lpErr = c.ListenProxy(callerCtx, "")
				}()
				go func() {
					defer wg.Done()
					<-ready
					tdErr = tc.teardown(c)
				}()
				close(ready)
				wg.Wait()

				if tdErr != nil {
					callerCancel()
					_ = c.Close()
					t.Fatalf("iter %d teardown: %v", i, tdErr)
				}
				if lpErr != nil {
					if p != nil {
						callerCancel()
						_ = c.Close()
						t.Fatalf("iter %d ListenProxy returned non-nil proxy with err %v", i, lpErr)
					}
					if !errors.Is(lpErr, tc.wantErr) {
						callerCancel()
						_ = c.Close()
						t.Fatalf("iter %d ListenProxy err = %v, want %v", i, lpErr, tc.wantErr)
					}
				} else {
					if p == nil {
						callerCancel()
						_ = c.Close()
						t.Fatalf("iter %d ListenProxy returned (nil, nil)", i)
					}
					// If ListenProxy succeeded before teardown, teardown must have
					// already closed the proxy and cleared its AfterFunc hooks.
					assertProxyWatchesClosed(t, p)
				}

				c.mu.RLock()
				remaining := len(c.proxies)
				c.mu.RUnlock()
				if remaining != 0 {
					callerCancel()
					_ = c.Close()
					t.Fatalf("iter %d len(c.proxies) = %d, want 0", i, remaining)
				}

				callerCancel()
				_ = c.Close()
			}
		})
	}
}

// startControllableSSHNode starts an in-process fake SSH node whose global
// request handler (keepalive@openssh.com) can be toggled into a blackhole
// state to test Proxy.Resume() probing and eviction.
func startControllableSSHNode(t *testing.T, authorized ssh.PublicKey, stallKeepalive *atomic.Bool) *fakeSSHNode {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate controllable node key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new controllable node signer: %v", err)
	}
	cfg := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-fake-tnet-node",
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return nil, errors.New("unauthorized key")
			}
			return nil, nil
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen controllable ssh node: %v", err)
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
				go func() {
					for r := range reqs {
						if stallKeepalive != nil && stallKeepalive.Load() {
							_ = sc.Wait()
							return
						}
						if r.WantReply {
							_ = r.Reply(r.Type == "keepalive@openssh.com", nil)
						}
					}
				}()
				for nc := range chans {
					if nc.ChannelType() != "direct-tcpip" {
						_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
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
					target := net.JoinHostPort(d.Host, strconv.Itoa(int(d.Port)))
					ch, creqs, err := nc.Accept()
					if err != nil {
						continue
					}
					go ssh.DiscardRequests(creqs)
					backend, err := net.DialTimeout("tcp", target, 5*time.Second)
					if err != nil {
						_ = ch.Close()
						continue
					}
					go func() {
						defer ch.Close()
						defer backend.Close()
						done := make(chan struct{}, 2)
						go func() {
							_, _ = io.Copy(backend, ch)
							if tc, ok := backend.(*net.TCPConn); ok {
								_ = tc.CloseWrite()
							}
							done <- struct{}{}
						}()
						go func() {
							_, _ = io.Copy(ch, backend)
							_ = ch.CloseWrite()
							done <- struct{}{}
						}()
						<-done
						<-done
					}()
				}
			}(c)
		}
	}()

	return &fakeSSHNode{
		addr:        ln.Addr().String(),
		hostKeyLine: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey()))),
		pubKey:      hostSigner.PublicKey(),
	}
}

func dialSOCKS5Connect(t *testing.T, proxyAddr, targetHost string, targetPort uint16) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", proxyAddr, err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		_ = c.Close()
		t.Fatalf("write greeting: %v", err)
	}
	var chosen [2]byte
	if _, err := io.ReadFull(c, chosen[:]); err != nil {
		_ = c.Close()
		t.Fatalf("read greeting reply: %v", err)
	}
	var req []byte
	req = append(req, 0x05, 0x01, 0x00, 0x03, byte(len(targetHost)))
	req = append(req, targetHost...)
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], targetPort)
	req = append(req, portBuf[:]...)
	if _, err := c.Write(req); err != nil {
		_ = c.Close()
		t.Fatalf("write CONNECT: %v", err)
	}
	var rep [10]byte
	if _, err := io.ReadFull(c, rep[:]); err != nil {
		_ = c.Close()
		t.Fatalf("read CONNECT reply: %v", err)
	}
	if rep[0] != 0x05 || rep[1] != 0x00 {
		_ = c.Close()
		t.Fatalf("CONNECT reply = %x, want [05 00]", rep[:2])
	}
	return c
}

func TestProxyResume(t *testing.T) {
	t.Parallel()

	t.Run("preserves_live_sse_stream_and_drops_dead_node_without_disrupting_healthy", func(t *testing.T) {
		t.Parallel()
		signer, _ := newEd25519Signer(t)

		// SSE-style streaming HTTP backend for healthy node.
		sendEvent2 := make(chan struct{})
		sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, ok := w.(http.Flusher)
			if !ok {
				return
			}
			_, _ = io.WriteString(w, "data: event1\n\n")
			fl.Flush()
			select {
			case <-sendEvent2:
				_, _ = io.WriteString(w, "data: event2\n\n")
				fl.Flush()
			case <-r.Context().Done():
			}
		}))
		defer sseSrv.Close()
		ssePort := uint16(sseSrv.Listener.Addr().(*net.TCPAddr).Port)

		// Simple HTTP backend for blackhole node.
		simpleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "ok-blackhole")
		}))
		defer simpleSrv.Close()
		simplePort := uint16(simpleSrv.Listener.Addr().(*net.TCPAddr).Port)

		var stallBlackhole atomic.Bool
		healthyNode := startControllableSSHNode(t, signer.PublicKey(), nil)
		blackholeNode := startControllableSSHNode(t, signer.PublicKey(), &stallBlackhole)

		var mu sync.Mutex
		dialsByNode := map[string]int{}
		baseDialer := &localSSHNodeDialer{
			signer: signer,
			nodes: map[string]*fakeSSHNode{
				"healthy":   healthyNode,
				"blackhole": blackholeNode,
			},
		}
		countingDialer := &countingNodeDialer{
			base:        baseDialer,
			mu:          &mu,
			dialsByNode: dialsByNode,
		}

		c, err := Open(context.Background(), Config{Signer: signer})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer c.Close()
		c.nodeDialer = countingDialer

		p, err := c.ListenProxy(context.Background(), "")
		if err != nil {
			t.Fatalf("ListenProxy: %v", err)
		}
		defer p.Close()
		p.resumeProbeTimeout = 150 * time.Millisecond
		p.UpdateNodes([]Node{
			{Name: "healthy", HostKey: healthyNode.hostKeyLine},
			{Name: "blackhole", HostKey: blackholeNode.hostKeyLine},
		})
		origAddr := p.Addr()

		// 1. Open long-lived SSE stream through healthy.tunn.
		sseConn := dialSOCKS5Connect(t, origAddr, "healthy.tunn", ssePort)
		defer sseConn.Close()
		_, err = fmt.Fprintf(sseConn, "GET /events HTTP/1.1\r\nHost: healthy.tunn:%d\r\n\r\n", ssePort)
		if err != nil {
			t.Fatalf("write SSE request: %v", err)
		}
		sseBr := bufio.NewReader(sseConn)
		resp, err := http.ReadResponse(sseBr, nil)
		if err != nil {
			t.Fatalf("read SSE headers: %v", err)
		}
		defer resp.Body.Close()
		bodyBr := bufio.NewReader(resp.Body)
		ev1, err := bodyBr.ReadString('\n')
		if err != nil || ev1 != "data: event1\n" {
			t.Fatalf("SSE event1 = (%q, %v), want data: event1", ev1, err)
		}
		if _, err := bodyBr.ReadString('\n'); err != nil {
			t.Fatalf("SSE blank line 1: %v", err)
		}

		// 2. Warm blackhole.tunn pooled SSH client.
		if got := socks5HTTPGet(t, origAddr, []byte{0x00}, false, "", "", "blackhole.tunn", simplePort, "/warm"); got != "ok-blackhole" {
			t.Fatalf("blackhole warm = %q, want ok-blackhole", got)
		}

		// 3. Simulate blackholed transport on blackhole.tunn, then call Resume().
		stallBlackhole.Store(true)
		gotAddr, err := p.Resume()
		if err != nil {
			t.Fatalf("Proxy.Resume: %v", err)
		}
		if gotAddr != origAddr {
			t.Fatalf("Proxy.Resume addr = %q, want %q", gotAddr, origAddr)
		}

		// 4. Verify healthy.tunn SSE stream is completely uninterrupted!
		close(sendEvent2)
		ev2, err := bodyBr.ReadString('\n')
		if err != nil || ev2 != "data: event2\n" {
			t.Fatalf("SSE event2 after Resume = (%q, %v), want data: event2", ev2, err)
		}

		// 5. Restore blackhole node and verify subsequent request dials fresh!
		stallBlackhole.Store(false)
		if got := socks5HTTPGet(t, origAddr, []byte{0x00}, false, "", "", "blackhole.tunn", simplePort, "/fresh"); got != "ok-blackhole" {
			t.Fatalf("blackhole after Resume = %q, want ok-blackhole", got)
		}

		mu.Lock()
		healthyDials := dialsByNode["healthy"]
		blackholeDials := dialsByNode["blackhole"]
		mu.Unlock()
		if healthyDials != 1 {
			t.Fatalf("healthy dials = %d, want 1 (must stay pooled across Resume)", healthyDials)
		}
		if blackholeDials != 2 {
			t.Fatalf("blackhole dials = %d, want 2 (dead client must be dropped & redialed)", blackholeDials)
		}
	})

	t.Run("rebound_listener_resets_node_pool_and_returns_new_addr", func(t *testing.T) {
		t.Parallel()
		signer, _ := newEd25519Signer(t)

		simpleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}))
		defer simpleSrv.Close()
		simplePort := uint16(simpleSrv.Listener.Addr().(*net.TCPAddr).Port)

		node := startFakeSSHNode(t, signer.PublicKey())
		dialer := &localSSHNodeDialer{
			signer: signer,
			nodes:  map[string]*fakeSSHNode{"alpha": node},
		}

		c, err := Open(context.Background(), Config{Signer: signer})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer c.Close()
		c.nodeDialer = dialer

		p, err := c.ListenProxy(context.Background(), "")
		if err != nil {
			t.Fatalf("ListenProxy: %v", err)
		}
		defer p.Close()
		p.UpdateNodes([]Node{{Name: "alpha", HostKey: node.hostKeyLine}})

		if got := socks5HTTPGet(t, p.Addr(), []byte{0x00}, false, "", "", "alpha.tunn", simplePort, "/1"); got != "ok" {
			t.Fatalf("warm request = %q, want ok", got)
		}
		if dialer.dials.Load() != 1 {
			t.Fatalf("dials before rebound = %d, want 1", dialer.dials.Load())
		}

		// Simulate CheckAndEnsureListener falling back to Reset() (rebound == true).
		p.checkListener = func(time.Duration) (string, bool, error) {
			newAddr, err := p.mixed.Reset()
			return newAddr, err == nil, err
		}

		newAddr, err := p.Resume()
		if err != nil || newAddr == "" {
			t.Fatalf("Proxy.Resume(rebound) = (%q, %v)", newAddr, err)
		}

		// Node pool must have been reset, forcing a fresh dial.
		if got := socks5HTTPGet(t, newAddr, []byte{0x00}, false, "", "", "alpha.tunn", simplePort, "/2"); got != "ok" {
			t.Fatalf("request after rebound = %q, want ok", got)
		}
		if dialer.dials.Load() != 2 {
			t.Fatalf("dials after rebound = %d, want 2", dialer.dials.Load())
		}
	})

	t.Run("closed_proxy_returns_err_closed", func(t *testing.T) {
		t.Parallel()
		signer, _ := newEd25519Signer(t)
		c, err := Open(context.Background(), Config{Signer: signer})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer c.Close()

		p, err := c.ListenProxy(context.Background(), "")
		if err != nil {
			t.Fatalf("ListenProxy: %v", err)
		}
		_ = p.Close()
		if _, err := p.Resume(); !errors.Is(err, ErrClosed) {
			t.Fatalf("Proxy.Resume after Close = %v, want ErrClosed", err)
		}
	})
}

type countingNodeDialer struct {
	base        *localSSHNodeDialer
	mu          *sync.Mutex
	dialsByNode map[string]int
}

func (d *countingNodeDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	d.mu.Lock()
	d.dialsByNode[node]++
	d.mu.Unlock()
	return d.base.Dial(ctx, node, hostKey)
}
