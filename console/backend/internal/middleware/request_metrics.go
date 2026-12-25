package middleware

import (
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	defaultRequestMetricsWindow  = 5 * time.Minute
	defaultRequestMetricsSamples = 4096
)

type requestSample struct {
	at       time.Time
	method   string
	route    string
	status   int
	duration time.Duration
}

// RequestMetricSummary summarizes a window in milliseconds; ErrorRate is
// errors/requests and an error is any 5xx status, including recovered panics.
type RequestMetricSummary struct {
	Requests     int     `json:"requests"`
	Errors       int     `json:"errors"`
	ErrorRate    float64 `json:"error_rate"`
	AvgLatencyMS float64 `json:"avg_latency_ms"`
	MaxLatencyMS float64 `json:"max_latency_ms"`
}

// RequestRouteMetrics is one method/template summary.
type RequestRouteMetrics struct {
	Method string `json:"method"`
	Route  string `json:"route"`
	RequestMetricSummary
}

// RequestMetricsSnapshot is a bounded, trailing-window view of requests.
type RequestMetricsSnapshot struct {
	WindowSeconds int                   `json:"window_seconds"`
	MaxSamples    int                   `json:"max_samples"`
	Aggregate     RequestMetricSummary  `json:"aggregate"`
	Routes        []RequestRouteMetrics `json:"routes"`
}

// RequestMetrics keeps a fixed-size ring of recent request observations.
// Labels come from the Gin route template and an allowlisted method, so
// concrete path IDs and query strings never enter the data.
type RequestMetrics struct {
	mu      sync.Mutex
	samples []requestSample
	next    int
	window  time.Duration
	now     func() time.Time
}

// NewRequestMetrics builds a collector over a 5-minute window and 4096 samples.
func NewRequestMetrics() *RequestMetrics {
	return &RequestMetrics{
		samples: make([]requestSample, 0, defaultRequestMetricsSamples),
		window:  defaultRequestMetricsWindow,
		now:     time.Now,
	}
}

// Middleware records every request after the chain finishes. Mount it outside
// gin.Recovery so a recovered panic's 500 is the status recorded.
func (m *RequestMetrics) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		started := time.Now()
		defer func() {
			m.Observe(c.Request.Method, c.FullPath(), c.Writer.Status(), time.Since(started))
		}()
		c.Next()
	}
}

// Observe records one completed request.
func (m *RequestMetrics) Observe(method, route string, status int, duration time.Duration) {
	sample := requestSample{
		at: m.now(), method: metricMethod(method), route: metricRoute(route),
		status: status, duration: duration,
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.samples) < cap(m.samples) {
		m.samples = append(m.samples, sample)
		return
	}
	m.samples[m.next] = sample
	m.next = (m.next + 1) % len(m.samples)
}

// Snapshot computes aggregate and per-route metrics over the trailing window.
func (m *RequestMetrics) Snapshot() RequestMetricsSnapshot {
	m.mu.Lock()
	now, window := m.now(), m.window
	samples := append([]requestSample(nil), m.samples...)
	maxSamples := cap(m.samples)
	m.mu.Unlock()

	cutoff := now.Add(-window)
	perRoute := make(map[routeKey]*latencyStats)
	all := &latencyStats{}
	for _, sample := range samples {
		if sample.at.Before(cutoff) {
			continue
		}
		all.add(sample)
		key := routeKey{method: sample.method, route: sample.route}
		if perRoute[key] == nil {
			perRoute[key] = &latencyStats{}
		}
		perRoute[key].add(sample)
	}
	routes := make([]RequestRouteMetrics, 0, len(perRoute))
	for key, stats := range perRoute {
		routes = append(routes, RequestRouteMetrics{
			Method: key.method, Route: key.route, RequestMetricSummary: stats.summary(),
		})
	}
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Route != routes[j].Route {
			return routes[i].Route < routes[j].Route
		}
		return routes[i].Method < routes[j].Method
	})
	return RequestMetricsSnapshot{
		WindowSeconds: int(window.Seconds()), MaxSamples: maxSamples,
		Aggregate: all.summary(), Routes: routes,
	}
}

type routeKey struct {
	method string
	route  string
}

type latencyStats struct {
	requests, errors int
	total, max       time.Duration
}

func (s *latencyStats) add(sample requestSample) {
	s.requests++
	if sample.status >= http.StatusInternalServerError {
		s.errors++
	}
	s.total += sample.duration
	if sample.duration > s.max {
		s.max = sample.duration
	}
}

func (s *latencyStats) summary() RequestMetricSummary {
	summary := RequestMetricSummary{Requests: s.requests, Errors: s.errors}
	if s.requests == 0 {
		return summary
	}
	summary.ErrorRate = float64(s.errors) / float64(s.requests)
	summary.AvgLatencyMS = float64(s.total) / float64(s.requests) / float64(time.Millisecond)
	summary.MaxLatencyMS = float64(s.max) / float64(time.Millisecond)
	return summary
}

func metricMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	default:
		return "OTHER"
	}
}

func metricRoute(route string) string {
	if route == "" {
		return "unmatched"
	}
	return route
}
