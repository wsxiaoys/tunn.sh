package ssh443

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

func shrinkMLKEMProbeTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := tlsMLKEMProbeTimeout
	tlsMLKEMProbeTimeout = d
	t.Cleanup(func() { tlsMLKEMProbeTimeout = old })
}

func startRelayTLSObserving(t *testing.T, admin ssh.Signer, dnsNames ...string) (addr string, hostKey ssh.PublicKey, roots *x509.CertPool, states func() []tls.ConnectionState) {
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
	baseHdl := edgehttp.New(edgehttp.Config{Mesh: m, HandleSSH: handleSSH}).Handler()

	var (
		mu  sync.Mutex
		got []tls.ConnectionState
	)
	cert, roots := selfSignedCert(t, dnsNames...)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			mu.Lock()
			got = append(got, *r.TLS)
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
	return strings.TrimPrefix(srv.URL, "https://"), hostKey, roots, func() []tls.ConnectionState {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

type middleboxMode int

const (
	middleboxRST middleboxMode = iota
	middleboxEOF
	middleboxStall
)

// startMiddleboxProxy listens on loopback TCP, inspects each connection's
// initial TLS ClientHello record size (5-byte header + payload), and simulates
// a DPI/middlebox that resets, closes, or silently stalls any ClientHello
// larger than maxRecordBytes while forwarding smaller ClientHellos to backend.
func startMiddleboxProxy(t *testing.T, backend string, mode middleboxMode, maxRecordBytes int) (addr string, attempts func() []int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		sizes    []int
		activeMu sync.Mutex
		active   = map[net.Conn]struct{}{}
	)
	track := func(c net.Conn) {
		activeMu.Lock()
		active[c] = struct{}{}
		activeMu.Unlock()
	}
	untrack := func(c net.Conn) {
		activeMu.Lock()
		delete(active, c)
		activeMu.Unlock()
	}
	t.Cleanup(func() {
		_ = ln.Close()
		activeMu.Lock()
		for c := range active {
			_ = c.Close()
		}
		activeMu.Unlock()
	})

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			track(c)
			go func(c net.Conn) {
				defer func() {
					untrack(c)
					_ = c.Close()
				}()

				var hdr [5]byte
				if _, err := io.ReadFull(c, hdr[:]); err != nil {
					return
				}
				recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
				payload := make([]byte, recLen)
				if _, err := io.ReadFull(c, payload); err != nil {
					return
				}
				totalLen := 5 + recLen
				mu.Lock()
				sizes = append(sizes, totalLen)
				mu.Unlock()

				if hdr[0] == 0x16 && totalLen > maxRecordBytes {
					switch mode {
					case middleboxRST:
						if tc, ok := c.(*net.TCPConn); ok {
							_ = tc.SetLinger(0)
						}
						return
					case middleboxEOF:
						return
					case middleboxStall:
						_, _ = io.Copy(io.Discard, c)
						return
					}
				}

				up, err := net.DialTimeout("tcp", backend, 5*time.Second)
				if err != nil {
					return
				}
				track(up)
				defer func() {
					untrack(up)
					_ = up.Close()
				}()

				if _, err := up.Write(hdr[:]); err != nil {
					return
				}
				if _, err := up.Write(payload); err != nil {
					return
				}
				done := make(chan struct{}, 2)
				go func() {
					_, _ = io.Copy(up, c)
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

	return ln.Addr().String(), func() []int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(sizes)
	}
}

// startCountingTCPProxy forwards every TCP connection verbatim to backend while
// counting how many TCP connections were attempted.
func startCountingTCPProxy(t *testing.T, backend string) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var count atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			count.Add(1)
			go func(c net.Conn) {
				defer c.Close()
				up, err := net.DialTimeout("tcp", backend, 5*time.Second)
				if err != nil {
					return
				}
				defer up.Close()
				done := make(chan struct{}, 2)
				go func() {
					_, _ = io.Copy(up, c)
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
	return ln.Addr().String(), &count
}

func TestDialTLSHealthyNegotiatesMLKEMFirstTry(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)
	backend, hostKey, roots, states := startRelayTLSObserving(t, key, "healthy.test")
	proxyAddr, conns := startCountingTCPProxy(t, backend)

	conn, err := DialTLS(context.Background(), proxyAddr, key, &tls.Config{
		ServerName: "healthy.test",
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("DialTLS: %v", err)
	}
	defer conn.Close()
	assertSSHExec(t, conn, proxyAddr, key, hostKey)

	if got := conns.Load(); got != 1 {
		t.Fatalf("TCP attempts = %d, want 1", got)
	}
	st := states()
	if len(st) != 1 {
		t.Fatalf("TLS handshakes = %d, want 1", len(st))
	}
	if st[0].CurveID != tls.X25519MLKEM768 {
		t.Fatalf("CurveID = %v, want %v (X25519MLKEM768)", st[0].CurveID, tls.X25519MLKEM768)
	}
}

func TestDialTLSMiddleboxFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode middleboxMode
	}{
		{"RST", middleboxRST},
		{"EOF", middleboxEOF},
		{"Stall", middleboxStall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProxyEnv(t)
			if tc.mode == middleboxStall {
				shrinkMLKEMProbeTimeout(t, 80*time.Millisecond)
				shrinkHandshakeTimeout(t, 3*time.Second)
			}

			key := testSigner(t)
			backend, hostKey, roots, states := startRelayTLSObserving(t, key, "middlebox.test")
			mbAddr, attempts := startMiddleboxProxy(t, backend, tc.mode, 1400)

			callerCfg := &tls.Config{
				ServerName: "middlebox.test",
				RootCAs:    roots,
				MinVersion: tls.VersionTLS12,
			}

			start := time.Now()
			conn, err := DialTLS(context.Background(), mbAddr, key, callerCfg)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("DialTLS (%s middlebox): %v", tc.name, err)
			}
			defer conn.Close()
			assertSSHExec(t, conn, mbAddr, key, hostKey)

			// Caller tls.Config must never be mutated.
			if callerCfg.CurvePreferences != nil || callerCfg.NextProtos != nil || callerCfg.ClientSessionCache != nil {
				t.Fatalf("caller tls.Config was mutated: curves=%v nextProtos=%v cache=%v",
					callerCfg.CurvePreferences, callerCfg.NextProtos, callerCfg.ClientSessionCache)
			}

			sizes := attempts()
			if len(sizes) != 2 {
				t.Fatalf("middlebox saw %d ClientHello attempts (%v), want 2", len(sizes), sizes)
			}
			if sizes[0] <= 1400 {
				t.Errorf("attempt 1 ClientHello = %d bytes, want > 1400 (ML-KEM)", sizes[0])
			}
			if sizes[1] >= 1200 {
				t.Errorf("attempt 2 ClientHello = %d bytes, want < 1200 (single TCP segment)", sizes[1])
			}

			st := states()
			if len(st) != 1 {
				t.Fatalf("backend TLS handshakes = %d, want 1", len(st))
			}
			if st[0].CurveID != tls.X25519 {
				t.Fatalf("fallback CurveID = %v, want %v (X25519)", st[0].CurveID, tls.X25519)
			}
			if tc.mode == middleboxStall && elapsed >= time.Second {
				t.Fatalf("stall fallback took %v, want < 1s", elapsed)
			}
		})
	}
}

