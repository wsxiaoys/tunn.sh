// Package e2e is a true end-to-end test: it builds the tunn.sh binary, runs it
// as a subprocess, connects with the stock OpenSSH client using `ssh -D`, and
// measures real traffic through the SOCKS5 proxy.
//
// It requires the `ssh`, `ssh-keygen` binaries on PATH.
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var tunnBin string

func TestMain(m *testing.M) {
	root, err := filepath.Abs("..")
	if err != nil {
		panic(err)
	}
	dir, err := os.MkdirTemp("", "tunn-e2e-bin")
	if err != nil {
		panic(err)
	}
	tunnBin = filepath.Join(dir, "tunn.sh")

	build := exec.Command("go", "build", "-o", tunnBin, "./cmd/tunn.sh")
	build.Dir = root
	build.Stdout = os.Stdout
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "failed to build tunn.sh:", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}

	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// ---------------------------------------------------------------------------
// harness
// ---------------------------------------------------------------------------

type serverOpts struct {
	down     string
	up       string
	maxConns int
}

type tunnel struct {
	addr      string // SSH server address
	socksAddr string // local SOCKS5 address
	ssh       *exec.Cmd
	sshErr    *bytes.Buffer
}

func startServer(t *testing.T, opts serverOpts) (sshAddr string, keyPath string, closeFn func()) {
	t.Helper()

	dir := t.TempDir()
	hostKey := filepath.Join(dir, "host_ed25519")
	keyPath = filepath.Join(dir, "client_ed25519")

	// Client key + allowlist.
	run(t, "ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-f", keyPath)
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	allowed := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(allowed, pub, 0o600); err != nil {
		t.Fatal(err)
	}

	addr := freePort(t)
	cmd := exec.Command(tunnBin,
		"-addr", addr,
		"-host-key", hostKey,
		"-allowed-keys", allowed,
		"-down", opts.down,
		"-up", opts.up,
		"-max-conns", strconv.Itoa(opts.maxConns),
		"-tui=false",
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	if err := waitTCP(addr, 5*time.Second); err != nil {
		t.Fatalf("server did not come up: %v\n%s", err, out.String())
	}
	return addr, keyPath, func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
}

// startSSH launches `ssh -N -D` and waits until the SOCKS port is accepting.
func startSSH(t *testing.T, sshAddr, keyPath string) *tunnel {
	t.Helper()
	socksAddr := freePort(t)
	_, port, _ := net.SplitHostPort(sshAddr)

	cmd := exec.Command("ssh",
		"-i", keyPath,
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "IdentitiesOnly=yes",
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-N",
		"-D", socksAddr,
		"-p", port,
		"user@127.0.0.1",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tn := &tunnel{addr: sshAddr, socksAddr: socksAddr, ssh: cmd, sshErr: &stderr}
	t.Cleanup(func() { tn.stop() })

	if err := waitTCP(socksAddr, 8*time.Second); err != nil {
		t.Fatalf("ssh -D did not establish forward: %v\nssh stderr:\n%s", err, stderr.String())
	}
	return tn
}

func (t *tunnel) stop() {
	if t.ssh != nil && t.ssh.Process != nil {
		_ = t.ssh.Process.Kill()
		_, _ = t.ssh.Process.Wait()
		t.ssh = nil
	}
}

// socks5Connect dials dest through the SOCKS5 proxy at proxy.
func socks5Connect(proxy, dest string) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", proxy, 5*time.Second)
	if err != nil {
		return nil, err
	}

	// Greeting: version 5, one method, no-auth.
	if _, err := c.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		c.Close()
		return nil, err
	}
	greet := make([]byte, 2)
	if _, err := io.ReadFull(c, greet); err != nil {
		c.Close()
		return nil, err
	}
	if greet[0] != 0x05 || greet[1] != 0x00 {
		c.Close()
		return nil, fmt.Errorf("socks: bad greeting %v", greet)
	}

	host, portStr, err := net.SplitHostPort(dest)
	if err != nil {
		c.Close()
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		c.Close()
		return nil, err
	}

	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			c.Close()
			return nil, fmt.Errorf("socks: host too long")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(port>>8), byte(port))
	if _, err := c.Write(req); err != nil {
		c.Close()
		return nil, err
	}

	hdr := make([]byte, 4)
	if _, err := io.ReadFull(c, hdr); err != nil {
		c.Close()
		return nil, err
	}
	if hdr[0] != 0x05 {
		c.Close()
		return nil, fmt.Errorf("socks: bad version %d", hdr[0])
	}
	if hdr[1] != 0x00 {
		c.Close()
		return nil, fmt.Errorf("socks: connect failed, reply=%d", hdr[1])
	}
	var skip int
	switch hdr[3] {
	case 0x01:
		skip = 4
	case 0x04:
		skip = 16
	case 0x03:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			c.Close()
			return nil, err
		}
		skip = int(l[0])
	default:
		c.Close()
		return nil, fmt.Errorf("socks: bad atyp %d", hdr[3])
	}
	if _, err := io.ReadFull(c, make([]byte, skip+2)); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// startDownloadServer serves nbytes then closes, once per connection.
