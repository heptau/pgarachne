package server

import (
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	httpRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "pgarachne_http_requests_total",
			Help: "Total HTTP requests processed by PgArachne.",
		},
		[]string{"method", "path", "status"},
	)
	httpRequestDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "pgarachne_http_request_duration_seconds",
			Help:    "HTTP request latency in seconds.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "path", "status"},
	)
	authRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "pgarachne_auth_requests_total",
			Help: "Authentication attempts by type and result.",
		},
		[]string{"type", "result"},
	)
	loginAttemptsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "pgarachne_login_attempts_total",
			Help: "Login attempts and results.",
		},
		[]string{"result"},
	)
	passkeyEventsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "pgarachne_passkey_events_total",
			Help: "Passkey ceremonies and key management by event and result.",
		},
		[]string{"event", "result"},
	)
	jsonrpcRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "pgarachne_jsonrpc_requests_total",
			Help: "JSON-RPC method calls by result.",
		},
		[]string{"method", "result"},
	)
	fileRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "pgarachne_file_requests_total",
			Help: "File download endpoint calls by result.",
		},
		[]string{"method", "result"},
	)
)

func init() {
	prometheus.MustRegister(httpRequestsTotal, httpRequestDuration, authRequestsTotal, loginAttemptsTotal, passkeyEventsTotal, jsonrpcRequestsTotal, fileRequestsTotal)
}

func httpMetricsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		path := c.FullPath()
		if path == "" {
			path = "__unknown__"
		}
		status := strconv.Itoa(c.Writer.Status())
		method := c.Request.Method

		httpRequestsTotal.WithLabelValues(method, path, status).Inc()
		httpRequestDuration.WithLabelValues(method, path, status).Observe(time.Since(start).Seconds())
	}
}

func recordAuthResult(authType, result string) {
	authRequestsTotal.WithLabelValues(authType, result).Inc()
}

func recordLoginResult(result string) {
	loginAttemptsTotal.WithLabelValues(result).Inc()
}

func recordPasskeyEvent(event, result string) {
	passkeyEventsTotal.WithLabelValues(event, result).Inc()
}

func recordJSONRPC(method, result string) {
	jsonrpcRequestsTotal.WithLabelValues(methodMetricLabel(method), result).Inc()
}

var pgMethodMetricRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$]*\.[A-Za-z_][A-Za-z0-9_$]*$`)

func recordFile(method, result string) {
	fileRequestsTotal.WithLabelValues(methodMetricLabel(method), result).Inc()
}

// maxMethodMetricLabels caps how many distinct method names may appear as a
// label value. Prometheus keeps every series it has ever seen for the life of
// the process, so without a cap any caller could exhaust memory simply by
// sending requests for ever-new (well-formed) method names.
const maxMethodMetricLabels = 500

var (
	methodLabelsMu sync.Mutex
	methodLabels   = make(map[string]struct{})
)

// methodMetricLabel maps a method name to a bounded label value: "unknown"
// for an empty name, "other" for anything that is not a plain schema.function
// identifier or that would exceed maxMethodMetricLabels. Callers pass "" for
// requests that never reached an existing function (rejected before
// authentication, or the function does not exist), so unauthenticated
// traffic cannot claim label slots at all.
func methodMetricLabel(method string) string {
	if method == "" {
		return "unknown"
	}
	if !pgMethodMetricRe.MatchString(method) {
		return "other"
	}
	methodLabelsMu.Lock()
	defer methodLabelsMu.Unlock()
	if _, ok := methodLabels[method]; ok {
		return method
	}
	if len(methodLabels) >= maxMethodMetricLabels {
		return "other"
	}
	methodLabels[method] = struct{}{}
	return method
}