func TestDialTLSMiddleboxFallbackViaHTTPProxy(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)
	backend, hostKey, roots, states := startRelayTLSObserving(t, key, "relay.invalid")
	mbAddr, attempts := startMiddleboxProxy(t, backend, middleboxRST, 1400)
	proxyAddr, records := startConnectProxy(t, connectProxyOpts{backend: mbAddr})

	t.Setenv("HTTPS_PROXY", "http://"+proxyAddr)

	conn, err := DialTLS(context.Background(), "relay.invalid:443", key, &tls.Config{
		ServerName: "relay.invalid",
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("DialTLS via proxy + middlebox: %v", err)
	}
	defer conn.Close()
	assertSSHExec(t, conn, "relay.invalid:443", key, hostKey)

	if recs := records(); len(recs) != 2 {
		t.Fatalf("HTTP proxy saw %d CONNECT requests, want 2 (initial + classic retry)", len(recs))
	}
	sizes := attempts()
	if len(sizes) != 2 || sizes[0] <= 1400 || sizes[1] >= 1200 {
		t.Fatalf("middlebox ClientHello sizes = %v, want [>1400, <1200]", sizes)
	}
	st := states()
	if len(st) != 1 || st[0].CurveID != tls.X25519 {
		t.Fatalf("backend states = %+v, want 1 handshake with X25519", st)
	}
}