func startDownloadServer(t *testing.T, nbytes int) string {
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
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 32*1024)
				left := nbytes
				for left > 0 {
					n := len(buf)
					if n > left {
						n = left
					}
					w, err := c.Write(buf[:n])
					left -= w
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

type sinkResult struct {
	n   int64
	dur time.Duration
}

// startSinkServer reads every connection to EOF and reports bytes + the
// duration between the first and last byte (excluding the initial buffer
// head start).
func startSinkServer(t *testing.T) (string, <-chan sinkResult) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	results := make(chan sinkResult, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 32*1024)
				var total int64
				var first, last time.Time
				for {
					n, err := c.Read(buf)
					if n > 0 {
						if first.IsZero() {
							first = time.Now()
						}
						total += int64(n)
						last = time.Now()
					}
					if err != nil {
						break
					}
				}
				// Ack so the client can observe the server saw everything.
				_, _ = c.Write([]byte("ok"))
				results <- sinkResult{n: total, dur: last.Sub(first)}
			}(c)
		}
	}()
	return ln.Addr().String(), results
}

// ---------------------------------------------------------------------------
// tests
// ---------------------------------------------------------------------------

const mib = 1 << 20

// TestDownloadRate verifies FR2: aggregate download is capped, and a 4 MiB
// fetch lands within ~10% of the configured 2 MiB/s.
func TestDownloadRate(t *testing.T) {
	sshAddr, key, _ := startServer(t, serverOpts{down: "2MiB/s", up: "100MiB/s", maxConns: 1})
	tn := startSSH(t, sshAddr, key)
	dest := startDownloadServer(t, 4*mib)

	start := time.Now()
	c, err := socks5Connect(tn.socksAddr, dest)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	n, err := io.Copy(io.Discard, c)
	if err != nil && err != io.EOF {
		t.Fatalf("copy: %v", err)
	}
	elapsed := time.Since(start)

	if n != 4*mib {
		t.Fatalf("downloaded %d bytes, want %d", n, 4*mib)
	}
	rate := float64(n) / elapsed.Seconds()
	t.Logf("download: %d bytes in %v (%.2f MiB/s)", n, elapsed, rate/mib)
	assertRate(t, rate/mib, 2.0, 0.10)
}

