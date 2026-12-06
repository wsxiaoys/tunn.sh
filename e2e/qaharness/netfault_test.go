package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startEchoServer(t *testing.T) string {
	t.Helper()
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
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return ln.Addr().String()
}

func TestNetFaultCleanAndSlowAndDrop(t *testing.T) {
	echoAddr := startEchoServer(t)
	logPath := filepath.Join(t.TempDir(), "netfault.jsonl")

	p, err := StartNetFaultProxy(echoAddr, ProfileClean, logPath)
	if err != nil {
		t.Fatalf("StartNetFaultProxy: %v", err)
	}
	defer p.Close()

	// 1. Clean pass-through should be fast.
	c, err := net.DialTimeout("tcp", p.ListenAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()

	start := time.Now()
	if _, err := c.Write([]byte("ping-clean")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "ping-clean" {
		t.Fatalf("got %q, want ping-clean", string(buf[:n]))
	}
	if d := time.Since(start); d > 150*time.Millisecond {
		t.Fatalf("clean profile too slow: %v", d)
	}

	// 2. Switch to slow profile via HTTP control endpoint: RTT ~250ms ± 80ms (>= 140ms).
	reqBody := bytes.NewBufferString(`{"profile":"slow"}`)
	resp, err := http.Post(p.ControlURL()+"/profile", "application/json", reqBody)
	if err != nil {
		t.Fatalf("POST /profile: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /profile status = %d", resp.StatusCode)
	}

	start = time.Now()
	if _, err := c.Write([]byte("ping-slow")); err != nil {
		t.Fatal(err)
	}
	n, err = c.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "ping-slow" {
		t.Fatalf("got %q, want ping-slow", string(buf[:n]))
	}
	if d := time.Since(start); d < 140*time.Millisecond {
		t.Fatalf("slow profile too fast: %v (want >=140ms)", d)
	}

	// 3. Drop active connections via HTTP /drop.
	resp, err = http.Post(p.ControlURL()+"/drop", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /drop: %v", err)
	}
	var dropOut struct {
		Dropped int `json:"dropped"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&dropOut); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if dropOut.Dropped < 1 {
		t.Fatalf("expected >=1 dropped conn, got %d", dropOut.Dropped)
	}

	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = c.Read(buf)
	if err == nil {
		t.Fatal("expected read error after /drop, got nil")
	}

	// 4. Verify netfault.jsonl recorded events.
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{`"event":"start"`, `"event":"conn_open"`, `"event":"profile_change"`, `"event":"drop_conn"`} {
		if !strings.Contains(text, want) {
			t.Errorf("netfault.jsonl missing %s:\n%s", want, text)
		}
	}
}
