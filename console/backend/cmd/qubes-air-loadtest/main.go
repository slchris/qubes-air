// Command qubes-air-loadtest runs a repeatable read-only staging load
// scenario against the Console API and enforces predefined thresholds.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type config struct {
	baseURL        string
	tokenFile      string
	jobID          string
	stages         []int
	stageDuration  time.Duration
	thinkTime      time.Duration
	requestTimeout time.Duration
	maxP95         time.Duration
	maxErrorRate   float64
	confirmTarget  string
}

type workerResult struct {
	requests  int
	errors    int
	latencies []time.Duration
}

type stageResult struct {
	concurrency int
	requests    int
	errors      int
	rps         float64
	p95         time.Duration
	errorRate   float64
	breach      string
}

func main() {
	cfg, err := parseFlags(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := run(context.Background(), cfg, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func parseFlags(args []string) (config, error) {
	fs := flag.NewFlagSet("qubes-air-loadtest", flag.ContinueOnError)
	var cfg config
	var stages string
	fs.StringVar(&cfg.baseURL, "base-url", "http://127.0.0.1:8098", "Console base URL (every target requires matching -confirm-target)")
	fs.StringVar(&cfg.tokenFile, "token-file", "", "file containing the API token (never pass tokens on argv)")
	fs.StringVar(&cfg.jobID, "job-id", "", "id of a finished job for log streaming (a finished job is discovered when empty)")
	fs.StringVar(&stages, "stages", "1,4,8,16", "comma-separated concurrency stages")
	fs.DurationVar(&cfg.stageDuration, "stage-duration", 15*time.Second, "duration of each stage")
	fs.DurationVar(&cfg.thinkTime, "think-time", 50*time.Millisecond, "pause after each request per worker")
	fs.DurationVar(&cfg.requestTimeout, "request-timeout", 5*time.Second, "per-request timeout")
	fs.DurationVar(&cfg.maxP95, "max-p95", 500*time.Millisecond, "failing p95 latency threshold")
	fs.Float64Var(&cfg.maxErrorRate, "max-error-rate", 0.01, "failing error-rate threshold (0-1)")
	fs.StringVar(&cfg.confirmTarget, "confirm-target", "", "exact -base-url required for every target, including loopback")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	parsed, err := parseStages(stages)
	if err != nil {
		return config{}, err
	}
	cfg.stages = parsed
	if err := cfg.validate(); err != nil {
		return config{}, err
	}
	return cfg, nil
}

func (c config) validate() error {
	if c.tokenFile == "" {
		return errors.New("-token-file is required")
	}
	if err := validateStageList(c.stages); err != nil {
		return err
	}
	if c.stageDuration <= 0 || c.requestTimeout <= 0 || c.thinkTime < 0 {
		return errors.New("-stage-duration and -request-timeout must be positive; -think-time must not be negative")
	}
	if c.maxP95 <= 0 {
		return errors.New("-max-p95 must be positive")
	}
	if math.IsNaN(c.maxErrorRate) || c.maxErrorRate < 0 || c.maxErrorRate > 1 {
		return errors.New("-max-error-rate must be between 0 and 1")
	}
	return validateTarget(c.baseURL, c.confirmTarget)
}

func parseStages(raw string) ([]int, error) {
	var out []int
	for _, part := range strings.Split(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 || n > 1024 {
			return nil, fmt.Errorf("invalid concurrency stage %q", part)
		}
		out = append(out, n)
	}
	if err := validateStageList(out); err != nil {
		return nil, err
	}
	return out, nil
}

func validateStageList(stages []int) error {
	if len(stages) == 0 {
		return errors.New("at least one concurrency stage is required")
	}
	for i, n := range stages {
		if n < 1 || n > 1024 {
			return fmt.Errorf("invalid concurrency stage %d", n)
		}
		if i > 0 && n <= stages[i-1] {
			return fmt.Errorf("concurrency stages must be strictly increasing: %v", stages)
		}
	}
	return nil
}

func validateTarget(raw, confirm string) error {
	u, err := parseTargetOrigin(raw)
	if err != nil {
		return err
	}
	if confirm == raw {
		return nil
	}
	if isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("loopback target %q requires -confirm-target=%q because it may be an SSH forward to production (production load tests need explicit authorization)", raw, raw)
	}
	return fmt.Errorf("non-loopback target %q requires -confirm-target=%q (staging only; production needs explicit authorization)", raw, raw)
}

func parseTargetOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid -base-url %q", raw)
	}
	if u.User != nil {
		return nil, errors.New("-base-url must not contain credentials")
	}
	if strings.Contains(raw, "#") || hasPathOrSuffix(u) {
		return nil, fmt.Errorf("-base-url %q must be an origin (scheme, host and optional port) without path, query or fragment", raw)
	}
	return u, nil
}