// TestUploadRate verifies FR3: aggregate upload is capped, and 1 MiB travels at
// the configured 512 KiB/s.
func TestUploadRate(t *testing.T) {
	sshAddr, key, _ := startServer(t, serverOpts{down: "100MiB/s", up: "512KiB/s", maxConns: 1})
	tn := startSSH(t, sshAddr, key)
	dest, results := startSinkServer(t)

	c, err := socks5Connect(tn.socksAddr, dest)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	payload := make([]byte, mib)
	rand.New(rand.NewSource(1)).Read(payload)
	if _, err := c.Write(payload); err != nil {
		t.Fatal(err)
	}
	// Half-close so the sink sees EOF and can report.
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	_, _ = io.Copy(io.Discard, c) // wait for ack/EOF

	select {
	case r := <-results:
		if r.n != mib {
			t.Fatalf("sink received %d bytes, want %d", r.n, mib)
		}
		rate := float64(r.n) / r.dur.Seconds()
		t.Logf("upload: %d bytes in %v (%.2f MiB/s)", r.n, r.dur, rate/mib)
		assertRate(t, rate/mib, 0.5, 0.20)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for sink result")
	}
}

// TestSharedBucketAcrossChannels verifies FR4 / Plan A: two SOCKS channels on
// one session do not multiply the per-key cap.
func TestSharedBucketAcrossChannels(t *testing.T) {
	sshAddr, key, _ := startServer(t, serverOpts{down: "2MiB/s", up: "100MiB/s", maxConns: 1})
	tn := startSSH(t, sshAddr, key)
	dest := startDownloadServer(t, 2*mib)

	const channels = 2
	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, channels)
	for i := 0; i < channels; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := socks5Connect(tn.socksAddr, dest)
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			n, err := io.Copy(io.Discard, c)
			if err != nil && err != io.EOF {
				errs <- err
				return
			}
			if n != 2*mib {
				errs <- fmt.Errorf("channel downloaded %d bytes, want %d", n, 2*mib)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	elapsed := time.Since(start)

	total := int64(channels * 2 * mib)
	rate := float64(total) / elapsed.Seconds()
	t.Logf("shared: %d bytes over %d channels in %v (%.2f MiB/s aggregate)",
		total, channels, elapsed, rate/mib)
	// If the bucket were per-channel this would read ~4 MiB/s.
	assertRate(t, rate/mib, 2.0, 0.15)
}

// TestMaxConns verifies FR5: a second concurrent login with the same key is
// refused, and allowed again once the first disconnects.
func TestMaxConns(t *testing.T) {
	sshAddr, key, _ := startServer(t, serverOpts{down: "10MiB/s", up: "10MiB/s", maxConns: 1})
	first := startSSH(t, sshAddr, key)

	// Second login with the same key must fail.
	err := runSSH(t, sshAddr, key, 8*time.Second)
	if err == nil {
		t.Fatal("second concurrent login with same key succeeded, want refusal")
	}
	t.Logf("second login refused as expected: %v", err)

	// Drop the first and try again: should now succeed.
	first.stop()
	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		if lastErr = startSSHFail(t, sshAddr, key, 3*time.Second); lastErr == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if lastErr != nil {
		t.Fatalf("login after disconnect failed: %v", lastErr)
	}
}

// TestAllowlistRejectsUnknownKey verifies authorization comes from the key
// allowlist.
func TestAllowlistRejectsUnknownKey(t *testing.T) {
	sshAddr, _, _ := startServer(t, serverOpts{down: "10MiB/s", up: "10MiB/s", maxConns: 1})
	other := filepath.Join(t.TempDir(), "other")
	run(t, "ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-f", other)

	err := runSSH(t, sshAddr, other, 8*time.Second)
	if err == nil {
		t.Fatal("unknown key was accepted, want rejection")
	}
	t.Logf("unknown key rejected as expected: %v", err)
}

