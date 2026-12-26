package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeTokenFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("test-token\n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	return path
}

func TestValidateTarget(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		confirm string
		ok      bool
	}{
		{"loopback requires confirmation", "http://127.0.0.1:8098", "", false},
		{"loopback with matching confirmation", "http://127.0.0.1:8098", "http://127.0.0.1:8098", true},
		{"localhost requires confirmation", "https://localhost:9443", "", false},
		{"localhost with matching confirmation", "https://localhost:9443", "https://localhost:9443", true},
		{"remote requires confirmation", "https://staging.example.net", "", false},
		{"remote with matching confirmation", "https://staging.example.net", "https://staging.example.net", true},
		{"remote with wrong confirmation", "https://staging.example.net", "https://other.example.net", false},
		{"credentials in URL", "https://user:pass@staging.example.net", "https://user:pass@staging.example.net", false},
		{"bad scheme", "ftp://127.0.0.1", "", false},
		{"missing host", "http://", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTarget(tc.raw, tc.confirm)
			if (err == nil) != tc.ok {
				t.Fatalf("validateTarget(%q, %q) error = %v, want ok=%v", tc.raw, tc.confirm, err, tc.ok)
			}
		})
	}
}

func TestParseStagesAndConfigValidation(t *testing.T) {
	got, err := parseStages("1, 4,16")
	if err != nil || len(got) != 3 || got[2] != 16 {
		t.Fatalf("parseStages = %v, %v", got, err)
	}
	for _, raw := range []string{"", "0", "abc", "1,2048"} {
		if _, err := parseStages(raw); err == nil {
			t.Fatalf("parseStages(%q) unexpectedly succeeded", raw)
		}
	}
	valid := config{
		baseURL: "http://127.0.0.1:8098", confirmTarget: "http://127.0.0.1:8098", tokenFile: "token",
		stages: []int{1}, stageDuration: time.Second, requestTimeout: time.Second,
		maxP95: time.Second, maxErrorRate: 0.01,
	}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	missingToken := valid
	missingToken.tokenFile = ""
	if err := missingToken.validate(); err == nil {
		t.Fatal("config without token file accepted")
	}
	badRate := valid
	badRate.maxErrorRate = 1.5
	if err := badRate.validate(); err == nil {
		t.Fatal("config with error rate > 1 accepted")
	}
	for _, rate := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		nanRate := valid
		nanRate.maxErrorRate = rate
		if err := nanRate.validate(); err == nil {
			t.Fatalf("config with error rate %v accepted", rate)
		}
	}
}

func TestDiscoverJobIDSkipsRunningJobs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/jobs" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"jobs":[{"id":"job-running","state":"running"},{"id":"job-done","state":"succeeded"}]}`)
	}))
	defer srv.Close()

	client := &http.Client{Timeout: 2 * time.Second}
	got, err := discoverJobID(context.Background(), client, srv.URL, "test-token")
	if err != nil || got != "job-done" {
		t.Fatalf("discoverJobID = %q, %v, want %q", got, err, "job-done")
	}
}

func TestDiscoverJobIDFailsOnLookupError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client := &http.Client{Timeout: 2 * time.Second}
	if _, err := discoverJobID(context.Background(), client, srv.URL, "test-token"); err == nil {
		t.Fatal("failed job lookup was reported as no finished job")
	}
}

func TestRunFailsWhenJobLookupFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	cfg := config{
		baseURL: srv.URL, confirmTarget: srv.URL, tokenFile: writeTokenFile(t), stages: []int{1},
		stageDuration: 100 * time.Millisecond, requestTimeout: 2 * time.Second,
		maxP95: 5 * time.Second, maxErrorRate: 0,
	}
	var out bytes.Buffer
	err := run(context.Background(), cfg, &out)
	if err == nil {
		t.Fatalf("run succeeded despite job lookup failure:\n%s", out.String())
	}
	if strings.Contains(out.String(), "no job found") {
		t.Fatalf("failed job lookup was reported as no job found:\n%s", out.String())
	}
}

func TestThroughputPlateauScalesWithConcurrency(t *testing.T) {
	if throughputPlateau(
		stageResult{concurrency: 50, rps: 680.1},
		stageResult{concurrency: 51, rps: 710.2},
	) {
		t.Fatal("linear scaling from 50 to 51 was reported as a plateau")
	}
	if !throughputPlateau(
		stageResult{concurrency: 8, rps: 100},
		stageResult{concurrency: 16, rps: 105},
	) {
		t.Fatal("unchanged throughput at double concurrency was not reported as a plateau")
	}
	if throughputPlateau(
		stageResult{concurrency: 8, rps: 100},
		stageResult{concurrency: 16, rps: 190},
	) {
		t.Fatal("near-linear scaling was reported as a plateau")
	}
}

