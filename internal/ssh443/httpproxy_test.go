package ssh443

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// selfSignedCert generates a self-signed TLS certificate valid for dnsNames
// and IP 127.0.0.1, returning the server tls.Certificate and a client RootCAs
// pool that trusts it.
func selfSignedCert(t *testing.T, dnsNames ...string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        cert,
	}, pool
}

// startRelayTLS starts a real internal/edgehttp.Server over TLS with a cert
// valid for dnsNames, wired to a real SSH server.
func startRelayTLS(t *testing.T, admin ssh.Signer, dnsNames ...string) (addr string, hostKey ssh.PublicKey, roots *x509.CertPool) {
	t.Helper()
	handleSSH, hostKey := startSSHD(t)
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	if _, err := st.CreateRoom(store.KeyString(admin.PublicKey())); err != nil {
		t.Fatal(err)
	}
	cert, roots := selfSignedCert(t, dnsNames...)
	srv := httptest.NewUnstartedServer(edgehttp.New(edgehttp.Config{Mesh: m, HandleSSH: handleSSH}).Handler())
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "https://"), hostKey, roots
}

type connectProxyRecord struct {
	Target    string
	Host      string
	ProxyAuth string
}

type connectProxyOpts struct {
	// backend overrides the dial target (so tests can send CONNECT relay.invalid:443
	// and have the proxy forward to a local loopback test relay).
	backend string
	// rejectStatus, if non-zero, makes the proxy reject CONNECT with this HTTP status.
	rejectStatus int
	rejectText   string
	// tlsCert, if non-nil, serves the proxy itself over TLS (https:// proxy).
	tlsCert *tls.Certificate
}

// startConnectProxy starts a minimal HTTP CONNECT proxy for tests and returns
// its host:port address plus a getter for recorded CONNECT requests.
func startConnectProxy(t *testing.T, opts connectProxyOpts) (string, func() []connectProxyRecord) {
	t.Helper()
	var (
		ln  net.Listener
		err error
	)
	if opts.tlsCert != nil {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
			Certificates: []tls.Certificate{*opts.tlsCert},
		})
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu      sync.Mutex
		records []connectProxyRecord
	)

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				mu.Lock()
				records = append(records, connectProxyRecord{
					Target:    req.Host,
					Host:      req.Host,
					ProxyAuth: req.Header.Get("Proxy-Authorization"),
				})
				mu.Unlock()

				if req.Method != http.MethodConnect {
					_, _ = io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
					return
				}
				if opts.rejectStatus != 0 {
					text := opts.rejectText
					if text == "" {
						text = http.StatusText(opts.rejectStatus)
					}
					_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Length: 0\r\n\r\n", opts.rejectStatus, text)
					return
				}
				dialTarget := opts.backend
				if dialTarget == "" {
					dialTarget = req.Host
				}
				up, err := net.DialTimeout("tcp", dialTarget, 5*time.Second)
				if err != nil {
					_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer up.Close()
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")

				done := make(chan struct{}, 2)
				go func() {
					_, _ = io.Copy(up, br)
					done <- struct{}{}
				}()
				go func() {
					_, _ = io.Copy(c, up)
					done <- struct{}{}
				}()
				<-done
			}(c)
		}
	}()

	return ln.Addr().String(), func() []connectProxyRecord {
		mu.Lock()
		defer mu.Unlock()
		out := make([]connectProxyRecord, len(records))
		copy(out, records)
		return out
	}
}

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", ExcludeProxyEnv} {
		t.Setenv(k, "")
	}
}

// assertSSHExec runs `echo hello` over an already-dialed ssh443 net.Conn to
// prove the full TLS + WebSocket + SSH byte splice works end-to-end.
func assertSSHExec(t *testing.T, conn net.Conn, addr string, key ssh.Signer, hostKey ssh.PublicKey) {
	t.Helper()
	cc, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
	})
	if err != nil {
		t.Fatalf("ssh handshake: %v", err)
	}
	cl := ssh.NewClient(cc, chans, reqs)
	defer cl.Close()

	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := sess.Output("echo hello")
	if err != nil || string(out) != "hello\n" {
		t.Fatalf("exec = %q, %v; want hello\\n", out, err)
	}
}