// TestPerDirectionIndependence verifies D4 / P2 acceptance: a large download
// does not starve upload; each direction tracks its own configured cap while
// both run at once.
func TestPerDirectionIndependence(t *testing.T) {
	sshAddr, key, _ := startServer(t, serverOpts{down: "2MiB/s", up: "512KiB/s", maxConns: 1})
	tn := startSSH(t, sshAddr, key)
	dlDest := startDownloadServer(t, 4*mib)
	sinkDest, results := startSinkServer(t)

	// Start the upload first so it overlaps the download.
	upConn, err := socks5Connect(tn.socksAddr, sinkDest)
	if err != nil {
		t.Fatal(err)
	}
	defer upConn.Close()
	payload := make([]byte, mib)
	upDone := make(chan error, 1)
	go func() {
		if _, err := upConn.Write(payload); err != nil {
			upDone <- err
			return
		}
		if cw, ok := upConn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		_, _ = io.Copy(io.Discard, upConn)
		upDone <- nil
	}()

	start := time.Now()
	dlConn, err := socks5Connect(tn.socksAddr, dlDest)
	if err != nil {
		t.Fatal(err)
	}
	defer dlConn.Close()
	n, err := io.Copy(io.Discard, dlConn)
	if err != nil && err != io.EOF {
		t.Fatalf("download copy: %v", err)
	}
	dlElapsed := time.Since(start)
	if n != 4*mib {
		t.Fatalf("downloaded %d bytes, want %d", n, 4*mib)
	}

	var up sinkResult
	select {
	case up = <-results:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for upload")
	}
	if err := <-upDone; err != nil {
		t.Fatalf("upload: %v", err)
	}

	downRate := float64(n) / dlElapsed.Seconds()
	upRate := float64(up.n) / up.dur.Seconds()
	t.Logf("simultaneous: down=%.2f MiB/s (want 2.00), up=%.2f MiB/s (want 0.50)",
		downRate/mib, upRate/mib)
	assertRate(t, downRate/mib, 2.0, 0.15)
	assertRate(t, upRate/mib, 0.5, 0.25)
}

// TestSessionStatus verifies P4: non-PTY session channels get the status view
// instead of being rejected, while direct-tcpip stays untouched.
func TestSessionStatus(t *testing.T) {
	sshAddr, key, _ := startServer(t, serverOpts{down: "2MiB/s", up: "512KiB/s", maxConns: 1})
	_, port, _ := net.SplitHostPort(sshAddr)

	cmd := exec.Command("ssh",
		"-i", key,
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "IdentitiesOnly=yes",
		"-o", "BatchMode=yes",
		"-T",
		"-p", port,
		"user@127.0.0.1", "echo", "hi",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("session failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "download cap") {
		t.Fatalf("session output missing status, got:\n%s", out)
	}
	t.Logf("session status:\n%s", out)
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// runSSH runs `ssh -N -D` and waits for it to exit. It returns nil only on a
// clean exit.
func runSSH(t *testing.T, sshAddr, key string, timeout time.Duration) error {
	t.Helper()
	socks := freePort(t)
	_, port, _ := net.SplitHostPort(sshAddr)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh",
		"-i", key,
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "IdentitiesOnly=yes",
		"-o", "BatchMode=yes",
		"-N", "-D", socks, "-p", port, "user@127.0.0.1",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// startSSHFail starts ssh and returns nil if it successfully establishes the
// forward, or an error otherwise.
func startSSHFail(t *testing.T, sshAddr, key string, timeout time.Duration) error {
	t.Helper()
	socks := freePort(t)
	_, port, _ := net.SplitHostPort(sshAddr)
	cmd := exec.Command("ssh",
		"-i", key,
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "IdentitiesOnly=yes",
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-N", "-D", socks, "-p", port, "user@127.0.0.1",
	)
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()
	return waitTCP(socks, timeout)
}

func assertRate(t *testing.T, got, want, tol float64) {
	t.Helper()
	lo, hi := want*(1-tol), want*(1+tol)
	if got < lo || got > hi {
		t.Fatalf("rate %.2f MiB/s outside [%.2f, %.2f] MiB/s (want %.2f +/- %.0f%%)",
			got, lo, hi, want, tol*100)
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func waitTCP(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for %s", addr)
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}
