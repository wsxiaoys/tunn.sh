package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/device/ping"
)

func TestHandlePingGetPostAndDedupe(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})

	pingFn := func(_ context.Context, _ string, target string, _ io.Writer) (ping.PingResult, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return ping.PingResult{
			Target:    target,
			CallerNAT: "cone",
			NodeNAT:   "cone",
			Verdict:   "direct-wan",
			Routes: []ping.RouteResult{
				{Route: ping.RouteLAN, Status: ping.StatusSkipped, Detail: "no lan"},
				{Route: ping.RouteWAN, Status: ping.StatusOK, AvgMs: 12.4, MinMs: 11.1, P95Ms: 14.0, Count: 3},
				{Route: ping.RoutePeer, Status: ping.StatusOK, Amp: true, AvgMs: 19.2, Count: 3},
				{Route: ping.RouteRelay, Status: ping.StatusOK, AvgMs: 38.5, Count: 3},
			},
		}, nil
	}

	rt := newUpRuntime("127.0.0.1:22879", 22879, nil, "tunn.sh", "", false, newLogRing(16), io.Discard, false, daemonDeps{PingRun: pingFn})
	mux := (&daemonSupervisor{cfg: daemonSupervisorConfig{RelayOverride: "tunn.sh", RelaySet: true}, pingRT: rt, devRunning: true, devRT: rt}).buildMux()

	// Initial GET returns empty results map.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/ping", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/ping status = %d, want 200", rec.Code)
	}
	var initBody struct {
		Results map[string]ping.PingResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &initBody); err != nil {
		t.Fatalf("decode GET /v1/ping: %v", err)
	}
	if initBody.Results == nil || len(initBody.Results) != 0 {
		t.Fatalf("expected empty results map, got %+v", initBody.Results)
	}

	// Concurrent POSTs for same target (with and without .tunn) must deduplicate.
	var wg sync.WaitGroup
	codes := make([]int, 2)
	bodies := make([][]byte, 2)
	targets := []string{`{"target":"build-box"}`, `{"target":"build-box.tunn"}`}

	runPost := func(idx int) {
		defer wg.Done()
		r := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/ping", strings.NewReader(targets[idx]))
		mux.ServeHTTP(r, req)
		codes[idx] = r.Code
		bodies[idx] = r.Body.Bytes()
	}

	wg.Add(1)
	go runPost(0)
	// Wait until request 0 is actively inside upPingRun so pingInFlight["build-box"] is populated.
	<-started

	wg.Add(1)
	go runPost(1)
	// Let request 1 join the in-flight call before releasing.
	select {
	case <-started:
		t.Fatal("second request spawned a duplicate upPingRun")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("upPingRun called %d times, want 1 (in-flight dedupe)", calls.Load())
	}
	for i := range 2 {
		if codes[i] != http.StatusOK {
			t.Fatalf("POST[%d] status = %d, want 200 (body=%s)", i, codes[i], string(bodies[i]))
		}
		var res ping.PingResult
		if err := json.Unmarshal(bodies[i], &res); err != nil {
			t.Fatalf("decode POST[%d]: %v", i, err)
		}
		if res.Target != "build-box" || len(res.Routes) != 4 {
			t.Fatalf("unexpected POST[%d] result: %+v", i, res)
		}
	}

	// Subsequent GET returns the cached result.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/ping", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/ping after POST status = %d, want 200", rec.Code)
	}
	var cached struct {
		Results map[string]ping.PingResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cached); err != nil {
		t.Fatalf("decode cached GET: %v", err)
	}
	if got, ok := cached.Results["build-box"]; !ok || got.Verdict != "direct-wan" {
		t.Fatalf("expected cached build-box result, got %+v", cached.Results)
	}
}

func TestHandlePingValidationAndErrors(t *testing.T) {
	t.Parallel()
	pingFn := func(_ context.Context, _, _ string, _ io.Writer) (ping.PingResult, error) {
		return ping.PingResult{}, errors.New("target offline")
	}

	rt := newUpRuntime("127.0.0.1:22879", 22879, nil, "tunn.sh", "", false, newLogRing(16), io.Discard, false, daemonDeps{PingRun: pingFn})
	mux := (&daemonSupervisor{cfg: daemonSupervisorConfig{RelayOverride: "tunn.sh", RelaySet: true}, pingRT: rt, devRunning: true, devRT: rt}).buildMux()

	badBodies := []string{
		`{}`,
		`{"target":""}`,
		`{"target":"bad target"}`,
		`{"target":"../etc/passwd"}`,
		`{"target":"-v"}`,
		`{"target":"--help"}`,
		`{"target":"."}`,
		`{"target":".."}`,
		`{"target":".tunn"}`,
		`{"target":"a..b"}`,
		`{"target":"trailing."}`,
		`{"target":"` + strings.Repeat("a", 129) + `"}`,
	}
	for _, b := range badBodies {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/ping", bytes.NewBufferString(b)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s status = %d, want 400", b, rec.Code)
		}
	}

	// Valid target that fails ping returns 502.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/ping", strings.NewReader(`{"target":"exit-box"}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST failing ping status = %d, want 502", rec.Code)
	}
}

func TestStatusReportIncludesNotesPathAndSessions(t *testing.T) {
	cfgDir := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("TUNN_CONFIG", cfgDir)
	t.Setenv("TUNN_STATE", stateDir)

	tracker := newDialSessionTrackerWithPID(stateDir, os.Getpid(), "workstation-a.tunn", "22")
	tracker.EnsureWritten()
	defer tracker.Close()

	rt := newUpRuntime("127.0.0.1:22879", 22879, nil, "tunn.sh", "", false, newLogRing(16), io.Discard, false, daemonDeps{})
	rep := buildStatusReport(rt.deviceStatus())

	wantNotes := filepath.Join(cfgDir, "NOTES.md")
	if rep.NotesPath != wantNotes {
		t.Fatalf("NotesPath = %q, want %q", rep.NotesPath, wantNotes)
	}
	if len(rep.Device.Sessions) != 1 || rep.Device.Sessions[0].Target != "workstation-a" {
		t.Fatalf("Device.Sessions = %+v, want [workstation-a]", rep.Device.Sessions)
	}
}