// TestDialTLSThroughHTTPProxyUnresolvableHost proves that DialTLS routes
// through HTTPS_PROXY using HTTP CONNECT without any local DNS lookup of the
// target hostname (relay.invalid:443), and completes TLS + WebSocket + SSH.
func TestDialTLSThroughHTTPProxyUnresolvableHost(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)
	backend, hostKey, roots := startRelayTLS(t, key, "relay.invalid")
	proxyAddr, records := startConnectProxy(t, connectProxyOpts{backend: backend})

	t.Setenv("HTTPS_PROXY", "http://"+proxyAddr)

	conn, err := DialTLS(context.Background(), "relay.invalid:443", key, &tls.Config{
		ServerName: "relay.invalid",
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("DialTLS via proxy: %v", err)
	}
	defer conn.Close()

	assertSSHExec(t, conn, "relay.invalid:443", key, hostKey)

	recs := records()
	if len(recs) != 1 {
		t.Fatalf("proxy saw %d CONNECT requests, want 1", len(recs))
	}
	if recs[0].Target != "relay.invalid:443" {
		t.Errorf("CONNECT target = %q, want relay.invalid:443", recs[0].Target)
	}
	if recs[0].ProxyAuth != "" {
		t.Errorf("unexpected Proxy-Authorization = %q", recs[0].ProxyAuth)
	}
}

func TestDialTLSThroughHTTPProxyBasicAuth(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)
	backend, hostKey, roots := startRelayTLS(t, key, "relay.invalid")
	proxyAddr, records := startConnectProxy(t, connectProxyOpts{backend: backend})

	t.Setenv("HTTPS_PROXY", "http://alice:s3cr%3At@"+proxyAddr)

	conn, err := DialTLS(context.Background(), "relay.invalid:443", key, &tls.Config{
		ServerName: "relay.invalid",
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("DialTLS via auth proxy: %v", err)
	}
	defer conn.Close()

	assertSSHExec(t, conn, "relay.invalid:443", key, hostKey)

	recs := records()
	if len(recs) != 1 {
		t.Fatalf("proxy saw %d CONNECT requests, want 1", len(recs))
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cr:t"))
	if recs[0].ProxyAuth != wantAuth {
		t.Errorf("Proxy-Authorization = %q, want %q", recs[0].ProxyAuth, wantAuth)
	}
}

func TestDialThroughHTTPProxyRejected(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		text   string
	}{
		{"407", http.StatusProxyAuthRequired, "Proxy Authentication Required"},
		{"403", http.StatusForbidden, "Forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProxyEnv(t)
			proxyAddr, _ := startConnectProxy(t, connectProxyOpts{
				rejectStatus: tc.status,
				rejectText:   tc.text,
			})
			t.Setenv("HTTPS_PROXY", "http://"+proxyAddr)

			conn, err := DialTLS(context.Background(), "relay.invalid:443", testSigner(t), nil)
			if conn != nil {
				_ = conn.Close()
				t.Fatal("expected error, got conn")
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			want := fmt.Sprintf("ssh443: proxy connect relay.invalid:443: %d %s", tc.status, tc.text)
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want substring %q", err.Error(), want)
			}
		})
	}
}