func TestRunStopsEarlyWhenThresholdBreached(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/api/v1/jobs" && r.URL.Query().Get("limit") == "100" {
			_, _ = io.WriteString(w, `{"jobs":[]}`)
			return
		}
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := config{
		baseURL: srv.URL, confirmTarget: srv.URL, tokenFile: writeTokenFile(t), stages: []int{16},
		stageDuration: 5 * time.Second, requestTimeout: 2 * time.Second,
		maxP95: 5 * time.Second, maxErrorRate: 0.01,
	}
	var out bytes.Buffer
	start := time.Now()
	err := run(context.Background(), cfg, &out)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "threshold failed") {
		t.Fatalf("expected threshold failure, got %v\n%s", err, out.String())
	}
	if elapsed > 2*time.Second || hits.Load() > 200 {
		t.Fatalf("run kept load going after threshold breach: %d requests in %s", hits.Load(), elapsed)
	}
}

func TestRunStopsEarlyWhenP95ThresholdBreached(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/api/v1/jobs" && r.URL.Query().Get("limit") == "100" {
			_, _ = io.WriteString(w, `{"jobs":[]}`)
			return
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	cfg := config{
		baseURL: srv.URL, confirmTarget: srv.URL, tokenFile: writeTokenFile(t), stages: []int{4},
		stageDuration: 5 * time.Second, requestTimeout: 2 * time.Second,
		maxP95: 5 * time.Millisecond, maxErrorRate: 1,
	}
	var out bytes.Buffer
	start := time.Now()
	err := run(context.Background(), cfg, &out)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "threshold failed") {
		t.Fatalf("expected threshold failure, got %v\n%s", err, out.String())
	}
	if elapsed > 2*time.Second || hits.Load() > 100 {
		t.Fatalf("run kept load going after p95 breach: %d requests in %s", hits.Load(), elapsed)
	}
}

func TestRunScenarioDiscoversJobAndPassesThresholds(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		seen = append(seen, r.URL.RequestURI())
		mu.Unlock()
		if r.URL.Path == "/api/v1/jobs" && r.URL.Query().Get("limit") == "100" {
			_ = json.NewEncoder(w).Encode(map[string]any{"jobs": []map[string]string{{"id": "job-1", "state": "succeeded"}}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	cfg := config{
		baseURL: srv.URL, confirmTarget: srv.URL, tokenFile: writeTokenFile(t), stages: []int{1},
		stageDuration: 150 * time.Millisecond, requestTimeout: 2 * time.Second,
		maxP95: 5 * time.Second, maxErrorRate: 0,
	}
	var out bytes.Buffer
	if err := run(context.Background(), cfg, &out); err != nil {
		t.Fatalf("run failed: %v\n%s", err, out.String())
	}
	text := out.String()
	for _, want := range []string{"target: " + srv.URL, "knee:", "result: PASS"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, text)
		}
	}
	joined := strings.Join(seen, "\n")
	for _, want := range []string{
		"/api/v1/session", "/api/v1/zones", "/api/v1/qubes?page_size=100",
		"/api/v1/monitoring", "/api/v1/monitoring/metrics",
		"/api/v1/jobs/job-1/log/stream?offset=0",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("scenario never requested %q:\n%s", want, joined)
		}
	}
}

func TestRunFailsWhenErrorRateExceedsThreshold(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/jobs" && r.URL.Query().Get("limit") == "100" {
			_, _ = io.WriteString(w, `{"jobs":[]}`)
			return
		}
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	cfg := config{
		baseURL: srv.URL, confirmTarget: srv.URL, tokenFile: writeTokenFile(t), stages: []int{1},
		stageDuration: 100 * time.Millisecond, requestTimeout: 2 * time.Second,
		maxP95: 5 * time.Second, maxErrorRate: 0,
	}
	var out bytes.Buffer
	err := run(context.Background(), cfg, &out)
	if err == nil || !strings.Contains(err.Error(), "threshold failed") {
		t.Fatalf("expected threshold failure, got %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "knee: concurrency=1") {
		t.Fatalf("output missing knee evidence:\n%s", out.String())
	}
}

func TestGeneratorNotBottleneck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	client := &http.Client{Timeout: 2 * time.Second}
	r := runStage(context.Background(), client, srv.URL, "test-token",
		[]string{"/api/v1/session"}, 4, 500*time.Millisecond, 0,
		5*time.Second, 0)
	if r.requests == 0 || r.errors != 0 {
		t.Fatalf("unexpected local result: %+v", r)
	}
	if r.rps <= 500 {
		t.Fatalf("generator is the bottleneck: only %.1f rps against a local stub", r.rps)
	}
}

