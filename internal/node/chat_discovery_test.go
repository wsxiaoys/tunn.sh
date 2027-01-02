package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/muxer/muxertest"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func writeChatJSON(t *testing.T, stateDir string, content string, modTime time.Time) string {
	t.Helper()
	path := filepath.Join(stateDir, chatDiscoveryFilename)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write chat.json: %v", err)
	}
	if !modTime.IsZero() {
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			t.Fatalf("chtimes chat.json: %v", err)
		}
	}
	return path
}

func TestChatDiscoveryAbsentZeroProbes(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	var reads, pidCalls, probes atomic.Int32
	d := &chatDiscovery{
		stateDir: func() string { return stateDir },
		readFile: func(p string) ([]byte, error) {
			reads.Add(1)
			return os.ReadFile(p)
		},
		pidAlive: func(int) bool {
			pidCalls.Add(1)
			return true
		},
		httpClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				probes.Add(1)
				return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":123}`), nil
			}),
		},
	}

	for range 3 {
		if got := d.discover(context.Background()); got != 0 {
			t.Fatalf("discover(absent) = %d, want 0", got)
		}
	}
	if reads.Load() != 0 || pidCalls.Load() != 0 || probes.Load() != 0 {
		t.Fatalf("counts = (reads=%d pid=%d probes=%d), want all 0", reads.Load(), pidCalls.Load(), probes.Load())
	}

	// Non-regular directory, empty file, and oversized file must all return 0
	// without issuing any HTTP probe.
	chatPath := filepath.Join(stateDir, chatDiscoveryFilename)
	if err := os.Mkdir(chatPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := d.discover(context.Background()); got != 0 {
		t.Fatalf("discover(dir) = %d, want 0", got)
	}
	if err := os.Remove(chatPath); err != nil {
		t.Fatal(err)
	}

	writeChatJSON(t, stateDir, "", time.Time{})
	if got := d.discover(context.Background()); got != 0 {
		t.Fatalf("discover(empty) = %d, want 0", got)
	}

	writeChatJSON(t, stateDir, strings.Repeat("x", chatInfoMaxBytes+1), time.Time{})
	if got := d.discover(context.Background()); got != 0 {
		t.Fatalf("discover(oversized) = %d, want 0", got)
	}
	if reads.Load() != 0 || pidCalls.Load() != 0 || probes.Load() != 0 {
		t.Fatalf("counts after non-regular/empty/oversized = (reads=%d pid=%d probes=%d), want all 0", reads.Load(), pidCalls.Load(), probes.Load())
	}
}

func TestChatDiscoveryMetadataAndProbeCache(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	clk := newTestClock()
	var reads, probes atomic.Int32

	d := &chatDiscovery{
		stateDir: func() string { return stateDir },
		readFile: func(p string) ([]byte, error) {
			reads.Add(1)
			return os.ReadFile(p)
		},
		pidAlive: func(pid int) bool { return pid == 4242 || pid == 5353 },
		now:      clk.Now,
		httpClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				probes.Add(1)
				if strings.Contains(r.URL.Host, ":7318") {
					return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":4242}`), nil
				}
				if strings.Contains(r.URL.Host, ":7399") {
					return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":5353}`), nil
				}
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}),
		},
	}

	t0 := time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC)
	writeChatJSON(t, stateDir, `{"service":"tunn-sh-chat","pid":4242,"port":7318,"host":"127.0.0.1"}`, t0)

	if got := d.discover(context.Background()); got != 7318 {
		t.Fatalf("first discover = %d, want 7318", got)
	}
	if reads.Load() != 1 || probes.Load() != 1 {
		t.Fatalf("after first discover: reads=%d probes=%d, want 1, 1", reads.Load(), probes.Load())
	}

	// Repeated polls within TTL must hit both metadata and probe caches.
	clk.Advance(19 * time.Second)
	for range 4 {
		if got := d.discover(context.Background()); got != 7318 {
			t.Fatalf("cached discover = %d, want 7318", got)
		}
	}
	if reads.Load() != 1 || probes.Load() != 1 {
		t.Fatalf("after cached polls: reads=%d probes=%d, want 1, 1", reads.Load(), probes.Load())
	}

	// Advancing past positive TTL re-probes without re-reading unchanged chat.json.
	clk.Advance(2 * time.Second)
	if got := d.discover(context.Background()); got != 7318 {
		t.Fatalf("post-TTL discover = %d, want 7318", got)
	}
	if reads.Load() != 1 || probes.Load() != 2 {
		t.Fatalf("after TTL expiry: reads=%d probes=%d, want 1, 2", reads.Load(), probes.Load())
	}

	// Replacing chat.json with a new mtime/port invalidates immediately.
	writeChatJSON(t, stateDir, `{"service":"tunn-sh-chat","pid":5353,"port":7399,"host":"127.0.0.1"}`, t0.Add(time.Second))
	if got := d.discover(context.Background()); got != 7399 {
		t.Fatalf("restarted discover = %d, want 7399", got)
	}
	if reads.Load() != 2 || probes.Load() != 3 {
		t.Fatalf("after restart: reads=%d probes=%d, want 2, 3", reads.Load(), probes.Load())
	}

	// Removing chat.json clears cache and returns 0 with zero new probes.
	if err := os.Remove(filepath.Join(stateDir, chatDiscoveryFilename)); err != nil {
		t.Fatal(err)
	}
	if got := d.discover(context.Background()); got != 0 {
		t.Fatalf("after delete discover = %d, want 0", got)
	}
	if probes.Load() != 3 {
		t.Fatalf("probes after delete = %d, want 3", probes.Load())
	}
}