func TestDialNoProxyBypassesProxy(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)
	// Use a reject-all proxy so any accidental proxy use fails immediately.
	proxyAddr, records := startConnectProxy(t, connectProxyOpts{rejectStatus: http.StatusForbidden})

	// Set up a direct WS relay on 127.0.0.1 and also verify explicit NO_PROXY
	// matching a non-loopback hostname bypasses the proxy.
	t.Setenv("HTTP_PROXY", "http://"+proxyAddr)
	t.Setenv("HTTPS_PROXY", "http://"+proxyAddr)
	t.Setenv("NO_PROXY", "relay.invalid")

	// Loopback relay: bypassed automatically and completes end-to-end.
	addr, hostKey := startRelay(t, key)
	conn, err := DialWS(context.Background(), addr, key)
	if err != nil {
		t.Fatalf("DialWS direct (loopback): %v", err)
	}
	defer conn.Close()
	assertSSHExec(t, conn, addr, key, hostKey)

	// Non-loopback host in NO_PROXY: proxy must NOT be contacted (the dial
	// attempts direct resolution of relay.invalid and fails without hitting proxy).
	if _, err := DialTLS(context.Background(), "relay.invalid:443", key, nil); err == nil {
		t.Fatal("expected direct dial to relay.invalid to fail")
	} else if strings.Contains(err.Error(), "proxy connect") {
		t.Fatalf("NO_PROXY host hit the proxy: %v", err)
	}

	if n := len(records()); n != 0 {
		t.Fatalf("proxy received %d requests despite NO_PROXY, want 0", n)
	}
}

func TestDialUnsupportedProxyScheme(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("HTTPS_PROXY", "socks5://127.0.0.1:1080")

	conn, err := DialTLS(context.Background(), "relay.invalid:443", testSigner(t), nil)
	if conn != nil {
		_ = conn.Close()
		t.Fatal("expected error for socks5 proxy")
	}
	if err == nil || !strings.Contains(err.Error(), `ssh443: unsupported proxy scheme "socks5"`) {
		t.Fatalf("err = %v, want unsupported proxy scheme", err)
	}
}

func TestDialWSThroughHTTPProxy(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)
	backend, hostKey := startRelay(t, key)
	proxyAddr, records := startConnectProxy(t, connectProxyOpts{backend: backend})

	t.Setenv("HTTP_PROXY", "http://"+proxyAddr)

	// Unresolvable hostname without explicit port -> defaults to :80 in CONNECT.
	conn, err := DialWS(context.Background(), "relay.invalid", key)
	if err != nil {
		t.Fatalf("DialWS via HTTP_PROXY: %v", err)
	}
	defer conn.Close()

	assertSSHExec(t, conn, "relay.invalid", key, hostKey)

	recs := records()
	if len(recs) != 1 {
		t.Fatalf("proxy saw %d CONNECT requests, want 1", len(recs))
	}
	if recs[0].Target != "relay.invalid:80" {
		t.Errorf("CONNECT target = %q, want relay.invalid:80", recs[0].Target)
	}
}

func TestDialTLSThroughHTTPSProxy(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)
	backend, hostKey, backendRoots := startRelayTLS(t, key, "relay.invalid")

	proxyCert, proxyRoots := selfSignedCert(t, "proxy.local")
	proxyAddr, records := startConnectProxy(t, connectProxyOpts{
		backend: backend,
		tlsCert: &proxyCert,
	})

	oldTLS := proxyTLSConfig
	proxyTLSConfig = func(host string) *tls.Config {
		return &tls.Config{
			ServerName: host,
			RootCAs:    proxyRoots,
			MinVersion: tls.VersionTLS12,
		}
	}
	t.Cleanup(func() { proxyTLSConfig = oldTLS })

	t.Setenv("HTTPS_PROXY", "https://"+proxyAddr)

	conn, err := DialTLS(context.Background(), "relay.invalid:443", key, &tls.Config{
		ServerName: "relay.invalid",
		RootCAs:    backendRoots,
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("DialTLS via https:// proxy: %v", err)
	}
	defer conn.Close()

	assertSSHExec(t, conn, "relay.invalid:443", key, hostKey)

	if n := len(records()); n != 1 {
		t.Fatalf("https proxy saw %d CONNECT requests, want 1", n)
	}
}

func TestDialStalledProxyIsBounded(t *testing.T) {
	clearProxyEnv(t)
	shrinkHandshakeTimeout(t, 150*time.Millisecond)
	proxyAddr := stalledListener(t)
	t.Setenv("HTTPS_PROXY", "http://"+proxyAddr)

	r := dialWithin(t, 5*time.Second, func() (net.Conn, error) {
		return DialTLS(context.Background(), "relay.invalid:443", testSigner(t), nil)
	})
	assertBounded(t, r, "stalled proxy")
}