func hasPathOrSuffix(u *url.URL) bool {
	return (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != ""
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func readToken(path string) (string, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- operator-supplied token file path, not request data
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", errors.New("token file is empty")
	}
	return token, nil
}

func newHTTPClient(timeout time.Duration, maxConcurrency int) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			MaxIdleConns:        maxConcurrency * 2,
			MaxIdleConnsPerHost: maxConcurrency * 2,
			IdleConnTimeout:     30 * time.Second,
		},
	}
}

func run(ctx context.Context, cfg config, out io.Writer) error {
	token, err := readToken(cfg.tokenFile)
	if err != nil {
		return err
	}
	base := strings.TrimRight(cfg.baseURL, "/")
	maxConcurrency := cfg.stages[len(cfg.stages)-1]
	client := newHTTPClient(cfg.requestTimeout, maxConcurrency)
	jobID := cfg.jobID
	if jobID == "" {
		discovered, err := discoverJobID(ctx, client, base, token)
		if err != nil {
			return err
		}
		jobID = discovered
	}
	paths := scenarioPaths(jobID)
	fmt.Fprintf(out, "target: %s\n", base)
	fmt.Fprintf(out, "scenario: %d endpoints round-robin, think-time=%s", len(paths), cfg.thinkTime)
	if jobID == "" {
		fmt.Fprint(out, " (no job found; log stream skipped)")
	}
	fmt.Fprintf(out, "\nthresholds: p95 <= %s, error rate <= %.2f%%\n", cfg.maxP95, cfg.maxErrorRate*100)
	writeStageHeader(out)
	var results []stageResult
	var prev *stageResult
	for _, concurrency := range cfg.stages {
		r := runStage(ctx, client, base, token, paths, concurrency, cfg.stageDuration, cfg.thinkTime, cfg.maxP95, cfg.maxErrorRate)
		writeStageResult(out, r, prev)
		results = append(results, r)
		if r.breach != "" {
			fmt.Fprintf(out, "knee: concurrency=%d reason=%s\n", r.concurrency, r.breach)
			writeThroughputSummary(out, results)
			return fmt.Errorf("threshold failed at concurrency %d: %s", r.concurrency, r.breach)
		}
		prev = &results[len(results)-1]
	}
	writeThroughputSummary(out, results)
	fmt.Fprintln(out, "result: PASS")
	return nil
}

func writeStageHeader(out io.Writer) {
	fmt.Fprintln(out, "stage: concurrency requests rps p95 errors error_rate concurrency_delta rps_delta")
}

func writeStageResult(out io.Writer, r stageResult, prev *stageResult) {
	concurrencyDelta, rpsDelta := "-", "-"
	if prev != nil {
		concurrencyDelta = percentChange(float64(prev.concurrency), float64(r.concurrency))
		rpsDelta = percentChange(prev.rps, r.rps)
	}
	fmt.Fprintf(out, "  %d  %d  %.1f  %s  %d  %.2f%%  %s  %s\n",
		r.concurrency, r.requests, r.rps, r.p95, r.errors, r.errorRate*100,
		concurrencyDelta, rpsDelta)
}

func percentChange(previous, current float64) string {
	if previous == 0 {
		return "-"
	}
	return fmt.Sprintf("%+.1f%%", (current-previous)/previous*100)
}

func writeThroughputSummary(out io.Writer, stages []stageResult) {
	if len(stages) == 0 {
		return
	}
	peak := stages[0]
	for _, s := range stages[1:] {
		if s.rps >= peak.rps {
			peak = s
		}
	}
	last := stages[len(stages)-1]
	if peak.rps < last.rps || peak.concurrency != last.concurrency {
		drop := 0.0
		if peak.rps > 0 {
			drop = (peak.rps - last.rps) / peak.rps * 100
		}
		fmt.Fprintf(out, "throughput: peak concurrency=%d (%.1f rps); last stage concurrency=%d (%.1f rps) is %.1f%% lower\n",
			peak.concurrency, peak.rps, last.concurrency, last.rps, drop)
		return
	}
	if len(stages) == 1 {
		fmt.Fprintf(out, "throughput: peak concurrency=%d (%.1f rps); single stage\n", peak.concurrency, peak.rps)
		return
	}
	prev := stages[len(stages)-2]
	fmt.Fprintf(out, "throughput: peak concurrency=%d (%.1f rps); last stage rps %s and concurrency %s vs previous\n",
		peak.concurrency, peak.rps,
		percentChange(prev.rps, last.rps),
		percentChange(float64(prev.concurrency), float64(last.concurrency)))
}