func TestParseStagesRejectsNonIncreasingOrder(t *testing.T) {
	for _, raw := range []string{"8,4", "4,4", "1,4,2"} {
		if _, err := parseStages(raw); err == nil {
			t.Fatalf("parseStages(%q) unexpectedly accepted non-increasing stages", raw)
		}
	}
	got, err := parseStages("1,4,8,16")
	if err != nil || len(got) != 4 || got[3] != 16 {
		t.Fatalf("parseStages ascending = %v, %v", got, err)
	}
	cfg := config{
		baseURL: "http://127.0.0.1:8098", confirmTarget: "http://127.0.0.1:8098", tokenFile: "token",
		stages: []int{8, 4}, stageDuration: time.Second, requestTimeout: time.Second,
		maxP95: time.Second, maxErrorRate: 0.01,
	}
	if err := cfg.validate(); err == nil {
		t.Fatal("config with non-increasing stages accepted")
	}
}

func TestRequestTreatsTruncatedBodyAsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nshort")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer srv.Close()

	client := newHTTPClient(2*time.Second, 1)
	if request(context.Background(), client, srv.URL+"/api/v1/session", "token", false) {
		t.Fatal("truncated response body was reported as success")
	}
}

func TestRequestTreatsBodyReadTimeoutAsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "short")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer srv.Close()

	client := newHTTPClient(100*time.Millisecond, 1)
	start := time.Now()
	if request(context.Background(), client, srv.URL+"/api/v1/session", "token", false) {
		t.Fatal("timed-out response body was reported as success")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("request took %s; body read timeout was not enforced", elapsed)
	}
}

func TestRequestReadsFullBodyBeforeTiming(t *testing.T) {
	payload := strings.Repeat("a", 8192)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, payload[:4096])
		w.(http.Flusher).Flush()
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(w, payload[4096:])
	}))
	defer srv.Close()

	client := newHTTPClient(2*time.Second, 1)
	start := time.Now()
	if !request(context.Background(), client, srv.URL+"/api/v1/session", "token", false) {
		t.Fatal("full response was reported as failure")
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("request returned after %s without reading the delayed rest of the body", elapsed)
	}
}

func TestRequestStopsReadingLogStreamAfterLimit(t *testing.T) {
	payload := strings.Repeat("a", 8192)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, payload[:4096])
		w.(http.Flusher).Flush()
		time.Sleep(250 * time.Millisecond)
		_, _ = io.WriteString(w, payload[4096:])
	}))
	defer srv.Close()

	client := newHTTPClient(2*time.Second, 1)
	start := time.Now()
	if !request(context.Background(), client, srv.URL+"/api/v1/jobs/job-1/log/stream?offset=0", "token", true) {
		t.Fatal("log stream was reported as failure")
	}
	if elapsed := time.Since(start); elapsed >= 150*time.Millisecond {
		t.Fatalf("log stream request waited %s instead of stopping at the 4 KiB limit", elapsed)
	}
}

func TestRunDoesNotFollowRedirects(t *testing.T) {
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/jobs" && r.URL.Query().Get("limit") == "100" {
			_, _ = io.WriteString(w, `{"jobs":[]}`)
			return
		}
		http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer redirector.Close()

	cfg := config{
		baseURL: redirector.URL, confirmTarget: redirector.URL, tokenFile: writeTokenFile(t), stages: []int{1},
		stageDuration: 100 * time.Millisecond, requestTimeout: 2 * time.Second,
		maxP95: 5 * time.Second, maxErrorRate: 0,
	}
	var out bytes.Buffer
	err := run(context.Background(), cfg, &out)
	if err == nil || !strings.Contains(err.Error(), "threshold failed") {
		t.Fatalf("expected redirect responses to fail error-rate threshold, got %v\n%s", err, out.String())
	}
	if hits := targetHits.Load(); hits != 0 {
		t.Fatalf("redirect target received %d requests; redirects must not be followed", hits)
	}
}

func TestRunStageUsesActualElapsedForRPS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	client := newHTTPClient(2*time.Second, 1)
	r := runStage(context.Background(), client, srv.URL, "token",
		[]string{"/api/v1/session"}, 1, 50*time.Millisecond, 0,
		5*time.Second, 0)
	if r.requests != 1 {
		t.Fatalf("requests = %d, want 1", r.requests)
	}
	if r.rps <= 0 || r.rps >= 10 {
		t.Fatalf("rps = %.2f, want computed from actual ~300ms elapsed (about 3.3)", r.rps)
	}
}

func TestPercentileAndReadToken(t *testing.T) {
	if percentile(nil, 0.95) != 0 {
		t.Fatal("empty percentile must be zero")
	}
	values := []time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond}
	if got := percentile(values, 0.95); got != 3*time.Millisecond {
		t.Fatalf("p95 = %v, want max", got)
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readToken(empty); err == nil {
		t.Fatal("empty token file accepted")
	}
}