func TestChatDiscoveryValidationRejectsInvalidFiles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{"malformed_json", `{not-json`},
		{"missing_service", `{"pid":123,"port":7318,"host":"127.0.0.1"}`},
		{"wrong_service", `{"service":"ovis","pid":123,"port":7318,"host":"127.0.0.1"}`},
		{"wrong_service_case", `{"service":"TUNN-SH-CHAT","pid":123,"port":7318,"host":"127.0.0.1"}`},
		{"pid_zero", `{"service":"tunn-sh-chat","pid":0,"port":7318,"host":"127.0.0.1"}`},
		{"pid_negative", `{"service":"tunn-sh-chat","pid":-7,"port":7318,"host":"127.0.0.1"}`},
		{"port_zero", `{"service":"tunn-sh-chat","pid":123,"port":0,"host":"127.0.0.1"}`},
		{"port_negative", `{"service":"tunn-sh-chat","pid":123,"port":-1,"host":"127.0.0.1"}`},
		{"port_overflow", `{"service":"tunn-sh-chat","pid":123,"port":65536,"host":"127.0.0.1"}`},
		{"host_lan_ip", `{"service":"tunn-sh-chat","pid":123,"port":7318,"host":"192.168.1.50"}`},
		{"host_private_10", `{"service":"tunn-sh-chat","pid":123,"port":7318,"host":"10.0.0.5"}`},
		{"host_other_loopback", `{"service":"tunn-sh-chat","pid":123,"port":7318,"host":"127.0.0.2"}`},
		{"host_remote_domain", `{"service":"tunn-sh-chat","pid":123,"port":7318,"host":"evil.example"}`},
		{"host_ipv6_link_local", `{"service":"tunn-sh-chat","pid":123,"port":7318,"host":"fe80::1"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			writeChatJSON(t, stateDir, tc.body, time.Time{})
			var pidCalls, probes atomic.Int32
			d := &chatDiscovery{
				stateDir: func() string { return stateDir },
				pidAlive: func(int) bool {
					pidCalls.Add(1)
					return true
				},
				httpClient: &http.Client{
					Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
						probes.Add(1)
						return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":123}`), nil
					}),
				},
			}
			if got := d.discover(context.Background()); got != 0 {
				t.Fatalf("discover(%s) = %d, want 0", tc.name, got)
			}
			if pidCalls.Load() != 0 || probes.Load() != 0 {
				t.Fatalf("%s invoked pidAlive=%d probes=%d, want 0, 0", tc.name, pidCalls.Load(), probes.Load())
			}
		})
	}
}

func TestChatDiscoveryAcceptedHostsAndProbeURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		host    string
		wantURL string
	}{
		{"", "http://127.0.0.1:7318/api/health?quick=1"},
		{"127.0.0.1", "http://127.0.0.1:7318/api/health?quick=1"},
		{"localhost", "http://127.0.0.1:7318/api/health?quick=1"},
		{"LOCALHOST", "http://127.0.0.1:7318/api/health?quick=1"},
		{"0.0.0.0", "http://127.0.0.1:7318/api/health?quick=1"},
		{"::1", "http://[::1]:7318/api/health?quick=1"},
		{"::", "http://[::1]:7318/api/health?quick=1"},
	}

	for _, tc := range cases {
		t.Run("host_"+tc.host, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			payload := fmt.Sprintf(`{"service":"tunn-sh-chat","pid":100,"port":7318,"host":%q}`, tc.host)
			writeChatJSON(t, stateDir, payload, time.Time{})
			var gotURL string
			d := &chatDiscovery{
				stateDir: func() string { return stateDir },
				pidAlive: func(int) bool { return true },
				httpClient: &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						gotURL = r.URL.String()
						return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":100}`), nil
					}),
				},
			}
			if got := d.discover(context.Background()); got != 7318 {
				t.Fatalf("discover(host=%q) = %d, want 7318", tc.host, got)
			}
			if gotURL != tc.wantURL {
				t.Fatalf("probe URL = %q, want %q", gotURL, tc.wantURL)
			}
		})
	}
}

func TestChatDiscoveryPIDDeadInvalidatesCachedProbe(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	clk := newTestClock()
	writeChatJSON(t, stateDir, `{"service":"tunn-sh-chat","pid":4242,"port":7318,"host":"127.0.0.1"}`, time.Time{})

	var alive atomic.Bool
	alive.Store(true)
	var healthPID atomic.Int32
	healthPID.Store(4242)
	var probes atomic.Int32

	d := &chatDiscovery{
		stateDir: func() string { return stateDir },
		pidAlive: func(pid int) bool { return pid == 4242 && alive.Load() },
		now:      clk.Now,
		httpClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				probes.Add(1)
				return jsonResponse(http.StatusOK, fmt.Sprintf(`{"ok":true,"service":"tunn-sh-chat","pid":%d}`, healthPID.Load())), nil
			}),
		},
	}

	if got := d.discover(context.Background()); got != 7318 {
		t.Fatalf("initial discover = %d, want 7318", got)
	}
	if probes.Load() != 1 {
		t.Fatalf("probes = %d, want 1", probes.Load())
	}

	// Process dies within positive TTL: immediately returns 0 without probing
	// and invalidates the cached positive probe.
	alive.Store(false)
	if got := d.discover(context.Background()); got != 0 {
		t.Fatalf("dead PID discover = %d, want 0", got)
	}
	if probes.Load() != 1 {
		t.Fatalf("probes after dead PID = %d, want 1", probes.Load())
	}

	// PID gets reused by another process (health reports mismatched PID): must
	// re-probe rather than returning the invalidated positive cache.
	alive.Store(true)
	healthPID.Store(9999)
	if got := d.discover(context.Background()); got != 0 {
		t.Fatalf("reused PID discover = %d, want 0", got)
	}
	if probes.Load() != 2 {
		t.Fatalf("probes after PID reuse = %d, want 2", probes.Load())
	}
}