func discoverJobID(ctx context.Context, client *http.Client, base, token string) (string, error) {
	// Log streaming for a queued or running job does not close until the job
	// finishes, so every request would wait for the per-request timeout. Pick
	// the newest finished job instead of merely the newest job.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/jobs?limit=100", nil)
	if err != nil {
		return "", fmt.Errorf("discover finished job: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("discover finished job: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("discover finished job: unexpected status %d", resp.StatusCode)
	}
	var body struct {
		Jobs []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"jobs"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", fmt.Errorf("discover finished job: decode response: %w", err)
	}
	for _, job := range body.Jobs {
		if job.State == "queued" || job.State == "running" {
			continue
		}
		if job.ID != "" {
			return job.ID, nil
		}
	}
	return "", nil
}

func scenarioPaths(jobID string) []string {
	paths := []string{
		"/api/v1/session",
		"/api/v1/zones",
		"/api/v1/qubes?page_size=100",
		"/api/v1/jobs?limit=100",
		"/api/v1/monitoring",
		"/api/v1/monitoring/metrics",
	}
	if jobID != "" {
		paths = append(paths, "/api/v1/jobs/"+url.PathEscape(jobID)+"/log/stream?offset=0")
	}
	return paths
}

func runStage(
	ctx context.Context,
	client *http.Client,
	base, token string,
	paths []string,
	concurrency int,
	duration, thinkTime, maxP95 time.Duration,
	maxErrorRate float64,
) stageResult {
	started := time.Now()
	deadline := started.Add(duration)
	results := make(chan workerResult, concurrency)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(offset int) {
			defer wg.Done()
			results <- runWorker(ctx, client, base, token, paths, offset, deadline, thinkTime)
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(started)
	close(results)
	r := stageResult{concurrency: concurrency}
	var all []time.Duration
	for wr := range results {
		r.requests += wr.requests
		r.errors += wr.errors
		all = append(all, wr.latencies...)
	}
	if elapsed > 0 {
		r.rps = float64(r.requests) / elapsed.Seconds()
	}
	if r.requests > 0 {
		r.errorRate = float64(r.errors) / float64(r.requests)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	r.p95 = percentile(all, 0.95)
	var breaches []string
	if r.p95 > maxP95 {
		breaches = append(breaches, fmt.Sprintf("p95 %s > %s", r.p95, maxP95))
	}
	if r.errorRate > maxErrorRate {
		breaches = append(breaches, fmt.Sprintf("error rate %.2f%% > %.2f%%", r.errorRate*100, maxErrorRate*100))
	}
	r.breach = strings.Join(breaches, "; ")
	return r
}

func runWorker(
	ctx context.Context,
	client *http.Client,
	base, token string,
	paths []string,
	offset int,
	deadline time.Time,
	thinkTime time.Duration,
) workerResult {
	var res workerResult
	for seq := 0; ctx.Err() == nil && time.Now().Before(deadline); seq++ {
		path := paths[(seq+offset)%len(paths)]
		target := base + path
		start := time.Now()
		ok := request(ctx, client, target, token, isLogStream(path))
		res.latencies = append(res.latencies, time.Since(start))
		res.requests++
		if !ok {
			res.errors++
		}
		if thinkTime > 0 {
			timer := time.NewTimer(thinkTime)
			select {
			case <-ctx.Done():
				timer.Stop()
				return res
			case <-timer.C:
			}
		}
	}
	return res
}

func isLogStream(path string) bool {
	u, err := url.Parse(path)
	if err != nil {
		return false
	}
	return strings.HasSuffix(u.Path, "/log/stream")
}

func request(ctx context.Context, client *http.Client, target, token string, stream bool) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	var body io.Reader = resp.Body
	if stream {
		body = io.LimitReader(resp.Body, 4096)
	}
	if _, err := io.Copy(io.Discard, body); err != nil {
		return false
	}
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