func TestDialTLSHTTPSProxyMiddleboxFallback(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)
	backend, hostKey, backendRoots, backendStates := startRelayTLSObserving(t, key, "relay.invalid")

	proxyCert, proxyRoots := selfSignedCert(t, "proxy.local")
	rawProxyAddr, records := startConnectProxy(t, connectProxyOpts{
		backend: backend,
		tlsCert: &proxyCert,
	})
	mbProxyAddr, proxyAttempts := startMiddleboxProxy(t, rawProxyAddr, middleboxRST, 1400)

	oldTLS := proxyTLSConfig
	proxyTLSConfig = func(host string) *tls.Config {
		return &tls.Config{
			ServerName: host,
			RootCAs:    proxyRoots,
			MinVersion: tls.VersionTLS12,
		}
	}
	t.Cleanup(func() { proxyTLSConfig = oldTLS })

	t.Setenv("HTTPS_PROXY", "https://"+mbProxyAddr)

	conn, err := DialTLS(context.Background(), "relay.invalid:443", key, &tls.Config{
		ServerName: "relay.invalid",
		RootCAs:    backendRoots,
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("DialTLS via https proxy behind middlebox: %v", err)
	}
	defer conn.Close()
	assertSSHExec(t, conn, "relay.invalid:443", key, hostKey)

	sizes := proxyAttempts()
	if len(sizes) != 2 || sizes[0] <= 1400 || sizes[1] >= 1200 {
		t.Fatalf("proxy middlebox ClientHello sizes = %v, want [>1400, <1200]", sizes)
	}
	if recs := records(); len(recs) != 1 {
		t.Fatalf("https proxy saw %d CONNECT requests, want 1", len(recs))
	}
	// Inner TLS to the healthy backend still negotiates X25519MLKEM768.
	st := backendStates()
	if len(st) != 1 || st[0].CurveID != tls.X25519MLKEM768 {
		t.Fatalf("backend states = %+v, want 1 handshake with X25519MLKEM768", st)
	}
}

func TestDialTLSCertErrorsNeverFallback(t *testing.T) {
	t.Run("unknown authority", func(t *testing.T) {
		clearProxyEnv(t)
		key := testSigner(t)
		backend, _, _, _ := startRelayTLSObserving(t, key, "untrusted.test")
		_, wrongRoots := selfSignedCert(t, "other.test")
		proxyAddr, conns := startCountingTCPProxy(t, backend)

		conn, err := DialTLS(context.Background(), proxyAddr, key, &tls.Config{
			ServerName: "untrusted.test",
			RootCAs:    wrongRoots,
			MinVersion: tls.VersionTLS12,
		})
		if conn != nil {
			_ = conn.Close()
			t.Fatal("expected certificate verification error, got conn")
		}
		var unknownAuth x509.UnknownAuthorityError
		if !errors.As(err, &unknownAuth) {
			t.Fatalf("err = %v, want x509.UnknownAuthorityError", err)
		}
		if got := conns.Load(); got != 1 {
			t.Fatalf("TCP attempts = %d, want 1 (cert error must never retry)", got)
		}
	})

	t.Run("hostname mismatch", func(t *testing.T) {
		clearProxyEnv(t)
		key := testSigner(t)
		backend, _, roots, _ := startRelayTLSObserving(t, key, "expected.test")
		proxyAddr, conns := startCountingTCPProxy(t, backend)

		conn, err := DialTLS(context.Background(), proxyAddr, key, &tls.Config{
			ServerName: "wrong.test",
			RootCAs:    roots,
			MinVersion: tls.VersionTLS12,
		})
		if conn != nil {
			_ = conn.Close()
			t.Fatal("expected hostname mismatch error, got conn")
		}
		var hostErr x509.HostnameError
		if !errors.As(err, &hostErr) {
			t.Fatalf("err = %v, want x509.HostnameError", err)
		}
		if got := conns.Load(); got != 1 {
			t.Fatalf("TCP attempts = %d, want 1 (hostname mismatch must never retry)", got)
		}
	})
}

