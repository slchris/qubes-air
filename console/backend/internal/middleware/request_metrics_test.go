package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestMetricsSummariesAndSlidingWindow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	now := base
	metrics := NewRequestMetrics()
	metrics.window = time.Minute
	metrics.now = func() time.Time { return now }

	metrics.Observe(http.MethodGet, "/api/v1/qubes/:id", http.StatusOK, 10*time.Millisecond)
	metrics.Observe(http.MethodGet, "/api/v1/qubes/:id", http.StatusInternalServerError, 20*time.Millisecond)
	metrics.Observe(http.MethodPost, "/api/v1/qubes", http.StatusCreated, 30*time.Millisecond)
	metrics.Observe("BREW", "", http.StatusOK, 1*time.Millisecond)

	snapshot := metrics.Snapshot()
	assert.Equal(t, 60, snapshot.WindowSeconds)
	assert.Equal(t, defaultRequestMetricsSamples, snapshot.MaxSamples)
	assert.Equal(t, 4, snapshot.Aggregate.Requests)
	assert.Equal(t, 1, snapshot.Aggregate.Errors)
	assert.InDelta(t, 0.25, snapshot.Aggregate.ErrorRate, 0.0001)
	assert.InDelta(t, 15.25, snapshot.Aggregate.AvgLatencyMS, 0.001)
	assert.InDelta(t, 30, snapshot.Aggregate.MaxLatencyMS, 0.001)
	require.Len(t, snapshot.Routes, 3)
	assert.Equal(t, "/api/v1/qubes", snapshot.Routes[0].Route)
	assert.Equal(t, http.MethodPost, snapshot.Routes[0].Method)
	assert.Equal(t, "/api/v1/qubes/:id", snapshot.Routes[1].Route)
	assert.Equal(t, "OTHER", snapshot.Routes[2].Method)
	assert.Equal(t, "unmatched", snapshot.Routes[2].Route)

	now = base.Add(2 * time.Minute)
	metrics.Observe(http.MethodGet, "/api/v1/qubes/:id", http.StatusBadGateway, 40*time.Millisecond)
	snapshot = metrics.Snapshot()
	assert.Equal(t, 1, snapshot.Aggregate.Requests, "samples older than the window are not reported")
	assert.Equal(t, 1, snapshot.Aggregate.Errors)
	assert.InDelta(t, 40, snapshot.Aggregate.MaxLatencyMS, 0.001)
}

func TestRequestMetricsRingIsBounded(t *testing.T) {
	metrics := NewRequestMetrics()
	metrics.samples = make([]requestSample, 0, 2)
	for i := 0; i < 5; i++ {
		metrics.Observe(http.MethodGet, "/x", http.StatusOK, time.Duration(i)*time.Millisecond)
	}
	snapshot := metrics.Snapshot()
	assert.Equal(t, 2, snapshot.MaxSamples)
	assert.Equal(t, 2, snapshot.Aggregate.Requests)
	assert.InDelta(t, 4, snapshot.Aggregate.MaxLatencyMS, 0.001)
}

func TestRequestMetricsConcurrentWritersKeepConsistentSnapshot(t *testing.T) {
	metrics := NewRequestMetrics()
	metrics.samples = make([]requestSample, 0, 64)
	const (
		writers  = 8
		perWrite = 100
	)
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWrite; i++ {
				status := http.StatusOK
				if i%2 == 0 {
					status = http.StatusInternalServerError
				}
				metrics.Observe(http.MethodGet, "/api/v1/qubes/:id", status, time.Duration(i)*time.Microsecond)
				metrics.Snapshot()
			}
		}()
	}
	wg.Wait()

	snapshot := metrics.Snapshot()
	assert.Equal(t, 64, snapshot.Aggregate.Requests, "the ring stays bounded under concurrent writers")
	assert.Equal(t, 64, snapshot.MaxSamples)
	assert.LessOrEqual(t, snapshot.Aggregate.Errors, snapshot.Aggregate.Requests)
	require.Len(t, snapshot.Routes, 1)
	assert.Equal(t, snapshot.Aggregate.Requests, snapshot.Routes[0].Requests)
	assert.Equal(t, snapshot.Aggregate.Errors, snapshot.Routes[0].Errors)
	assert.Equal(t, http.MethodGet, snapshot.Routes[0].Method)
	assert.Equal(t, "/api/v1/qubes/:id", snapshot.Routes[0].Route)
}

