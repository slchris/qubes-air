package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoopbackTargetRequiresConfirmationEvenForForwardedPort(t *testing.T) {
	for _, raw := range []string{
		"http://127.0.0.1:8098",
		"http://127.0.0.1:43269",
		"https://localhost:9443",
	} {
		if _, err := parseFlags([]string{"-token-file=token", "-base-url=" + raw}); err == nil {
			t.Errorf("parseFlags accepted loopback target %q without -confirm-target", raw)
		}
		if _, err := parseFlags([]string{
			"-token-file=token", "-base-url=" + raw, "-confirm-target=" + raw,
		}); err != nil {
			t.Errorf("parseFlags rejected confirmed loopback target %q: %v", raw, err)
		}
	}
}

func TestBareHashBaseURLRejected(t *testing.T) {
	for _, raw := range []string{"http://127.0.0.1:8098/#", "http://127.0.0.1:8098#"} {
		if _, err := parseFlags([]string{
			"-token-file=token", "-base-url=" + raw, "-confirm-target=" + raw,
		}); err == nil {
			t.Errorf("parseFlags accepted base URL with empty fragment: %q", raw)
		}
	}
}

func renderStages(stages []stageResult) string {
	var out bytes.Buffer
	writeStageHeader(&out)
	var prev *stageResult
	for i := range stages {
		writeStageResult(&out, stages[i], prev)
		prev = &stages[i]
	}
	writeThroughputSummary(&out, stages)
	return out.String()
}

func TestDenseStagesStillGrowingFacts(t *testing.T) {
	out := renderStages([]stageResult{
		{concurrency: 40, rps: 1000},
		{concurrency: 41, rps: 1100},
		{concurrency: 42, rps: 1250},
	})
	for _, want := range []string{
		" 40  0  1000.0  0s  0  0.00%  -  -\n",
		" 41  0  1100.0  0s  0  0.00%  +2.5%  +10.0%\n",
		" 42  0  1250.0  0s  0  0.00%  +2.4%  +13.6%\n",
		"throughput: peak concurrency=42 (1250.0 rps); last stage rps +13.6% and concurrency +2.4% vs previous\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestFlatThroughputFacts(t *testing.T) {
	out := renderStages([]stageResult{
		{concurrency: 1, rps: 100},
		{concurrency: 2, rps: 100},
		{concurrency: 4, rps: 100},
	})
	for _, want := range []string{
		" 1  0  100.0  0s  0  0.00%  -  -\n",
		" 2  0  100.0  0s  0  0.00%  +100.0%  +0.0%\n",
		" 4  0  100.0  0s  0  0.00%  +100.0%  +0.0%\n",
		"throughput: peak concurrency=4 (100.0 rps); last stage rps +0.0% and concurrency +100.0% vs previous\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestThroughputDropFacts(t *testing.T) {
	out := renderStages([]stageResult{
		{concurrency: 1, rps: 100},
		{concurrency: 2, rps: 120},
		{concurrency: 4, rps: 30},
	})
	for _, want := range []string{
		" 4  0  30.0  0s  0  0.00%  +100.0%  -75.0%\n",
		"throughput: peak concurrency=2 (120.0 rps); last stage concurrency=4 (30.0 rps) is 75.0% lower\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestRunExecutesEveryStageWhenThroughputIsFlat(t *testing.T) {
	const slot = 20 * time.Millisecond
	var mu sync.Mutex
	var next time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/jobs" && r.URL.Query().Get("limit") == "100" {
			_, _ = io.WriteString(w, `{"jobs":[]}`)
			return
		}
		mu.Lock()
		now := time.Now()
		if next.Before(now) {
			next = now
		}
		wait := time.Until(next)
		next = next.Add(slot)
		mu.Unlock()
		if wait > 0 {
			time.Sleep(wait)
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	cfg := config{
		baseURL: srv.URL, tokenFile: writeTokenFile(t), jobID: "job-1",
		stages:        []int{1, 2, 4},
		stageDuration: 300 * time.Millisecond, requestTimeout: 2 * time.Second,
		maxP95: 5 * time.Second, maxErrorRate: 0,
	}
	var out bytes.Buffer
	if err := run(context.Background(), cfg, &out); err != nil {
		t.Fatalf("run failed on flat throughput: %v\n%s", err, out.String())
	}
	text := out.String()
	for _, concurrency := range cfg.stages {
		marker := fmt.Sprintf("\n  %d  ", concurrency)
		if !strings.Contains(text, marker) {
			t.Fatalf("stage concurrency=%d did not run:\n%s", concurrency, text)
		}
	}
	if !strings.Contains(text, "result: PASS") {
		t.Fatalf("output missing PASS result:\n%s", text)
	}
}

func TestConfirmTargetHelpMatchesAllTargetsBehavior(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestConfirmTargetHelpHelper$")
	cmd.Env = append(os.Environ(), "LOADTEST_HELP=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("help subprocess failed: %v\n%s", err, out)
	}
	text := string(out)
	if strings.Contains(text, "required for non-loopback targets") {
		t.Fatalf("help still says -confirm-target is only for non-loopback targets:\n%s", text)
	}
	if !strings.Contains(text, "every target") {
		t.Fatalf("help does not state that -confirm-target is required for every target:\n%s", text)
	}
}

func TestConfirmTargetHelpHelper(t *testing.T) {
	if os.Getenv("LOADTEST_HELP") != "1" {
		return
	}
	oldArgs := os.Args
	os.Args = []string{"qubes-air-loadtest", "-h"}
	defer func() { os.Args = oldArgs }()
	main()
}

func TestNaNAndOutOfRangeErrorRateRejected(t *testing.T) {
	for _, raw := range []string{"NaN", "-0.1", "1.1"} {
		if _, err := parseFlags([]string{
			"-token-file=token",
			"-base-url=http://127.0.0.1:8098",
			"-confirm-target=http://127.0.0.1:8098",
			"-max-error-rate=" + raw,
		}); err == nil {
			t.Errorf("parseFlags accepted -max-error-rate=%s", raw)
		}
	}
}
