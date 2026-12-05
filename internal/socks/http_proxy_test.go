package socks

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

type noopDialer struct{}

func (noopDialer) Dial(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
	return nil, nil, errors.New("unused in passthrough test")
}

func TestHTTPProxyAuthRequired(t *testing.T) {
	srv, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, _ = io.WriteString(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("got status %d, want 407", resp.StatusCode)
	}
}

func TestHTTPProxyPlainAndConnect(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("leaked Proxy-Authorization header")
		}
		_, _ = fmt.Fprintf(w, "hello %s", r.URL.Path)
	}))
	defer backend.Close()

	srv, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// 1. Plain HTTP via Go http.Client with authenticated HTTP proxy.
	proxyURL := &url.URL{
		Scheme: "http",
		User:   url.UserPassword(srv.Username(), srv.Password()),
		Host:   srv.Addr(),
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(backend.URL + "/ping")
	if err != nil {
		t.Fatalf("plain HTTP via proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "hello /ping" {
		t.Fatalf("got %q, want %q", string(body), "hello /ping")
	}

	// 2. CONNECT tunnel to the same backend.
	u, _ := url.Parse(backend.URL)
	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	auth := formatBasicProxyAuth(srv.Username(), srv.Password())
	_, _ = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", u.Host, u.Host, auth)
	br := bufio.NewReader(c)
	cResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT read response: %v", err)
	}
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", cResp.StatusCode)
	}
	_, _ = fmt.Fprintf(c, "GET /tunnel HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", u.Host)
	tResp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("tunneled GET: %v", err)
	}
	tBody, _ := io.ReadAll(tResp.Body)
	_ = tResp.Body.Close()
	if !strings.Contains(string(tBody), "hello /tunnel") {
		t.Fatalf("got %q, want hello /tunnel", string(tBody))
	}
}