func TestRequestMetricsPercentiles(t *testing.T) {
	metrics := NewRequestMetrics()
	for i := 1; i <= 100; i++ {
		metrics.Observe(http.MethodGet, "/api/v1/qubes/:id", http.StatusOK, time.Duration(i)*time.Millisecond)
	}

	snapshot := metrics.Snapshot()
	assert.Equal(t, 100, snapshot.Aggregate.Requests)
	assert.InDelta(t, 50, snapshot.Aggregate.P50LatencyMS, 0.001)
	assert.InDelta(t, 95, snapshot.Aggregate.P95LatencyMS, 0.001)
	assert.InDelta(t, 99, snapshot.Aggregate.P99LatencyMS, 0.001)
	require.Len(t, snapshot.Routes, 1)
	assert.Equal(t, 100, snapshot.Routes[0].Requests)
	assert.InDelta(t, 50, snapshot.Routes[0].P50LatencyMS, 0.001)
	assert.InDelta(t, 95, snapshot.Routes[0].P95LatencyMS, 0.001)
	assert.InDelta(t, 99, snapshot.Routes[0].P99LatencyMS, 0.001)
}

func TestRequestMetricsEmptySnapshotHasZeroPercentiles(t *testing.T) {
	snapshot := NewRequestMetrics().Snapshot()
	assert.Equal(t, 0, snapshot.Aggregate.Requests)
	assert.Zero(t, snapshot.Aggregate.P50LatencyMS)
	assert.Zero(t, snapshot.Aggregate.P95LatencyMS)
	assert.Zero(t, snapshot.Aggregate.P99LatencyMS)
	assert.Empty(t, snapshot.Routes)
}

func TestRequestMetricsLabelsIgnoreQueryAndConcretePaths(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metrics := NewRequestMetrics()
	r := gin.New()
	r.Use(metrics.Middleware(), gin.Recovery())
	r.GET("/api/v1/qubes/:id", func(c *gin.Context) {
		switch c.Param("id") {
		case "panic":
			panic("boom")
		case "fail":
			c.Status(http.StatusInternalServerError)
		default:
			c.Status(http.StatusOK)
		}
	})

	for _, tc := range []struct {
		path string
		code int
	}{
		{"/api/v1/qubes/secret-id?token=TOPSECRET", http.StatusOK},
		{"/api/v1/qubes/fail?token=TOPSECRET", http.StatusInternalServerError},
		{"/api/v1/qubes/panic?token=TOPSECRET", http.StatusInternalServerError},
		{"/not-a-route/secret?token=TOPSECRET", http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
		require.Equal(t, tc.code, w.Code, tc.path)
	}

	snapshot := metrics.Snapshot()
	assert.Equal(t, 4, snapshot.Aggregate.Requests)
	assert.Equal(t, 2, snapshot.Aggregate.Errors, "the recovered panic must be recorded as a 5xx")
	require.Len(t, snapshot.Routes, 2)
	assert.Equal(t, "/api/v1/qubes/:id", snapshot.Routes[0].Route)
	assert.Equal(t, 3, snapshot.Routes[0].Requests)
	assert.Equal(t, 2, snapshot.Routes[0].Errors)
	assert.Equal(t, "unmatched", snapshot.Routes[1].Route)
	assert.Equal(t, 1, snapshot.Routes[1].Requests)

	encoded, err := json.Marshal(snapshot)
	require.NoError(t, err)
	for _, leaked := range []string{"secret-id", "TOPSECRET", "not-a-route", "panic", "fail"} {
		assert.False(t, strings.Contains(string(encoded), leaked), "metric label leaked %q: %s", leaked, encoded)
	}
}