func TestBufferedConnPreservesReadAhead(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	go func() {
		_, _ = b.Write([]byte("world"))
	}()

	bc := &bufferedConn{Conn: a, buf: []byte("hello ")}
	got := make([]byte, 11)
	if _, err := io.ReadFull(bc, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello world" {
		t.Fatalf("got %q, want %q", got, "hello world")
	}
}

func TestShouldUseProxy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		target  string
		noProxy string
		want    bool
	}{
		{"tunn.sh:443", "", true},
		{"localhost:443", "", false},
		{"127.0.0.1:443", "", false},
		{"[::1]:443", "", false},
		{"tunn.sh:443", "*", false},
		{"tunn.sh:443", "tunn.sh", false},
		{"edge.tunn.sh:443", "tunn.sh", false},
		{"edge.tunn.sh:443", ".tunn.sh", false},
		{"tunn.sh:443", ".tunn.sh", true},
		{"nottunn.sh:443", "tunn.sh", true},
		{"tunn.sh:443", "tunn.sh:443", false},
		{"tunn.sh:443", "tunn.sh:80", true},
		{"10.0.0.5:443", "10.0.0.0/8", false},
		{"192.168.1.5:443", "10.0.0.0/8", true},
		{"203.0.113.10:443", "203.0.113.10", false},
		{"203.0.113.10:443", "203.0.113.10:80", true},
	}
	for _, tc := range cases {
		if got := shouldUseProxy(tc.target, tc.noProxy); got != tc.want {
			t.Errorf("shouldUseProxy(%q, %q) = %v, want %v", tc.target, tc.noProxy, got, tc.want)
		}
	}
}

func TestExcludeProxyAddrLoopbackAliasesAndCleanup(t *testing.T) {
	clearProxyEnv(t)

	cleanup1 := ExcludeProxyAddr("127.0.0.1:22880")
	t.Cleanup(cleanup1)

	// Loopback aliases on the excluded port must be ignored for both ws and wss.
	excludedURLs := []string{
		"http://127.0.0.1:22880",
		"http://localhost:22880",
		"http://LOCALHOST.:22880",
		"http://sub.localhost:22880",
		"http://[::1]:22880",
		"http://127.0.0.2:22880",
		"https://[::1]:22880",
		"http://user:pass@localhost:22880",
		"127.0.0.1:22880",
	}
	for _, raw := range excludedURLs {
		t.Setenv("HTTPS_PROXY", raw)
		t.Setenv("HTTP_PROXY", raw)
		for _, scheme := range []string{"wss", "ws"} {
			if u, err := proxyFromEnv(scheme, "tunn.sh:443"); err != nil || u != nil {
				t.Errorf("proxyFromEnv(%s) with proxy %q = (%v, %v), want (nil, nil)", scheme, raw, u, err)
			}
		}
	}

	// Different loopback port or non-loopback proxy on the same port must still be selected.
	allowedURLs := []string{
		"http://127.0.0.1:3128",
		"http://localhost:3128",
		"http://[::1]:3128",
		"http://proxy.corp.example:22880",
	}
	for _, raw := range allowedURLs {
		t.Setenv("HTTPS_PROXY", raw)
		if u, err := proxyFromEnv("wss", "tunn.sh:443"); err != nil || u == nil {
			t.Errorf("proxyFromEnv(wss) with allowed proxy %q = (%v, %v), want non-nil proxy", raw, u, err)
		}
	}

	// Refcounted registration: a second registration keeps the exclusion active
	// until both cleanups run.
	cleanup2 := ExcludeProxyAddr("127.0.0.1:22880")
	t.Setenv("HTTPS_PROXY", "http://localhost:22880")
	cleanup1()
	cleanup1() // idempotent
	if u, err := proxyFromEnv("wss", "tunn.sh:443"); err != nil || u != nil {
		t.Fatalf("after first cleanup while refcount=1: got (%v, %v), want (nil, nil)", u, err)
	}
	cleanup2()
	if u, err := proxyFromEnv("wss", "tunn.sh:443"); err != nil || u == nil {
		t.Fatalf("after second cleanup: got (%v, %v), want non-nil proxy", u, err)
	}
}

