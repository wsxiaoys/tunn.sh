// Package metrics defines the Prometheus registry and metrics for the tunn.sh
// server. All recording methods on *Metrics are nil-safe so disabling metrics
// (--metrics-addr="") incurs zero overhead.
package metrics

import (
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds the server's dedicated Prometheus registry and all exported
// collectors.
type Metrics struct {
	reg        *prometheus.Registry
	registerer prometheus.Registerer

	sshConnRejected     *prometheus.CounterVec
	sshConnsActive      *prometheus.GaugeVec
	roomCreate          *prometheus.CounterVec
	pairAttempts        *prometheus.CounterVec
	stunPackets         *prometheus.CounterVec
	relayStreamRejected *prometheus.CounterVec

	relayBytes         *prometheus.CounterVec
	relayStreamsActive *prometheus.GaugeVec
	relayThrottled     prometheus.Counter
	signal             *prometheus.CounterVec

	redisOpDuration *prometheus.HistogramVec
	redisErrors     *prometheus.CounterVec
	push            *prometheus.CounterVec

	exposeRequests *prometheus.CounterVec
	exposeRejected *prometheus.CounterVec
	exposeBytes    prometheus.Counter
}

// New constructs a Metrics instance backed by an independent Prometheus
// registry (never prometheus.DefaultRegisterer). When edgeRegion is non-empty,
// every registered collector (including Go and Process collectors) carries the
// edge_region constant label.
func New(edgeRegion string) *Metrics {
	reg := prometheus.NewRegistry()
	var r prometheus.Registerer = reg
	if edgeRegion != "" {
		r = prometheus.WrapRegistererWith(prometheus.Labels{"edge_region": edgeRegion}, reg)
	}

	r.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m := &Metrics{
		reg:        reg,
		registerer: r,

		sshConnRejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_ssh_conn_rejected_total",
			Help: "Total SSH connections rejected before completing authentication.",
		}, []string{"reason"}),

		sshConnsActive: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tunn_ssh_conns_active",
			Help: "Current number of active SSH connections by transport.",
		}, []string{"transport"}),

		roomCreate: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_room_create_total",
			Help: "Total room creation attempts by outcome.",
		}, []string{"result"}),

		pairAttempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_pair_attempts_total",
			Help: "Total pairing and node invite attempts by outcome.",
		}, []string{"result"}),

		stunPackets: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_stun_packets_total",
			Help: "Total STUN UDP packets processed by outcome.",
		}, []string{"result"}),

		relayStreamRejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_relay_stream_rejected_total",
			Help: "Total relayed direct-tcpip stream requests rejected by reason.",
		}, []string{"reason"}),

		relayBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_relay_bytes_total",
			Help: "Total bytes relayed through the server by scope and direction.",
		}, []string{"scope", "direction"}),

		relayStreamsActive: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tunn_relay_streams_active",
			Help: "Current number of active relayed streams by scope.",
		}, []string{"scope"}),

		relayThrottled: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tunn_relay_throttled_total",
			Help: "Total times a relayed data stream waited on the per-node rate limiter.",
		}),

		signal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_signal_total",
			Help: "Total signaling operations by op and outcome.",
		}, []string{"op", "result"}),

		redisOpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "tunn_redis_op_duration_seconds",
			Help:    "Duration of Redis operations in seconds.",
			Buckets: []float64{.0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		}, []string{"op"}),

		redisErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_redis_errors_total",
			Help: "Total Redis operation errors excluding redis.Nil.",
		}, []string{"op"}),

		push: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_push_total",
			Help: "Total push notification events by platform, kind, and outcome.",
		}, []string{"platform", "kind", "result"}),

		exposeRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_expose_requests_total",
			Help: "Total public expose HTTP requests served by HTTP status class.",
		}, []string{"status"}),

		exposeRejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tunn_expose_rejected_total",
			Help: "Total public expose forwards or requests rejected by reason.",
		}, []string{"reason"}),

		exposeBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tunn_expose_bytes_total",
			Help: "Total bytes transferred over public expose routes.",
		}),
	}

	r.MustRegister(
		m.sshConnRejected,
		m.sshConnsActive,
		m.roomCreate,
		m.pairAttempts,
		m.stunPackets,
		m.relayStreamRejected,
		m.relayBytes,
		m.relayStreamsActive,
		m.relayThrottled,
		m.signal,
		m.redisOpDuration,
		m.redisErrors,
		m.push,
		m.exposeRequests,
		m.exposeRejected,
		m.exposeBytes,
	)

	return m
}

