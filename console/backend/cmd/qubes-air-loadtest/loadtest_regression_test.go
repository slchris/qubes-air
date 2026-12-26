package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestSaturatedCloseStagesReportKnee(t *testing.T) {
	slots := make(chan struct{}, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		slots <- struct{}{}
		time.Sleep(10 * time.Millisecond)
		<-slots
		_, _ = io.WriteString(w, `{"jobs":[]}`)
	}))
	defer srv.Close()
	cfg := config{
		baseURL: srv.URL, tokenFile: writeTokenFile(t),
		stages:        []int{40, 44, 48, 52, 56, 60, 64, 68, 72, 76, 80},
		stageDuration: 600 * time.Millisecond, requestTimeout: 5 * time.Second,
		maxP95: 5 * time.Second, maxErrorRate: 0.01,
	}
	var out bytes.Buffer
	if err := run(context.Background(), cfg, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "knee: none observed") {
		t.Fatalf("saturated server reported no knee:\n%s", out.String())
	}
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