func TestChatDiscoveryHealthValidationAndNegativeTTL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		status   int
		body     string
		err      error
		wantPort int
	}{
		{"ok_matching_pid", http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":321}`, nil, 7318},
		{"ok_omitted_pid", http.StatusOK, `{"ok":true,"service":"tunn-sh-chat"}`, nil, 7318},
		{"ok_zero_pid", http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":0}`, nil, 7318},
		{"mismatched_pid", http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":999}`, nil, 0},
		{"negative_pid", http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":-1}`, nil, 0},
		{"ok_false", http.StatusOK, `{"ok":false,"service":"tunn-sh-chat","pid":321}`, nil, 0},
		{"wrong_service", http.StatusOK, `{"ok":true,"service":"other","pid":321}`, nil, 0},
		{"http_500", http.StatusInternalServerError, `{"ok":true,"service":"tunn-sh-chat","pid":321}`, nil, 0},
		{"http_302", http.StatusFound, `{"ok":true,"service":"tunn-sh-chat","pid":321}`, nil, 0},
		{"malformed_json", http.StatusOK, `{bad`, nil, 0},
		{"empty_body", http.StatusOK, ``, nil, 0},
		{"oversized_body", http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pad":"` + strings.Repeat("a", chatHealthMaxBytes) + `"}`, nil, 0},
		{"network_error", 0, "", errors.New("connection refused"), 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			writeChatJSON(t, stateDir, `{"service":"tunn-sh-chat","pid":321,"port":7318,"host":"127.0.0.1"}`, time.Time{})
			d := &chatDiscovery{
				stateDir: func() string { return stateDir },
				pidAlive: func(int) bool { return true },
				httpClient: &http.Client{
					Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
						if tc.err != nil {
							return nil, tc.err
						}
						return jsonResponse(tc.status, tc.body), nil
					}),
				},
			}
			if got := d.discover(context.Background()); got != tc.wantPort {
				t.Fatalf("discover(%s) = %d, want %d", tc.name, got, tc.wantPort)
			}
		})
	}

	t.Run("negative_ttl_caches_then_recovers", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		clk := newTestClock()
		writeChatJSON(t, stateDir, `{"service":"tunn-sh-chat","pid":321,"port":7318,"host":"127.0.0.1"}`, time.Time{})

		var healthy atomic.Bool
		var probes atomic.Int32
		d := &chatDiscovery{
			stateDir: func() string { return stateDir },
			pidAlive: func(int) bool { return true },
			now:      clk.Now,
			httpClient: &http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					probes.Add(1)
					if !healthy.Load() {
						return jsonResponse(http.StatusServiceUnavailable, `{"ok":false}`), nil
					}
					return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":321}`), nil
				}),
			},
		}

		if got := d.discover(context.Background()); got != 0 {
			t.Fatalf("initial failing discover = %d, want 0", got)
		}
		if probes.Load() != 1 {
			t.Fatalf("probes = %d, want 1", probes.Load())
		}

		healthy.Store(true)
		clk.Advance(4 * time.Second)
		if got := d.discover(context.Background()); got != 0 {
			t.Fatalf("within negative TTL discover = %d, want 0", got)
		}
		if probes.Load() != 1 {
			t.Fatalf("probes within negative TTL = %d, want 1", probes.Load())
		}

		clk.Advance(2 * time.Second)
		if got := d.discover(context.Background()); got != 7318 {
			t.Fatalf("after negative TTL discover = %d, want 7318", got)
		}
		if probes.Load() != 2 {
			t.Fatalf("probes after negative TTL = %d, want 2", probes.Load())
		}
	})
}

