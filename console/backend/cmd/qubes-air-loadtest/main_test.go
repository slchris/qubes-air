package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
		{"loopback", "http://127.0.0.1:8098", "", true},
		{"localhost", "https://localhost:9443", "", true},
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
		baseURL: "http://127.0.0.1:8098", tokenFile: "token",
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
	got := discoverJobID(context.Background(), client, srv.URL, "test-token")
	if got != "job-done" {
		t.Fatalf("discoverJobID = %q, want %q", got, "job-done")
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
		baseURL: srv.URL, tokenFile: writeTokenFile(t), stages: []int{1},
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
		baseURL: srv.URL, tokenFile: writeTokenFile(t), stages: []int{1},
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
