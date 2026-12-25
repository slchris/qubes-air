package main

import (
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/slchris/qubes-air/console/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pprofTestConfig(t *testing.T) *config.Config {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	cfg := config.DefaultConfig()
	cfg.Server.Pprof = config.PprofConfig{Enabled: true, Host: "127.0.0.1", Port: port}
	return cfg
}

func TestPprofDisabledAndNonLoopbackRefused(t *testing.T) {
	srv, addr, err := startPprofServer(config.DefaultConfig())
	require.NoError(t, err)
	assert.Nil(t, srv)
	assert.Empty(t, addr)

	cfg := pprofTestConfig(t)
	cfg.Server.Pprof.Host = "0.0.0.0"
	srv, addr, err = startPprofServer(cfg)
	require.Error(t, err)
	assert.Nil(t, srv)
	assert.Empty(t, addr)
}

func TestPprofListenErrorWhenPortBusy(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, occupied.Close())
	}()

	cfg := config.DefaultConfig()
	cfg.Server.Pprof = config.PprofConfig{
		Enabled: true,
		Host:    "127.0.0.1",
		Port:    occupied.Addr().(*net.TCPAddr).Port,
	}
	srv, addr, err := startPprofServer(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pprof listen")
	assert.Nil(t, srv)
	assert.Empty(t, addr)
}

func TestPprofServesSeparateListenerAndStopsOnShutdown(t *testing.T) {
	srv, addr, err := startPprofServer(pprofTestConfig(t))
	require.NoError(t, err)
	require.NotNil(t, srv)
	client := &http.Client{Timeout: 5 * time.Second}

	for _, path := range []string{"/debug/pprof/", "/debug/pprof/goroutine?debug=1", "/debug/pprof/heap?debug=1"} {
		resp, err := client.Get("http://" + addr + path)
		require.NoError(t, err, path)
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, readErr)
		assert.Equal(t, http.StatusOK, resp.StatusCode, path)
		assert.NotEmpty(t, body, path)
	}

	shutdownPprof(srv)
	resp, err := client.Get("http://" + addr + "/debug/pprof/")
	require.Error(t, err, "listener must stop on shutdown")
	if resp != nil {
		_ = resp.Body.Close()
	}
	shutdownPprof(nil)
}
