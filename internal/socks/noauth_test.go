package socks

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNoAuthCredentials(t *testing.T) {
	t.Parallel()

	noAuthSrv, err := Start(Config{Dialer: noopDialer{}, NoAuth: true})
	if err != nil {
		t.Fatalf("Start(NoAuth): %v", err)
	}
	defer noAuthSrv.Close()

	if got := noAuthSrv.Username(); got != "" {
		t.Fatalf("NoAuth Username() = %q, want empty", got)
	}
	if got := noAuthSrv.Password(); got != "" {
		t.Fatalf("NoAuth Password() = %q, want empty", got)
	}

	authSrv, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatalf("Start(auth): %v", err)
	}
	defer authSrv.Close()

	if authSrv.Username() == "" || authSrv.Password() == "" {
		t.Fatalf("auth-mode credentials must be non-empty: user=%q pass=%q", authSrv.Username(), authSrv.Password())
	}
	if authSrv.Username() == authSrv.Password() {
		t.Fatalf("auth-mode username and password must be distinct: %q", authSrv.Username())
	}
}

func socksConnectAndHTTPGet(t *testing.T, c net.Conn, targetHost string, targetPort uint16, path string) string {
	t.Helper()
	var req []byte
	req = append(req, socksVersion, cmdConnect, 0x00, atypDomain, byte(len(targetHost)))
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
	if rep[0] != socksVersion || rep[1] != repSuccess {
		t.Fatalf("CONNECT reply = %x, want repSuccess", rep[:2])
	}
	_, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s:%d\r\nConnection: close\r\n\r\n", path, targetHost, targetPort)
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
		t.Fatalf("read HTTP body: %v", err)
	}
	return string(body)
}

func TestNoAuthSOCKS5Methods(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "ok %s", r.URL.Path)
	}))
	defer backend.Close()
	u, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := Start(Config{Dialer: noopDialer{}, NoAuth: true})
	if err != nil {
		t.Fatalf("Start(NoAuth): %v", err)
	}
	defer srv.Close()

	t.Run("offer_only_0x00", func(t *testing.T) {
		c, err := net.Dial("tcp", srv.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))

		if _, err := c.Write([]byte{socksVersion, 1, methodNoAuth}); err != nil {
			t.Fatal(err)
		}
		var chosen [2]byte
		if _, err := io.ReadFull(c, chosen[:]); err != nil {
			t.Fatal(err)
		}
		if chosen != [2]byte{socksVersion, methodNoAuth} {
			t.Fatalf("chosen = %x, want [05 00]", chosen)
		}
		if got := socksConnectAndHTTPGet(t, c, host, uint16(portNum), "/noauth"); got != "ok /noauth" {
			t.Fatalf("body = %q, want %q", got, "ok /noauth")
		}
	})

	t.Run("offer_0x00_and_0x02_prefers_0x00", func(t *testing.T) {
		c, err := net.Dial("tcp", srv.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))

		if _, err := c.Write([]byte{socksVersion, 2, methodUserPass, methodNoAuth}); err != nil {
			t.Fatal(err)
		}
		var chosen [2]byte
		if _, err := io.ReadFull(c, chosen[:]); err != nil {
			t.Fatal(err)
		}
		if chosen != [2]byte{socksVersion, methodNoAuth} {
			t.Fatalf("chosen = %x, want [05 00]", chosen)
		}
		if got := socksConnectAndHTTPGet(t, c, host, uint16(portNum), "/prefer00"); got != "ok /prefer00" {
			t.Fatalf("body = %q, want %q", got, "ok /prefer00")
		}
	})

	for _, tc := range []struct {
		name string
		user string
		pass string
	}{
		{name: "offer_only_0x02_arbitrary_creds", user: "alice", pass: "secret"},
		{name: "offer_only_0x02_empty_creds", user: "", pass: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := net.Dial("tcp", srv.Addr())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))

			if _, err := c.Write([]byte{socksVersion, 1, methodUserPass}); err != nil {
				t.Fatal(err)
			}
			var chosen [2]byte
			if _, err := io.ReadFull(c, chosen[:]); err != nil {
				t.Fatal(err)
			}
			if chosen != [2]byte{socksVersion, methodUserPass} {
				t.Fatalf("chosen = %x, want [05 02]", chosen)
			}

			var authReq []byte
			authReq = append(authReq, authVersion, byte(len(tc.user)))
			authReq = append(authReq, tc.user...)
			authReq = append(authReq, byte(len(tc.pass)))
			authReq = append(authReq, tc.pass...)
			if _, err := c.Write(authReq); err != nil {
				t.Fatal(err)
			}
			var authRep [2]byte
			if _, err := io.ReadFull(c, authRep[:]); err != nil {
				t.Fatal(err)
			}
			if authRep != [2]byte{authVersion, 0x00} {
				t.Fatalf("authRep = %x, want [01 00]", authRep)
			}
			if got := socksConnectAndHTTPGet(t, c, host, uint16(portNum), "/"+tc.name); got != "ok /"+tc.name {
				t.Fatalf("body = %q, want %q", got, "ok /"+tc.name)
			}
		})
	}

	t.Run("offer_only_unsupported_method", func(t *testing.T) {
		c, err := net.Dial("tcp", srv.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))

		if _, err := c.Write([]byte{socksVersion, 1, 0x01}); err != nil {
			t.Fatal(err)
		}
		var chosen [2]byte
		if _, err := io.ReadFull(c, chosen[:]); err != nil {
			t.Fatal(err)
		}
		if chosen != [2]byte{socksVersion, methodNone} {
			t.Fatalf("chosen = %x, want [05 ff]", chosen)
		}
	})
}

