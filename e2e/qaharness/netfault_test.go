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

func TestNetFaultTCPBlackholeExistingConns(t *testing.T) {
	echoAddr := startEchoServer(t)
	logPath := filepath.Join(t.TempDir(), "netfault.jsonl")

	p, err := StartNetFaultProxy(echoAddr, ProfileClean, logPath)
	if err != nil {
		t.Fatalf("StartNetFaultProxy: %v", err)
	}
	defer p.Close()

	// 1. Open existing connection c1 and verify it echoes cleanly.
	c1, err := net.DialTimeout("tcp", p.ListenAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer c1.Close()

	buf := make([]byte, 64)
	if _, err := c1.Write([]byte("before-bh")); err != nil {
		t.Fatal(err)
	}
	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := c1.Read(buf)
	if err != nil || string(buf[:n]) != "before-bh" {
		t.Fatalf("c1 pre-blackhole echo: n=%d err=%v got=%q", n, err, string(buf[:n]))
	}

	// 2. Blackhole existing connections for 25s without closing them.
	reqBody := bytes.NewBufferString(`{"mode":"existing_conns","duration_ms":25000}`)
	resp, err := http.Post(p.ControlURL()+"/tcp/blackhole", "application/json", reqBody)
	if err != nil {
		t.Fatalf("POST /tcp/blackhole: %v", err)
	}
	var bhOut struct {
		Mode            string `json:"mode"`
		BlackholedConns int    `json:"blackholed_conns"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&bhOut); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /tcp/blackhole status = %d", resp.StatusCode)
	}
	if bhOut.BlackholedConns != 1 {
		t.Fatalf("blackholed_conns = %d, want 1", bhOut.BlackholedConns)
	}

	// 3. Writes on c1 must stall (timeout, not EOF/RST).
	if _, err := c1.Write([]byte("during-bh")); err != nil {
		t.Fatal(err)
	}
	_ = c1.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	n, err = c1.Read(buf)
	if err == nil {
		t.Fatalf("expected c1 read timeout during blackhole, got %q", string(buf[:n]))
	}
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("expected timeout error on blackholed c1, got %v", err)
	}

	// 4. A new TCP connection c2 must pass cleanly while c1 is blackholed.
	c2, err := net.DialTimeout("tcp", p.ListenAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer c2.Close()

	if _, err := c2.Write([]byte("fresh-conn")); err != nil {
		t.Fatal(err)
	}
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err = c2.Read(buf)
	if err != nil || string(buf[:n]) != "fresh-conn" {
		t.Fatalf("c2 echo during c1 blackhole: n=%d err=%v got=%q", n, err, string(buf[:n]))
	}

	// 5. Resetting profile to clean must unblock c1 immediately (well under 25s).
	resetStart := time.Now()
	resp, err = http.Post(p.ControlURL()+"/profile", "application/json", bytes.NewBufferString(`{"profile":"clean"}`))
	if err != nil {
		t.Fatalf("POST /profile clean: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /profile clean status = %d", resp.StatusCode)
	}

	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err = c1.Read(buf)
	if err != nil || string(buf[:n]) != "during-bh" {
		t.Fatalf("c1 echo after clean reset: n=%d err=%v got=%q", n, err, string(buf[:n]))
	}
	if d := time.Since(resetStart); d > 1*time.Second {
		t.Fatalf("c1 took too long to unblock after clean reset: %v", d)
	}

	// 6. Verify netfault.jsonl recorded tcp_blackhole event.
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{`"event":"tcp_blackhole"`, `"note":"blackholed_conns=1"`} {
		if !strings.Contains(text, want) {
			t.Errorf("netfault.jsonl missing %s:\n%s", want, text)
		}
	}
}