func TestChatDiscoveryProxyNilAndDefaultStateDir(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/health" || r.URL.Query().Get("quick") != "1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"service":"tunn-sh-chat","pid":%d}`, os.Getpid())
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	writeChatJSON(t, stateDir, fmt.Sprintf(`{"service":"tunn-sh-chat","pid":%d,"port":%d,"host":"127.0.0.1"}`, os.Getpid(), port), time.Time{})

	// Point HTTP_PROXY at a dead loopback port; defaultChatHTTPClient sets
	// Proxy: nil so loopback health checks must bypass HTTP_PROXY completely.
	t.Setenv("TUNN_STATE", stateDir)
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	d := newChatDiscovery()
	if got := d.discover(context.Background()); got != port {
		t.Fatalf("discover with HTTP_PROXY set = %d, want %d", got, port)
	}

	// Verify redirects are rejected rather than followed by defaultChatHTTPClient.
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/api/health?quick=1", http.StatusFound)
	}))
	defer redirectSrv.Close()
	ru, _ := url.Parse(redirectSrv.URL)
	rport, _ := strconv.Atoi(ru.Port())
	writeChatJSON(t, stateDir, fmt.Sprintf(`{"service":"tunn-sh-chat","pid":%d,"port":%d,"host":"127.0.0.1"}`, os.Getpid(), rport), time.Now().Add(2*time.Second))
	if got := d.discover(context.Background()); got != 0 {
		t.Fatalf("discover on 302 redirect = %d, want 0", got)
	}
}

func TestChatDiscoveryInFlightDeduplicationAndContextCancel(t *testing.T) {
	t.Parallel()

	t.Run("deduplicates_concurrent_callers", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		writeChatJSON(t, stateDir, `{"service":"tunn-sh-chat","pid":77,"port":7318,"host":"127.0.0.1"}`, time.Time{})

		started := make(chan struct{})
		release := make(chan struct{})
		var probes atomic.Int32
		d := &chatDiscovery{
			stateDir: func() string { return stateDir },
			pidAlive: func(int) bool { return true },
			httpClient: &http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					if probes.Add(1) == 1 {
						close(started)
					}
					<-release
					return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":77}`), nil
				}),
			},
		}

		const callers = 8
		results := make([]int, callers)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[0] = d.discover(context.Background())
		}()
		<-started

		for i := 1; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx] = d.discover(context.Background())
			}(i)
		}
		// Wait until all additional waiters have attached to the in-flight call.
		eventually(t, time.Second, "all concurrent waiters joined inflight call", func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			return d.inflight != nil && d.inflight.waiters == callers
		})

		close(release)
		wg.Wait()

		if probes.Load() != 1 {
			t.Fatalf("probes = %d, want 1", probes.Load())
		}
		for i, got := range results {
			if got != 7318 {
				t.Fatalf("caller %d got %d, want 7318", i, got)
			}
		}
	})

	t.Run("single_caller_cancel_aborts_probe_without_poisoning_cache", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		writeChatJSON(t, stateDir, `{"service":"tunn-sh-chat","pid":77,"port":7318,"host":"127.0.0.1"}`, time.Time{})

		started := make(chan struct{})
		aborted := make(chan struct{})
		var probes atomic.Int32
		d := &chatDiscovery{
			stateDir: func() string { return stateDir },
			pidAlive: func(int) bool { return true },
			httpClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					n := probes.Add(1)
					if n == 1 {
						close(started)
						<-r.Context().Done()
						close(aborted)
						return nil, r.Context().Err()
					}
					return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":77}`), nil
				}),
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() {
			done <- d.discover(ctx)
		}()
		<-started
		cancel()

		if got := <-done; got != 0 {
			t.Fatalf("cancelled discover = %d, want 0", got)
		}
		<-aborted

		// Next caller with fresh context must probe immediately and succeed.
		if got := d.discover(context.Background()); got != 7318 {
			t.Fatalf("subsequent discover = %d, want 7318", got)
		}
		if probes.Load() != 2 {
			t.Fatalf("probes = %d, want 2", probes.Load())
		}
	})

	t.Run("one_waiter_cancels_while_peer_completes", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		writeChatJSON(t, stateDir, `{"service":"tunn-sh-chat","pid":77,"port":7318,"host":"127.0.0.1"}`, time.Time{})

		started := make(chan struct{})
		release := make(chan struct{})
		var probes atomic.Int32
		d := &chatDiscovery{
			stateDir: func() string { return stateDir },
			pidAlive: func(int) bool { return true },
			httpClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					probes.Add(1)
					close(started)
					select {
					case <-release:
						return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":77}`), nil
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}),
			},
		}

		ctx1, cancel1 := context.WithCancel(context.Background())
		res1 := make(chan int, 1)
		res2 := make(chan int, 1)
		go func() { res1 <- d.discover(ctx1) }()
		<-started
		go func() { res2 <- d.discover(context.Background()) }()

		eventually(t, time.Second, "second waiter attached", func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			return d.inflight != nil && d.inflight.waiters == 2
		})

		cancel1()
		if got := <-res1; got != 0 {
			t.Fatalf("cancelled waiter 1 = %d, want 0", got)
		}

		close(release)
		if got := <-res2; got != 7318 {
			t.Fatalf("surviving waiter 2 = %d, want 7318", got)
		}
		if probes.Load() != 1 {
			t.Fatalf("probes = %d, want 1", probes.Load())
		}
	})

	t.Run("already_cancelled_context_skips_probe", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		writeChatJSON(t, stateDir, `{"service":"tunn-sh-chat","pid":77,"port":7318,"host":"127.0.0.1"}`, time.Time{})
		var probes atomic.Int32
		d := &chatDiscovery{
			stateDir: func() string { return stateDir },
			pidAlive: func(int) bool { return true },
			httpClient: &http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					probes.Add(1)
					return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":77}`), nil
				}),
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if got := d.discover(ctx); got != 0 {
			t.Fatalf("discover(cancelled) = %d, want 0", got)
		}
		if probes.Load() != 0 {
			t.Fatalf("probes = %d, want 0", probes.Load())
		}
	})

	t.Run("probe_timeout_caches_negative_result", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		clk := newTestClock()
		writeChatJSON(t, stateDir, `{"service":"tunn-sh-chat","pid":77,"port":7318,"host":"127.0.0.1"}`, time.Time{})

		var probes atomic.Int32
		d := &chatDiscovery{
			stateDir:  func() string { return stateDir },
			pidAlive:  func(int) bool { return true },
			now:       clk.Now,
			probeTime: 10 * time.Millisecond,
			httpClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					probes.Add(1)
					<-r.Context().Done()
					return nil, r.Context().Err()
				}),
			},
		}

		if got := d.discover(context.Background()); got != 0 {
			t.Fatalf("timed-out discover = %d, want 0", got)
		}
		if got := d.discover(context.Background()); got != 0 {
			t.Fatalf("cached negative discover = %d, want 0", got)
		}
		if probes.Load() != 1 {
			t.Fatalf("probes = %d, want 1 (negative cached)", probes.Load())
		}
	})
}