func TestNoAuthHTTPProxy(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("leaked Proxy-Authorization header: %q", r.Header.Get("Proxy-Authorization"))
		}
		_, _ = fmt.Fprintf(w, "http-ok %s", r.URL.Path)
	}))
	defer backend.Close()

	srv, err := Start(Config{Dialer: noopDialer{}, NoAuth: true})
	if err != nil {
		t.Fatalf("Start(NoAuth): %v", err)
	}
	defer srv.Close()

	// 1. Plain HTTP absolute-URI request without Proxy-Authorization.
	proxyURL := &url.URL{Scheme: "http", Host: srv.Addr()}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(backend.URL + "/unauthed")
	if err != nil {
		t.Fatalf("plain HTTP without creds: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "http-ok /unauthed" {
		t.Fatalf("got %q, want %q", string(body), "http-ok /unauthed")
	}

	// 2. Plain HTTP absolute-URI request with arbitrary Proxy-Authorization still succeeds and strips header.
	proxyURLWithCreds := &url.URL{
		Scheme: "http",
		User:   url.UserPassword("ignored-user", "ignored-pass"),
		Host:   srv.Addr(),
	}
	clientWithCreds := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURLWithCreds)}}
	resp, err = clientWithCreds.Get(backend.URL + "/withcreds")
	if err != nil {
		t.Fatalf("plain HTTP with creds: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "http-ok /withcreds" {
		t.Fatalf("got %q, want %q", string(body), "http-ok /withcreds")
	}

	// 3. HTTP CONNECT without Proxy-Authorization.
	u, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))

	_, _ = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", u.Host, u.Host)
	br := bufio.NewReader(c)
	cResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT read response: %v", err)
	}
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", cResp.StatusCode)
	}
	_, _ = fmt.Fprintf(c, "GET /connect HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", u.Host)
	tResp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("tunneled GET: %v", err)
	}
	tBody, _ := io.ReadAll(tResp.Body)
	_ = tResp.Body.Close()
	if !strings.Contains(string(tBody), "http-ok /connect") {
		t.Fatalf("CONNECT body = %q, want http-ok /connect", string(tBody))
	}
}

func TestAuthModeRegressions(t *testing.T) {
	t.Parallel()

	srv, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatalf("Start(auth): %v", err)
	}
	defer srv.Close()

	t.Run("socks5_rejects_no_0x02", func(t *testing.T) {
		c, err := net.Dial("tcp", srv.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))

		if _, err := c.Write([]byte{socksVersion, 1, methodNoAuth}); err != nil {
			t.Fatal(err)
		}
		var chosen [2]byte
		if _, err := io.ReadFull(c, chosen[:]); err != nil {
			t.Fatal(err)
		}
		if chosen != [2]byte{socksVersion, methodNone} {
			t.Fatalf("chosen = %x, want [05 ff]", chosen)
		}
	})

	t.Run("socks5_rejects_bad_creds", func(t *testing.T) {
		c, err := net.Dial("tcp", srv.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))

		if _, err := c.Write([]byte{socksVersion, 1, methodUserPass}); err != nil {
			t.Fatal(err)
		}
		var chosen [2]byte
		if _, err := io.ReadFull(c, chosen[:]); err != nil {
			t.Fatal(err)
		}
		if chosen != [2]byte{socksVersion, methodUserPass} {
			t.Fatalf("chosen = %x, want [05 02]", chosen)
		}
		if _, err := c.Write([]byte{authVersion, 3, 'b', 'a', 'd', 4, 'p', 'a', 's', 's'}); err != nil {
			t.Fatal(err)
		}
		var authRep [2]byte
		if _, err := io.ReadFull(c, authRep[:]); err != nil {
			t.Fatal(err)
		}
		if authRep != [2]byte{authVersion, 0x01} {
			t.Fatalf("authRep = %x, want [01 01]", authRep)
		}
	})

	t.Run("http_407_without_creds", func(t *testing.T) {
		c, err := net.Dial("tcp", srv.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))

		_, _ = io.WriteString(c, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusProxyAuthRequired {
			t.Fatalf("status = %d, want 407", resp.StatusCode)
		}
	})
}