func TestExcludeProxyEnvAndDialSkipsExcludedProxy(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)

	// Start a reject-all local proxy so any accidental use fails with 403 and records a hit.
	proxyAddr, records := startConnectProxy(t, connectProxyOpts{rejectStatus: http.StatusForbidden})
	_, port, err := net.SplitHostPort(proxyAddr)
	if err != nil {
		t.Fatal(err)
	}

	// Configure HTTPS_PROXY via localhost:<port>, and exclude 127.0.0.1:<port> via ExcludeProxyEnv
	// (matching what a child `tunn _ssh443` process inherits from `tunn up`).
	t.Setenv("HTTPS_PROXY", "http://localhost:"+port)
	t.Setenv(ExcludeProxyEnv, "127.0.0.1:9999,127.0.0.1:"+port)

	if u, err := proxyFromEnv("wss", "tunn.sh:443"); err != nil || u != nil {
		t.Fatalf("proxyFromEnv(wss) with ExcludeProxyEnv = (%v, %v), want (nil, nil)", u, err)
	}

	// DialTLS to unresolvable relay.invalid:443 must attempt direct dial and never touch the proxy.
	if _, err := DialTLS(context.Background(), "relay.invalid:443", key, nil); err == nil {
		t.Fatal("expected direct dial to relay.invalid to fail")
	} else if strings.Contains(err.Error(), "proxy connect") {
		t.Fatalf("excluded proxy was contacted: %v", err)
	}
	if n := len(records()); n != 0 {
		t.Fatalf("excluded proxy received %d CONNECT requests, want 0", n)
	}
}

// TestDialTLSSessionResumptionAndALPN verifies that DialTLS negotiates ALPN
// "http/1.1", resumes TLS sessions on repeat dials via the shared session
// cache, and never mutates the caller's *tls.Config.
func TestDialTLSSessionResumptionAndALPN(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)
	handleSSH, hostKey := startSSHD(t)
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	if _, err := st.CreateRoom(store.KeyString(key.PublicKey())); err != nil {
		t.Fatal(err)
	}

	var (
		mu      sync.Mutex
		states  []tls.ConnectionState
		baseHdl = edgehttp.New(edgehttp.Config{Mesh: m, HandleSSH: handleSSH}).Handler()
	)
	cert, roots := selfSignedCert(t, "resume.test")
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			mu.Lock()
			states = append(states, *r.TLS)
			mu.Unlock()
		}
		baseHdl.ServeHTTP(w, r)
	}))
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	addr := strings.TrimPrefix(srv.URL, "https://")
	callerCfg := &tls.Config{
		ServerName: "resume.test",
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	}

	// First dial: full handshake, ALPN http/1.1, populates session cache.
	c1, err := DialTLS(context.Background(), addr, key, callerCfg)
	if err != nil {
		t.Fatalf("first DialTLS: %v", err)
	}
	assertSSHExec(t, c1, addr, key, hostKey)
	_ = c1.Close()

	// Caller's tls.Config must not have been mutated.
	if len(callerCfg.NextProtos) != 0 || callerCfg.ClientSessionCache != nil {
		t.Fatalf("caller tls.Config was mutated: NextProtos=%v ClientSessionCache=%v", callerCfg.NextProtos, callerCfg.ClientSessionCache)
	}

	// Second dial: resumes TLS session from the shared cache.
	c2, err := DialTLS(context.Background(), addr, key, callerCfg)
	if err != nil {
		t.Fatalf("second DialTLS: %v", err)
	}
	assertSSHExec(t, c2, addr, key, hostKey)
	_ = c2.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(states) != 2 {
		t.Fatalf("recorded %d TLS states, want 2", len(states))
	}
	for i, cs := range states {
		if cs.NegotiatedProtocol != "http/1.1" {
			t.Errorf("dial %d: NegotiatedProtocol = %q, want %q", i+1, cs.NegotiatedProtocol, "http/1.1")
		}
	}
	if !states[1].DidResume {
		t.Fatalf("second dial DidResume = false, want true")
	}
}
