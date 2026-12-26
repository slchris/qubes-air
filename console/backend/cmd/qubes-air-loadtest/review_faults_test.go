package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The Console serves its web UI at / and the UI's own addresses are
// http://host/#dashboard, http://host/#jobs... A base URL copied from the
// browser must not turn into a PASS in which the API was never requested.
func TestReviewBrowserURLIsNotAPass(t *testing.T) {
	for _, suffix := range []string{"/#dashboard", "/#monitoring"} {
		t.Run(suffix, func(t *testing.T) {
			var apiHits atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/api/") {
					apiHits.Add(1)
					http.Error(w, "broken API", http.StatusInternalServerError)
					return
				}
				_, _ = io.WriteString(w, "<!doctype html><title>Qubes Air</title>")
			}))
			defer srv.Close()
			cfg, err := parseFlags([]string{
				"-base-url", srv.URL + suffix, "-token-file", writeTokenFile(t),
				"-stages", "1", "-stage-duration", "300ms", "-think-time", "5ms",
			})
			if err != nil {
				return // refusing the URL is a correct outcome
			}
			var out bytes.Buffer
			if err := run(context.Background(), cfg, &out); err == nil {
				t.Fatalf("PASS although the API got %d requests and answers 500 to all:\n%s", apiHits.Load(), out.String())
			}
		})
	}
}

// Production Consoles listen on loopback by default and are reached through
// qvm-connect-tcp forwards, so a loopback address says nothing about staging.
func TestReviewLoopbackConsoleNeedsAuthorization(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	cfg, err := parseFlags([]string{
		"-base-url", srv.URL, "-token-file", writeTokenFile(t),
		"-stages", "1", "-stage-duration", "200ms",
	})
	if err != nil {
		return // asked for authorization
	}
	var out bytes.Buffer
	_ = run(context.Background(), cfg, &out)
	if hits.Load() > 0 {
		t.Fatalf("%d requests sent to a loopback Console without any authorization or warning:\n%s", hits.Load(), out.String())
	}
}

// The server has constant latency and no shared limit. Stages closer than 5%
// apart can never raise throughput by 5%, so there is no plateau to report.
func TestReviewCloseStagesAreNotAPlateau(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	cfg, err := parseFlags([]string{
		"-base-url", srv.URL, "-confirm-target", srv.URL, "-token-file", writeTokenFile(t),
		"-stages", "50,51,52,100", "-stage-duration", "2s", "-think-time", "100ms",
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(context.Background(), cfg, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "throughput plateau") {
		t.Fatalf("false plateau on a server that scales linearly:\n%s", out.String())
	}
}

// A failed job lookup is not "no job found": the log stream silently leaves
// the request mix and the rest of the scenario still reports PASS.
func TestReviewFailedJobLookupIsNotReportedAsNoJob(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/jobs") {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	cfg, err := parseFlags([]string{
		"-base-url", srv.URL, "-confirm-target", srv.URL, "-token-file", writeTokenFile(t),
		"-stages", "1", "-stage-duration", "200ms", "-think-time", "5ms",
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = run(context.Background(), cfg, &out)
	if err == nil {
		t.Fatalf("failed job discovery was reported as a successful run:\n%s", out.String())
	}
	if strings.Contains(out.String(), "no job found") {
		t.Fatalf("failed job discovery was reported as no job found:\n%s", out.String())
	}
}