func TestTabSupportsChat(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		tab  Tab
		want bool
	}{
		{
			name: "app_identified",
			tab:  Tab{ID: "1", App: "claude"},
			want: true,
		},
		{
			name: "status_present",
			tab:  Tab{ID: "2", Status: &AgentStatus{State: "working"}},
			want: true,
		},
		{
			name: "nil_foreground_plain",
			tab:  Tab{ID: "3", Title: "zsh"},
			want: false,
		},
		// Direct executables & suffixes
		{name: "fg_claude", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "claude"}}, want: true},
		{name: "fg_claude_code_upper", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "Claude-Code.EXE"}}, want: true},
		{name: "fg_codex_cmd", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: `C:\Users\dev\bin\codex.cmd`}}, want: true},
		{name: "fg_codex_cli", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "/usr/local/bin/codex-cli"}}, want: true},
		{name: "fg_agy", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "agy"}}, want: true},
		{name: "fg_antigravity", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "antigravity"}}, want: true},
		{name: "fg_opencode", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "opencode"}}, want: true},
		{name: "fg_open_code", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "open-code"}}, want: true},
		{name: "fg_pi", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "pi"}}, want: true},
		{name: "fg_pi_coding_agent", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "pi-coding-agent.mjs"}}, want: true},
		{name: "fg_gemini", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "gemini"}}, want: true},
		{name: "fg_cursor", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "cursor"}}, want: true},
		{name: "fg_cursor_agent", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "cursor-agent"}}, want: true},
		{name: "fg_copilot", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "copilot"}}, want: true},
		{name: "fg_grok", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "grok"}}, want: true},
		{name: "fg_devin", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "devin"}}, want: true},
		{name: "fg_hermes", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "hermes"}}, want: true},
		{name: "fg_kimi", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "kimi"}}, want: true},
		{name: "fg_omp", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "omp"}}, want: true},
		{name: "fg_omo", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "omo"}}, want: true},
		{name: "fg_muse", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "muse"}}, want: true},
		{name: "fg_gjc", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "gjc"}}, want: true},
		{name: "fg_dsh", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "dsh"}}, want: true},

		// Runtime wrappers running coding agents
		{
			name: "node_bin_claude",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "node", Argv: []string{"/usr/bin/node", "/usr/local/bin/claude", "--resume"}}},
			want: true,
		},
		{
			name: "node_modules_claude_code_cli",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "node", Argv: []string{"node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"}}},
			want: true,
		},
		{
			name: "node_with_flags_codex_cjs",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "node", Argv: []string{"node", "--no-warnings", "-r", "dotenv/config", "/opt/codex.cjs"}}},
			want: true,
		},
		{
			name: "bun_direct_script",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "bun", Argv: []string{"bun", "/opt/bin/pi.mjs"}}},
			want: true,
		},
		{
			name: "bun_run_script",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "bun", Argv: []string{"bun", "run", "/opt/opencode.js"}}},
			want: true,
		},
		{
			name: "bun_x_scoped_pkg",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "bun", Argv: []string{"bun", "x", "@openai/codex@latest"}}},
			want: true,
		},
		{
			name: "npx_yes_scoped_pkg",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "npx", Argv: []string{"npx", "-y", "@anthropic-ai/claude-code"}}},
			want: true,
		},
		{
			name: "npx_package_flag",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "npx", Argv: []string{"npx", "--package=@openai/codex-cli", "codex"}}},
			want: true,
		},
		{
			name: "bunx_versioned_pkg",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "bunx", Argv: []string{"bunx", "opencode@1.2.3"}}},
			want: true,
		},
		{
			name: "deno_run_npm_spec",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "deno", Argv: []string{"deno", "run", "-A", "npm:@anthropic-ai/claude-code@latest"}}},
			want: true,
		},
		{
			name: "deno_direct_script",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "deno", Argv: []string{"deno", "/opt/claude.js"}}},
			want: true,
		},
		{
			name: "python3_module_hermes",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "python3", Argv: []string{"python3", "-u", "-m", "hermes.cli"}}},
			want: true,
		},
		{
			name: "python312_script_hermes_py",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "python3.12", Argv: []string{"python3.12", "/opt/venv/bin/hermes.py"}}},
			want: true,
		},
		{
			name: "uv_tool_run_hermes",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "uv", Argv: []string{"uv", "tool", "run", "hermes"}}},
			want: true,
		},
		{
			name: "uv_run_python_module",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "uv", Argv: []string{"uv", "run", "--with", "foo", "python3", "-m", "hermes"}}},
			want: true,
		},
		{
			name: "uv_run_script_flag",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "uv", Argv: []string{"uv", "run", "--script", "/opt/hermes.py"}}},
			want: true,
		},
		{
			name: "uvx_from_hermes",
			tab:  Tab{Foreground: &muxer.ForegroundProcess{Name: "uvx", Argv: []string{"uvx", "--from", "hermes-agent", "hermes"}}},
			want: true,
		},

		// Plain shells, editors, and non-agent tools MUST return false
		{name: "shell_zsh", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "zsh", Argv: []string{"-zsh"}}}, want: false},
		{name: "shell_bash", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "bash", Argv: []string{"/bin/bash", "-c", "echo claude"}}}, want: false},
		{name: "shell_fish", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "fish"}}, want: false},
		{name: "shell_sh", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "sh"}}, want: false},
		{name: "shell_pwsh", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "pwsh.exe"}}, want: false},
		{name: "tool_vim_claude_file", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "vim", Argv: []string{"vim", "claude.md"}}}, want: false},
		{name: "tool_nvim", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "nvim", Argv: []string{"nvim", "/repo/codex/main.go"}}}, want: false},
		{name: "tool_htop", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "htop"}}, want: false},
		{name: "tool_git_msg", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "git", Argv: []string{"git", "commit", "-m", "claude"}}}, want: false},
		{name: "node_user_server", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "node", Argv: []string{"node", "/home/dev/claude/server.js", "--codex"}}}, want: false},
		{name: "node_eval", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "node", Argv: []string{"node", "-e", "console.log('claude')"}}}, want: false},
		{name: "bun_install", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "bun", Argv: []string{"bun", "install", "claude"}}}, want: false},
		{name: "npx_prettier", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "npx", Argv: []string{"npx", "prettier", "--write", "claude.md"}}}, want: false},
		{name: "deno_eval", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "deno", Argv: []string{"deno", "eval", "console.log('claude')"}}}, want: false},
		{name: "python_inline", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "python3", Argv: []string{"python3", "-c", "import hermes"}}}, want: false},
		{name: "python_train_script", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "python3", Argv: []string{"python3", "train.py", "--model", "gemini"}}}, want: false},
		{name: "uv_pip_install", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "uv", Argv: []string{"uv", "pip", "install", "hermes"}}}, want: false},
		{name: "uv_run_pytest", tab: Tab{Foreground: &muxer.ForegroundProcess{Name: "uv", Argv: []string{"uv", "run", "pytest", "tests/test_hermes.py"}}}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tabSupportsChat(tc.tab); got != tc.want {
				t.Errorf("tabSupportsChat(%+v) = %v, want %v", tc.tab, got, tc.want)
			}
		})
	}
}

func makeLiveChatDiscovery(t *testing.T, port int) (*chatDiscovery, *atomic.Int32) {
	t.Helper()
	stateDir := t.TempDir()
	writeChatJSON(t, stateDir, fmt.Sprintf(`{"service":"tunn-sh-chat","pid":4242,"port":%d,"host":"127.0.0.1"}`, port), time.Time{})
	var probes atomic.Int32
	d := &chatDiscovery{
		stateDir: func() string { return stateDir },
		pidAlive: func(pid int) bool { return pid == 4242 },
		httpClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				probes.Add(1)
				return jsonResponse(http.StatusOK, `{"ok":true,"service":"tunn-sh-chat","pid":4242}`), nil
			}),
		},
	}
	return d, &probes
}

func fetchControlTabsForTest(t *testing.T, shell string) (int, []byte, MuxerTabsResponse) {
	t.Helper()
	srv := newInnerServer(hostKey(t), shell)
	req := httptest.NewRequest(http.MethodGet, "http://daemon/v1/muxer/tabs", nil)
	rec := httptest.NewRecorder()
	WithUnixSocketContext(srv.controlHandler()).ServeHTTP(rec, req)
	raw := rec.Body.Bytes()
	var resp MuxerTabsResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal /v1/muxer/tabs: %v\n%s", err, raw)
		}
	}
	return rec.Code, raw, resp
}

