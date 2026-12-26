package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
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

func TestGrowingThroughputIsNotPlateau(t *testing.T) {
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(time.Millisecond + time.Duration(max(conns.Load()-40, 0))*250*time.Microsecond)
		_, _ = io.WriteString(w, `{"jobs":[]}`)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			conns.Add(1)
		case http.StateClosed, http.StateHijacked:
			conns.Add(-1)
		}
	}
	srv.Start()
	defer srv.Close()
	cfg := config{
		baseURL: srv.URL, confirmTarget: srv.URL, tokenFile: writeTokenFile(t),
		stages:        []int{40, 42, 44, 46, 48, 50, 52, 54, 56, 58, 60, 62, 64, 66, 68, 70, 72, 74, 76, 78, 80},
		stageDuration: time.Second, thinkTime: 50 * time.Millisecond,
		requestTimeout: 5 * time.Second, maxP95: 5 * time.Second, maxErrorRate: 0.01,
	}
	var out bytes.Buffer
	if err := run(context.Background(), cfg, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "throughput plateau") || !strings.Contains(out.String(), "\n  80  ") {
		t.Fatalf("ramp stopped on a plateau although throughput was still growing:\n%s", out.String())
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
