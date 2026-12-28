package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
)

func TestNilMetricsIsSafe(t *testing.T) {
	t.Parallel()
	var m *Metrics

	m.RegisterGauges(func() float64 { return 1 }, func() float64 { return 2 })
	m.RegisterExposeGauge(func() float64 { return 4 })
	m.IncSSHConnRejected("sshlimit")
	m.IncSSHConnsActive("tcp22")
	m.DecSSHConnsActive("tcp22")
	m.IncRoomCreate("ok")
	m.IncPairAttempt("ok")
	m.IncSTUNPacket("ok")
	m.IncRelayStreamRejected("stream_cap")
	m.AddRelayBytes("local", "rx", 128)
	m.IncRelayStreamsActive("local")
	m.DecRelayStreamsActive("local")
	m.IncRelayThrottled()
	m.IncSignal("resolve", "ok")
	m.IncPush("ios", "alert", "ok")
	m.IncExposeRequest(200)
	m.IncExposeRejected("auth")
	m.AddExposeBytes(256)

	if m.RedisHook() != nil {
		t.Fatalf("nil Metrics.RedisHook() != nil")
	}
	if m.Registry() != nil {
		t.Fatalf("nil Metrics.Registry() != nil")
	}

	rr := httptest.NewRecorder()
	m.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("nil Metrics.Handler() status = %d, want 404", rr.Code)
	}
}

func TestRegistryIsolationAndEdgeRegionLabel(t *testing.T) {
	t.Parallel()

	m1 := New("sin")
	m2 := New("iad")
	if m1.Registry() == prometheus.DefaultRegisterer {
		t.Fatal("Metrics must not use prometheus.DefaultRegisterer")
	}

	m1.RegisterGauges(func() float64 { return 3 }, func() float64 { return 5 })
	m1.RegisterExposeGauge(func() float64 { return 2 })
	m1.IncSSHConnRejected("sshlimit")
	m1.IncRoomCreate("ok")
	m1.IncPairAttempt("invalid")
	m1.IncSTUNPacket("rate_limited")
	m1.IncRelayStreamRejected("node_offline")
	m1.AddRelayBytes("local", "rx", 512)
	m1.AddRelayBytes("local", "rx", 0)
	m1.AddRelayBytes("local", "rx", -10)
	m1.IncRelayStreamsActive("inter_edge")
	m1.IncRelayThrottled()
	m1.IncSignal("punch", "timeout")
	m1.IncPush("iOS", "alert", "ok")
	m1.IncPush("Android", "dismiss", "bad_token")
	m1.IncPush("web", "live", "error")
	m1.IncExposeRequest(101)
	m1.IncExposeRequest(200)
	m1.IncExposeRequest(404)
	m1.IncExposeRequest(502)
	m1.IncExposeRejected("auth")
	m1.IncExposeRejected("conflict")
	m1.AddExposeBytes(1024)
	m1.AddExposeBytes(0)
	m1.AddExposeBytes(-5)

	// m2 should remain independent.
	m2.IncRoomCreate("error")

	rr := httptest.NewRecorder()
	m1.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rr.Code)
	}
	body := rr.Body.String()

	for _, want := range []string{
		`go_goroutines{edge_region="sin"}`,
		`process_open_fds{edge_region="sin"}`,
		`tunn_nodes_online{edge_region="sin"} 3`,
		`tunn_callers_active{edge_region="sin"} 5`,
		`tunn_ssh_conn_rejected_total{edge_region="sin",reason="sshlimit"} 1`,
		`tunn_room_create_total{edge_region="sin",result="ok"} 1`,
		`tunn_pair_attempts_total{edge_region="sin",result="invalid"} 1`,
		`tunn_stun_packets_total{edge_region="sin",result="rate_limited"} 1`,
		`tunn_relay_stream_rejected_total{edge_region="sin",reason="node_offline"} 1`,
		`tunn_relay_bytes_total{direction="rx",edge_region="sin",scope="local"} 512`,
		`tunn_relay_streams_active{edge_region="sin",scope="inter_edge"} 1`,
		`tunn_relay_throttled_total{edge_region="sin"} 1`,
		`tunn_signal_total{edge_region="sin",op="punch",result="timeout"} 1`,
		`tunn_push_total{edge_region="sin",kind="alert",platform="ios",result="ok"} 1`,
		`tunn_push_total{edge_region="sin",kind="dismiss",platform="android",result="bad_token"} 1`,
		`tunn_push_total{edge_region="sin",kind="live",platform="unknown",result="error"} 1`,
		`tunn_expose_sessions{edge_region="sin"} 2`,
		`tunn_expose_requests_total{edge_region="sin",status="1xx"} 1`,
		`tunn_expose_requests_total{edge_region="sin",status="2xx"} 1`,
		`tunn_expose_requests_total{edge_region="sin",status="4xx"} 1`,
		`tunn_expose_requests_total{edge_region="sin",status="5xx"} 1`,
		`tunn_expose_rejected_total{edge_region="sin",reason="auth"} 1`,
		`tunn_expose_rejected_total{edge_region="sin",reason="conflict"} 1`,
		`tunn_expose_bytes_total{edge_region="sin"} 1024`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\nbody:\n%s", want, body)
		}
	}
	if strings.Contains(body, `edge_region="iad"`) {
		t.Errorf("m1 registry leaked m2 labels")
	}
}