func TestControlMuxerTabsChatDiscoveryIntegration(t *testing.T) {
	t.Run("hc_marks_agent_and_wrapper_tabs_only", func(t *testing.T) {
		dir := t.TempDir()
		srv := muxertest.StartFakeHCServer(t,
			muxertest.HCTerminal{
				Address:    "t-claude",
				Name:       "claude",
				Cwd:        dir,
				State:      "live",
				Labels:     map[string]string{"herdr.space": "sp1"},
				Foreground: &muxertest.HCForeground{PID: 101, Name: "claude", Argv: []string{"claude"}},
			},
			muxertest.HCTerminal{
				Address:    "t-gemini",
				Name:       "gemini",
				Cwd:        dir,
				State:      "live",
				Labels:     map[string]string{"herdr.space": "sp1"},
				Foreground: &muxertest.HCForeground{PID: 102, Name: "node", Argv: []string{"node", "/usr/local/bin/gemini.js"}},
			},
			muxertest.HCTerminal{
				Address:    "t-shell",
				Name:       "zsh",
				Cwd:        dir,
				State:      "live",
				Labels:     map[string]string{"herdr.space": "sp1"},
				Foreground: &muxertest.HCForeground{PID: 103, Name: "zsh", Argv: []string{"-zsh"}},
			},
		)
		t.Cleanup(muxer.Close)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		d, _ := makeLiveChatDiscovery(t, 7318)
		withChatDiscovery(t, d)

		code, raw, st := fetchControlTabsForTest(t, "hc attach")
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", code, raw)
		}
		if st.ChatPort != 7318 {
			t.Fatalf("ChatPort = %d, want 7318", st.ChatPort)
		}
		if len(st.Tabs) != 3 {
			t.Fatalf("len(Tabs) = %d, want 3", len(st.Tabs))
		}
		if !st.Tabs[0].Chat || !st.Tabs[1].Chat || st.Tabs[2].Chat {
			t.Fatalf("hc tabs chat = [%v, %v, %v], want [true, true, false]", st.Tabs[0].Chat, st.Tabs[1].Chat, st.Tabs[2].Chat)
		}

		// Verify wire JSON omits "chat" on plain shell tab.
		var wire struct {
			ChatPort int                          `json:"chat_port"`
			Tabs     []map[string]json.RawMessage `json:"tabs"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		if wire.ChatPort != 7318 {
			t.Fatalf("wire chat_port = %d, want 7318", wire.ChatPort)
		}
		if string(wire.Tabs[0]["chat"]) != "true" || string(wire.Tabs[1]["chat"]) != "true" {
			t.Fatalf("agent tabs missing chat:true: %s", raw)
		}
		if _, has := wire.Tabs[2]["chat"]; has {
			t.Fatalf("plain shell tab must omit chat field: %s", raw)
		}
	})

	t.Run("rex_marks_foreground_agent_tabs_only", func(t *testing.T) {
		dir := t.TempDir()
		fs := muxertest.NewFakeRexServer(t)
		t.Cleanup(muxer.Close)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:1",
			Blocks: []*muxertest.FakeRexBlock{
				{
					BlockID:    "block:agent",
					Label:      "node",
					Foreground: map[string]any{"pid": 201, "name": "node", "argv0": "node", "script": "/usr/local/bin/codex.js", "cwd": dir},
				},
				{
					BlockID:    "block:shell",
					Label:      "bash",
					Foreground: map[string]any{"pid": 202, "name": "bash", "argv0": "-bash", "cwd": dir},
				},
			},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})
		d, _ := makeLiveChatDiscovery(t, 7320)
		withChatDiscovery(t, d)

		code, raw, st := fetchControlTabsForTest(t, "rex attach")
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", code, raw)
		}
		if st.ChatPort != 7320 {
			t.Fatalf("ChatPort = %d, want 7320", st.ChatPort)
		}
		if len(st.Tabs) != 2 {
			t.Fatalf("len(Tabs) = %d, want 2", len(st.Tabs))
		}
		if !st.Tabs[0].Chat || st.Tabs[1].Chat {
			t.Fatalf("rex tabs chat = [%v, %v], want [true, false]", st.Tabs[0].Chat, st.Tabs[1].Chat)
		}
	})

	t.Run("tmux_marks_agent_foreground_tabs_only", func(t *testing.T) {
		dir := t.TempDir()
		const sep = "\t"
		out := strings.Join([]string{
			strings.Join([]string{"@1", "1", "claude", dir, "claude", "301", "120", "40", "host", "host"}, sep),
			strings.Join([]string{"@2", "0", "hermes", dir, "hermes", "302", "120", "40", "host", "host"}, sep),
			strings.Join([]string{"@3", "0", "zsh", dir, "zsh", "303", "120", "40", "host", "host"}, sep),
			strings.Join([]string{"@4", "0", "vim", dir, "vim", "304", "120", "40", "host", "host"}, sep),
		}, "\n") + "\n"
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tmux" {
				return []byte(out), nil
			}
			return nil, errors.New("unexpected " + name)
		})
		d, _ := makeLiveChatDiscovery(t, 7322)
		withChatDiscovery(t, d)

		code, raw, st := fetchControlTabsForTest(t, "tmux new -A -s tunn")
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", code, raw)
		}
		if st.ChatPort != 7322 {
			t.Fatalf("ChatPort = %d, want 7322", st.ChatPort)
		}
		if len(st.Tabs) != 4 {
			t.Fatalf("len(Tabs) = %d, want 4", len(st.Tabs))
		}
		got := []bool{st.Tabs[0].Chat, st.Tabs[1].Chat, st.Tabs[2].Chat, st.Tabs[3].Chat}
		want := []bool{true, true, false, false}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("tmux tabs chat = %v, want %v (tabs=%+v)", got, want, st.Tabs)
			}
		}
	})

	t.Run("plain_shell_skips_chat_discovery_completely", func(t *testing.T) {
		d, probes := makeLiveChatDiscovery(t, 7318)
		withChatDiscovery(t, d)
		code, raw, st := fetchControlTabsForTest(t, "")
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", code, raw)
		}
		if st.ChatPort != 0 {
			t.Fatalf("plain shell ChatPort = %d, want 0", st.ChatPort)
		}
		if probes.Load() != 0 {
			t.Fatalf("plain shell triggered %d chat probes, want 0", probes.Load())
		}
	})

	t.Run("transient_muxer_error_returns_502", func(t *testing.T) {
		dir := t.TempDir()
		const sep = "\t"
		var failMux atomic.Bool
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tmux" {
				if failMux.Load() {
					return nil, errors.New("transient tmux timeout")
				}
				line := strings.Join([]string{"@1", "1", "claude", dir, "claude", "301", "120", "40", "host", "host"}, sep) + "\n"
				return []byte(line), nil
			}
			return nil, errors.New("unexpected " + name)
		})
		d, _ := makeLiveChatDiscovery(t, 7318)
		withChatDiscovery(t, d)

		code, _, first := fetchControlTabsForTest(t, "tmux new -A -s tunn")
		if code != http.StatusOK || first.ChatPort != 7318 || len(first.Tabs) != 1 || !first.Tabs[0].Chat {
			t.Fatalf("first GET /v1/muxer/tabs = (%d, %+v), want 200 ChatPort=7318 Tabs[0].Chat=true", code, first)
		}

		failMux.Store(true)
		code2, _, _ := fetchControlTabsForTest(t, "tmux new -A -s tunn")
		if code2 != http.StatusBadGateway {
			t.Fatalf("transient muxer error status = %d, want 502", code2)
		}
	})
}

type fakeControlChatMuxer struct {
	mu     sync.Mutex
	tabs   []muxer.Tab
	nextID int
	onTabs func()
}

func (m *fakeControlChatMuxer) Name() string         { return "fake" }
func (m *fakeControlChatMuxer) AttachCmd() string    { return "fake" }
func (m *fakeControlChatMuxer) StripEnv(string) bool { return false }
func (m *fakeControlChatMuxer) ChildEnv() []string   { return nil }

func (m *fakeControlChatMuxer) Tabs(_ context.Context, _ muxer.Query) ([]muxer.Tab, string, error) {
	if m.onTabs != nil {
		m.onTabs()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]muxer.Tab, len(m.tabs))
	copy(out, m.tabs)
	return out, "", nil
}

func (m *fakeControlChatMuxer) SelectTab(_ context.Context, _ muxer.Query, id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.tabs {
		m.tabs[i].Active = m.tabs[i].ID == id
	}
	return id, nil
}

func (m *fakeControlChatMuxer) NewTab(_ context.Context, _ muxer.Query, opts muxer.NewTabOpts) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	id := fmt.Sprintf("pane-%d", m.nextID)
	for i := range m.tabs {
		m.tabs[i].Active = false
	}
	// Simulate a newly spawned tab before the harness CLI finishes booting:
	// empty App, nil Status, and nil Foreground.
	m.tabs = append(m.tabs, muxer.Tab{
		ID:     id,
		Title:  "sh",
		Cwd:    opts.Cwd,
		Active: true,
	})
	return id, nil
}

func (m *fakeControlChatMuxer) CloseTab(_ context.Context, _ muxer.Query, id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := -1
	for i, tb := range m.tabs {
		if tb.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return "", muxer.ErrTabNotFound
	}
	m.tabs = append(m.tabs[:idx], m.tabs[idx+1:]...)
	if len(m.tabs) == 0 {
		return "", nil
	}
	m.tabs[0].Active = true
	return m.tabs[0].ID, nil
}

func TestControlPendingChatHarnessHint(t *testing.T) {
	setup := func(t *testing.T, chatPort int) (*controlHandler, http.Handler, *fakeControlChatMuxer, *testClock) {
		t.Helper()
		clk := newTestClock()
		fm := &fakeControlChatMuxer{
			tabs: []muxer.Tab{
				{ID: "pane-shell", Title: "zsh", Active: true},
			},
		}
		if chatPort > 0 {
			d, _ := makeLiveChatDiscovery(t, chatPort)
			withChatDiscovery(t, d)
		} else {
			d := &chatDiscovery{stateDir: func() string { return t.TempDir() }}
			withChatDiscovery(t, d)
		}
		h := newControlHandler(ControlConfig{
			MuxerProvider: func(context.Context, muxer.Query) *muxer.Provider {
				return &muxer.Provider{Muxer: fm}
			},
		})
		h.now = clk.Now
		mux := http.NewServeMux()
		h.registerRoutes(mux)
		return h, WithUnixSocketContext(mux), fm, clk
	}

	postTab := func(t *testing.T, handler http.Handler, body string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://daemon/v1/muxer/tabs", strings.NewReader(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /v1/muxer/tabs(%s) = %d: %s", body, rec.Code, rec.Body.String())
		}
		var resp MuxerCreateTabResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.ID == "" {
			t.Fatalf("POST /v1/muxer/tabs(%s) resp = %s (err=%v)", body, rec.Body.String(), err)
		}
		return resp.ID
	}

	getTabs := func(t *testing.T, handler http.Handler) MuxerTabsResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://daemon/v1/muxer/tabs", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/muxer/tabs = %d: %s", rec.Code, rec.Body.String())
		}
		var resp MuxerTabsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode GET /v1/muxer/tabs: %v (%s)", err, rec.Body.String())
		}
		return resp
	}

	findTab := func(t *testing.T, tabs []MuxerTabResponse, id string) MuxerTabResponse {
		t.Helper()
		for _, tb := range tabs {
			if tb.ID == id {
				return tb
			}
		}
		t.Fatalf("tab %q not found in %+v", id, tabs)
		return MuxerTabResponse{}
	}

	t.Run("harness_launch_marks_chat_true_immediately_without_fabricating_app_or_affecting_other_tabs", func(t *testing.T) {
		for _, harness := range []string{"antigravity", "claude", "codex"} {
			t.Run(harness, func(t *testing.T) {
				_, handler, _, _ := setup(t, 7318)
				id := postTab(t, handler, fmt.Sprintf(`{"harness":%q}`, harness))

				got := getTabs(t, handler)
				if got.ChatPort != 7318 {
					t.Fatalf("ChatPort = %d, want 7318", got.ChatPort)
				}
				created := findTab(t, got.Tabs, id)
				if !created.Chat {
					t.Fatalf("new %q tab Chat = false, want true", harness)
				}
				if created.App != "" || created.Status != nil {
					t.Fatalf("new %q tab fabricated metadata: App=%q Status=%+v", harness, created.App, created.Status)
				}
				shell := findTab(t, got.Tabs, "pane-shell")
				if shell.Chat {
					t.Fatalf("unrelated plain shell tab unexpectedly got Chat=true")
				}
			})
		}
	})

	t.Run("plain_shell_launch_stays_chat_false", func(t *testing.T) {
		_, handler, _, _ := setup(t, 7318)
		id := postTab(t, handler, `{}`)
		got := getTabs(t, handler)
		created := findTab(t, got.Tabs, id)
		if created.Chat {
			t.Fatalf("plain shell tab Chat = true, want false")
		}
	})

	t.Run("no_chat_port_keeps_chat_false_even_for_harness", func(t *testing.T) {
		_, handler, _, _ := setup(t, 0)
		id := postTab(t, handler, `{"harness":"antigravity"}`)
		got := getTabs(t, handler)
		if got.ChatPort != 0 {
			t.Fatalf("ChatPort = %d, want 0", got.ChatPort)
		}
		if findTab(t, got.Tabs, id).Chat {
			t.Fatalf("tab Chat = true when chat_port == 0, want false")
		}
	})

	t.Run("hint_expires_after_ttl", func(t *testing.T) {
		h, handler, _, clk := setup(t, 7318)
		id := postTab(t, handler, `{"harness":"antigravity"}`)

		clk.Advance(pendingChatHarnessTTL - time.Second)
		if !findTab(t, getTabs(t, handler).Tabs, id).Chat {
			t.Fatal("hint expired early before TTL")
		}

		clk.Advance(time.Second)
		if findTab(t, getTabs(t, handler).Tabs, id).Chat {
			t.Fatal("hint did not expire at TTL")
		}
		h.pendingChatMu.Lock()
		remaining := len(h.pendingChatHarnesses)
		h.pendingChatMu.Unlock()
		if remaining != 0 {
			t.Fatalf("expired hint not pruned: len=%d", remaining)
		}
	})

	t.Run("hint_clears_when_real_detection_takes_over", func(t *testing.T) {
		h, handler, fm, _ := setup(t, 7318)
		id := postTab(t, handler, `{"harness":"claude"}`)

		// Real detection observes App="claude".
		fm.mu.Lock()
		for i := range fm.tabs {
			if fm.tabs[i].ID == id {
				fm.tabs[i].App = "claude"
			}
		}
		fm.mu.Unlock()

		if !findTab(t, getTabs(t, handler).Tabs, id).Chat {
			t.Fatal("detected tab Chat = false, want true")
		}
		h.pendingChatMu.Lock()
		_, stillPending := h.pendingChatHarnesses[id]
		h.pendingChatMu.Unlock()
		if stillPending {
			t.Fatal("pending hint was not cleared once tabSupportsChat became true")
		}

		// Once real detection drops (agent exited back to shell), hint must NOT resurrect chat:true.
		fm.mu.Lock()
		for i := range fm.tabs {
			if fm.tabs[i].ID == id {
				fm.tabs[i].App = ""
			}
		}
		fm.mu.Unlock()
		if findTab(t, getTabs(t, handler).Tabs, id).Chat {
			t.Fatal("exited agent tab still returned Chat=true after real detection cleared hint")
		}
	})

	t.Run("hint_clears_on_delete_and_on_tab_absence", func(t *testing.T) {
		h, handler, fm, _ := setup(t, 7318)
		idDel := postTab(t, handler, `{"harness":"codex"}`)
		idGone := postTab(t, handler, `{"harness":"antigravity"}`)

		// DELETE removes idDel's hint immediately.
		delReq := httptest.NewRequest(http.MethodDelete, "http://daemon/v1/muxer/tabs/"+url.PathEscape(idDel), nil)
		delRec := httptest.NewRecorder()
		handler.ServeHTTP(delRec, delReq)
		if delRec.Code != http.StatusOK {
			t.Fatalf("DELETE %s = %d: %s", idDel, delRec.Code, delRec.Body.String())
		}
		h.pendingChatMu.Lock()
		_, hasDel := h.pendingChatHarnesses[idDel]
		_, hasGone := h.pendingChatHarnesses[idGone]
		h.pendingChatMu.Unlock()
		if hasDel {
			t.Fatal("DELETE did not clear pending hint")
		}
		if !hasGone {
			t.Fatal("DELETE cleared unrelated tab hint")
		}

		// Removing idGone externally causes next GET /v1/muxer/tabs to prune it.
		fm.mu.Lock()
		fm.tabs = []muxer.Tab{{ID: "pane-shell", Title: "zsh", Active: true}}
		fm.mu.Unlock()

		_ = getTabs(t, handler)
		h.pendingChatMu.Lock()
		remaining := len(h.pendingChatHarnesses)
		h.pendingChatMu.Unlock()
		if remaining != 0 {
			t.Fatalf("absent tab hint was not pruned: len=%d", remaining)
		}
	})

	t.Run("concurrent_stale_get_does_not_prune_newly_created_hint", func(t *testing.T) {
		_, handler, fm, _ := setup(t, 7318)
		inTabs := make(chan struct{})
		releaseTabs := make(chan struct{})
		var hooked atomic.Bool
		fm.onTabs = func() {
			if hooked.CompareAndSwap(false, true) {
				close(inTabs)
				<-releaseTabs
			}
		}

		staleDone := make(chan MuxerTabsResponse, 1)
		go func() {
			staleDone <- getTabs(t, handler)
		}()

		<-inTabs
		// Create new harness tab while the earlier GET is mid-flight.
		id := postTab(t, handler, `{"harness":"antigravity"}`)
		close(releaseTabs)
		<-staleDone

		// Next GET must still see chat:true for the newly created tab.
		got := getTabs(t, handler)
		if !findTab(t, got.Tabs, id).Chat {
			t.Fatal("stale concurrent GET prematurely pruned newly created harness hint")
		}
	})
}