// RegisterGauges registers callback-backed gauges for currently online nodes
// and active caller sessions. Nil callbacks are skipped.
func (m *Metrics) RegisterGauges(nodesOnline func() float64, callersActive func() float64) {
	if m == nil {
		return
	}
	if nodesOnline != nil {
		m.registerer.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "tunn_nodes_online",
			Help: "Current number of online node tunnels held by this edge.",
		}, nodesOnline))
	}
	if callersActive != nil {
		m.registerer.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "tunn_callers_active",
			Help: "Current number of active caller sessions granted by this edge.",
		}, callersActive))
	}
}

// RegisterExposeGauge registers a callback-backed gauge for currently active
// local public expose routes. A nil callback is skipped.
func (m *Metrics) RegisterExposeGauge(exposeSessions func() float64) {
	if m == nil || exposeSessions == nil {
		return
	}
	m.registerer.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "tunn_expose_sessions",
		Help: "Current number of active public expose routes held by this edge.",
	}, exposeSessions))
}

// Handler returns an http.Handler serving the Prometheus exposition format for
// this registry.
func (m *Metrics) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

// Registry returns the underlying Prometheus registry (for testing).
func (m *Metrics) Registry() *prometheus.Registry {
	if m == nil {
		return nil
	}
	return m.reg
}

func (m *Metrics) IncSSHConnRejected(reason string) {
	if m == nil {
		return
	}
	m.sshConnRejected.WithLabelValues(reason).Inc()
}

func (m *Metrics) IncSSHConnsActive(transport string) {
	if m == nil {
		return
	}
	m.sshConnsActive.WithLabelValues(transport).Inc()
}

func (m *Metrics) DecSSHConnsActive(transport string) {
	if m == nil {
		return
	}
	m.sshConnsActive.WithLabelValues(transport).Dec()
}

func (m *Metrics) IncRoomCreate(result string) {
	if m == nil {
		return
	}
	m.roomCreate.WithLabelValues(result).Inc()
}

func (m *Metrics) IncPairAttempt(result string) {
	if m == nil {
		return
	}
	m.pairAttempts.WithLabelValues(result).Inc()
}

func (m *Metrics) IncSTUNPacket(result string) {
	if m == nil {
		return
	}
	m.stunPackets.WithLabelValues(result).Inc()
}

func (m *Metrics) IncRelayStreamRejected(reason string) {
	if m == nil {
		return
	}
	m.relayStreamRejected.WithLabelValues(reason).Inc()
}

func (m *Metrics) AddRelayBytes(scope, direction string, n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.relayBytes.WithLabelValues(scope, direction).Add(float64(n))
}

func (m *Metrics) IncRelayStreamsActive(scope string) {
	if m == nil {
		return
	}
	m.relayStreamsActive.WithLabelValues(scope).Inc()
}

func (m *Metrics) DecRelayStreamsActive(scope string) {
	if m == nil {
		return
	}
	m.relayStreamsActive.WithLabelValues(scope).Dec()
}

func (m *Metrics) IncRelayThrottled() {
	if m == nil {
		return
	}
	m.relayThrottled.Inc()
}

func (m *Metrics) IncSignal(op, result string) {
	if m == nil {
		return
	}
	m.signal.WithLabelValues(op, result).Inc()
}

func (m *Metrics) IncPush(platform, kind, result string) {
	if m == nil {
		return
	}
	m.push.WithLabelValues(normalizePushPlatform(platform), kind, result).Inc()
}

func normalizePushPlatform(platform string) string {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "ios":
		return "ios"
	case "android":
		return "android"
	default:
		return "unknown"
	}
}

func (m *Metrics) IncExposeRequest(statusCode int) {
	if m == nil {
		return
	}
	m.exposeRequests.WithLabelValues(exposeStatusClass(statusCode)).Inc()
}

func (m *Metrics) IncExposeRejected(reason string) {
	if m == nil {
		return
	}
	m.exposeRejected.WithLabelValues(reason).Inc()
}

func (m *Metrics) AddExposeBytes(n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.exposeBytes.Add(float64(n))
}

func exposeStatusClass(code int) string {
	switch {
	case code >= 100 && code < 200:
		return "1xx"
	case code >= 200 && code < 300:
		return "2xx"
	case code >= 300 && code < 400:
		return "3xx"
	case code >= 400 && code < 500:
		return "4xx"
	case code >= 500 && code < 600:
		return "5xx"
	default:
		return "other"
	}
}