func TestDialTLSCanceledContextNeverFallback(t *testing.T) {
	clearProxyEnv(t)
	shrinkMLKEMProbeTimeout(t, 2*time.Second)
	key := testSigner(t)
	backend, _, roots, _ := startRelayTLSObserving(t, key, "cancel.test")
	mbAddr, attempts := startMiddleboxProxy(t, backend, middleboxStall, 1400)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(40*time.Millisecond, cancel)

	start := time.Now()
	conn, err := DialTLS(ctx, mbAddr, key, &tls.Config{
		ServerName: "cancel.test",
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	})
	elapsed := time.Since(start)
	if conn != nil {
		_ = conn.Close()
		t.Fatal("expected cancel error, got conn")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("canceled dial took %v, want < 500ms", elapsed)
	}
	if sizes := attempts(); len(sizes) != 1 {
		t.Fatalf("middlebox saw %d attempts (%v), want 1 (canceled ctx must not retry)", len(sizes), sizes)
	}
}

func TestDialTLSRespectsCallerCurvePreferences(t *testing.T) {
	t.Run("pinned ML-KEM does not fallback", func(t *testing.T) {
		clearProxyEnv(t)
		key := testSigner(t)
		backend, _, roots, _ := startRelayTLSObserving(t, key, "pinned.test")
		mbAddr, attempts := startMiddleboxProxy(t, backend, middleboxRST, 1400)

		pinned := []tls.CurveID{tls.X25519MLKEM768}
		callerCfg := &tls.Config{
			ServerName:       "pinned.test",
			RootCAs:          roots,
			MinVersion:       tls.VersionTLS12,
			CurvePreferences: pinned,
		}
		conn, err := DialTLS(context.Background(), mbAddr, key, callerCfg)
		if conn != nil {
			_ = conn.Close()
			t.Fatal("expected RST failure when ML-KEM is pinned, got conn")
		}
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if sizes := attempts(); len(sizes) != 1 {
			t.Fatalf("middlebox saw %d attempts (%v), want 1 (pinned curves must not retry)", len(sizes), sizes)
		}
		if !slices.Equal(callerCfg.CurvePreferences, []tls.CurveID{tls.X25519MLKEM768}) {
			t.Fatalf("caller CurvePreferences mutated: %v", callerCfg.CurvePreferences)
		}
	})

	t.Run("pinned P-256 honored without mutation", func(t *testing.T) {
		clearProxyEnv(t)
		key := testSigner(t)
		backend, hostKey, roots, states := startRelayTLSObserving(t, key, "p256.test")

		callerCfg := &tls.Config{
			ServerName:       "p256.test",
			RootCAs:          roots,
			MinVersion:       tls.VersionTLS12,
			CurvePreferences: []tls.CurveID{tls.CurveP256},
		}
		conn, err := DialTLS(context.Background(), backend, key, callerCfg)
		if err != nil {
			t.Fatalf("DialTLS: %v", err)
		}
		defer conn.Close()
		assertSSHExec(t, conn, backend, key, hostKey)

		st := states()
		if len(st) != 1 || st[0].CurveID != tls.CurveP256 {
			t.Fatalf("backend states = %+v, want 1 handshake with CurveP256", st)
		}
		if !slices.Equal(callerCfg.CurvePreferences, []tls.CurveID{tls.CurveP256}) {
			t.Fatalf("caller CurvePreferences mutated: %v", callerCfg.CurvePreferences)
		}
	})
}

func TestDialTLSSessionCacheDoesNotBloatFallbackClientHello(t *testing.T) {
	clearProxyEnv(t)
	key := testSigner(t)
	backend, hostKey, roots, _ := startRelayTLSObserving(t, key, "cached.test")

	cfg := &tls.Config{
		ServerName: "cached.test",
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	}

	// Populate the shared clientSessionCache on a healthy path first.
	c1, err := DialTLS(context.Background(), backend, key, cfg)
	if err != nil {
		t.Fatalf("healthy dial: %v", err)
	}
	assertSSHExec(t, c1, backend, key, hostKey)
	_ = c1.Close()

	// Now dial the same ServerName through a middlebox that resets >1400B.
	mbAddr, attempts := startMiddleboxProxy(t, backend, middleboxRST, 1400)
	c2, err := DialTLS(context.Background(), mbAddr, key, cfg)
	if err != nil {
		t.Fatalf("fallback dial with warm session cache: %v", err)
	}
	defer c2.Close()
	assertSSHExec(t, c2, mbAddr, key, hostKey)

	sizes := attempts()
	if len(sizes) != 2 {
		t.Fatalf("attempts = %v, want 2", sizes)
	}
	if sizes[1] >= 1200 {
		t.Fatalf("fallback ClientHello = %d bytes, want < 1200", sizes[1])
	}
}