func TestNoEdgeRegionOmitsLabel(t *testing.T) {
	t.Parallel()
	m := New("")
	m.IncRoomCreate("ok")

	rr := httptest.NewRecorder()
	m.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rr.Body.String()
	if strings.Contains(body, "edge_region=") {
		t.Fatalf("unexpected edge_region label when edgeRegion is empty:\n%s", body)
	}
	if !strings.Contains(body, `tunn_room_create_total{result="ok"} 1`) {
		t.Fatalf("missing tunn_room_create_total without edge_region:\n%s", body)
	}
}

func TestRedisHook(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	m := New("sin")
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	rdb.AddHook(m.RedisHook())

	ctx := context.Background()
	if err := rdb.Set(ctx, "k", "v", 0).Err(); err != nil {
		t.Fatalf("SET: %v", err)
	}
	if _, err := rdb.Get(ctx, "k").Result(); err != nil {
		t.Fatalf("GET existing: %v", err)
	}
	// Missing key returns redis.Nil — must NOT increment tunn_redis_errors_total.
	if err := rdb.Get(ctx, "missing").Err(); err != redis.Nil {
		t.Fatalf("GET missing err = %v, want redis.Nil", err)
	}
	// Pipeline
	pipe := rdb.Pipeline()
	pipe.Set(ctx, "p1", "1", 0)
	pipe.Get(ctx, "p1")
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatalf("pipeline Exec: %v", err)
	}
	// Real error (wrong type: LPUSH on string key)
	if err := rdb.LPush(ctx, "k", "x").Err(); err == nil {
		t.Fatal("LPUSH on string key succeeded, want error")
	}

	if got := testutil.ToFloat64(m.redisErrors.WithLabelValues("get")); got != 0 {
		t.Errorf("redisErrors{op=get} = %v, want 0 (redis.Nil must be excluded)", got)
	}
	if got := testutil.ToFloat64(m.redisErrors.WithLabelValues("lpush")); got != 1 {
		t.Errorf("redisErrors{op=lpush} = %v, want 1", got)
	}

	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	counts := map[string]uint64{}
	for _, mf := range mfs {
		if mf.GetName() != "tunn_redis_op_duration_seconds" {
			continue
		}
		for _, metric := range mf.GetMetric() {
			op := labelValue(metric, "op")
			counts[op] = metric.GetHistogram().GetSampleCount()
		}
	}
	if counts["set"] < 1 || counts["get"] < 2 || counts["pipeline"] < 1 || counts["lpush"] < 1 {
		t.Errorf("unexpected redis duration sample counts: %#v", counts)
	}
}

func labelValue(m *dto.Metric, name string) string {
	for _, lp := range m.GetLabel() {
		if lp.GetName() == name {
			return lp.GetValue()
		}
	}
	return ""
}
