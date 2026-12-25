package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"runtime"
	"time"

	"github.com/slchris/qubes-air/console/internal/config"
)

const pprofShutdownGrace = 5 * time.Second

func newPprofServer(cfg *config.Config) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return &http.Server{Addr: cfg.PprofAddress(), Handler: mux,
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
}

func startPprofServer(cfg *config.Config) (*http.Server, string, error) {
	if !cfg.Server.Pprof.Enabled {
		return nil, "", nil
	}
	if err := cfg.Server.Pprof.Validate(); err != nil {
		return nil, "", err
	}
	runtime.SetBlockProfileRate(1) // block/mutex profiles are empty without a rate
	runtime.SetMutexProfileFraction(1)

	srv := newPprofServer(cfg)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", srv.Addr)
	if err != nil {
		return nil, "", fmt.Errorf("pprof listen %s: %w", srv.Addr, err)
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("Profiling server error: %v", err)
		}
	}()
	log.Printf("Profiling listening on http://%s (loopback only)", ln.Addr())
	return srv, ln.Addr().String(), nil
}

func shutdownPprof(srv *http.Server) {
	if srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pprofShutdownGrace)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("Profiling forced to shut down: %v", err)
	}
}