func TestShouldFallbackToClassicTLSClassification(t *testing.T) {
	t.Parallel()
	bg := context.Background()
	canceled, cancel := context.WithCancel(bg)
	cancel()

	cases := []struct {
		name       string
		ctx        context.Context
		err        error
		probeState uint32
		want       bool
	}{
		{"nil error", bg, nil, probeStateWaiting, false},
		{"eof before server bytes", bg, io.EOF, probeStateWaiting, true},
		{"unexpected eof before server bytes", bg, io.ErrUnexpectedEOF, probeStateWaiting, true},
		{"econnreset before server bytes", bg, syscall.ECONNRESET, probeStateWaiting, true},
		{"epipe before server bytes", bg, syscall.EPIPE, probeStateWaiting, true},
		{"econnaborted before server bytes", bg, syscall.ECONNABORTED, probeStateWaiting, true},
		{"probe timeout with live parent ctx", bg, context.Canceled, probeStateTimedOut, true},
		{"probe timeout with canceled parent ctx", canceled, context.Canceled, probeStateTimedOut, false},
		{"econnreset after server bytes", bg, syscall.ECONNRESET, probeStateServer, false},
		{"eof after server bytes", bg, io.EOF, probeStateServer, false},
		{"unknown authority", bg, &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, probeStateWaiting, false},
		{"hostname mismatch", bg, x509.HostnameError{Host: "a.test"}, probeStateWaiting, false},
		{"tls alert", bg, tls.AlertError(40), probeStateWaiting, false},
		{"record header error", bg, tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, probeStateWaiting, false},
		{"probe timeout with unknown authority", bg, &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, probeStateTimedOut, false},
		{"probe timeout with hostname mismatch", bg, x509.HostnameError{Host: "a.test"}, probeStateTimedOut, false},
		{"probe timeout with tls alert", bg, tls.AlertError(40), probeStateTimedOut, false},
		{"probe timeout with record header error", bg, tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, probeStateTimedOut, false},
		{"canceled ctx with eof", canceled, io.EOF, probeStateWaiting, false},
	}
	for _, tc := range cases {
		if got := shouldFallbackToClassicTLS(tc.ctx, tc.err, tc.probeState); got != tc.want {
			t.Errorf("%s: shouldFallbackToClassicTLS = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDialTLSTightDeadlineCapsProbeBudget(t *testing.T) {
	clearProxyEnv(t)
	// Keep the default tlsMLKEMProbeTimeout (4s) unchanged and verify that a
	// tighter caller deadline caps the initial probe to remaining/2 so the
	// classic fallback completes well before the caller deadline expires.
	key := testSigner(t)
	backend, hostKey, roots, states := startRelayTLSObserving(t, key, "budget.test")
	mbAddr, attempts := startMiddleboxProxy(t, backend, middleboxStall, 1400)

	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()

	start := time.Now()
	conn, err := DialTLS(ctx, mbAddr, key, &tls.Config{
		ServerName: "budget.test",
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DialTLS with tight deadline against stalling middlebox: %v (elapsed %v)", err, elapsed)
	}
	defer conn.Close()
	assertSSHExec(t, conn, mbAddr, key, hostKey)

	if elapsed >= 2*time.Second {
		t.Fatalf("tight-deadline fallback took %v, want < 2s (probe budget should be capped at remaining/2)", elapsed)
	}
	sizes := attempts()
	if len(sizes) != 2 || sizes[0] <= 1400 || sizes[1] >= 1200 {
		t.Fatalf("middlebox ClientHello sizes = %v, want [>1400, <1200]", sizes)
	}
	st := states()
	if len(st) != 1 || st[0].CurveID != tls.X25519 {
		t.Fatalf("backend states = %+v, want 1 handshake with X25519", st)
	}
}
