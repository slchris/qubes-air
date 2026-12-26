package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/slchris/qubes-air/console/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// jsonBodyRoutes lists every route whose handler calls ShouldBindJSON. Keep it
// in sync when adding a JSON route: TestJSONBodyRoutesRejectOversizedBodies is
// the wiring check that BodyLimit maps every bind failure to 413.
var jsonBodyRoutes = []struct {
	method string
	path   string
}{
	{http.MethodPost, "/api/v1/session"},
	{http.MethodPost, "/api/v1/zones"},
	{http.MethodPut, "/api/v1/zones/zone-x"},
	{http.MethodPost, "/api/v1/qubes"},
	{http.MethodPut, "/api/v1/qubes/qube-x"},
	{http.MethodPost, "/api/v1/qubes/qube-x/purge"},
	{http.MethodPut, "/api/v1/settings"},
	{http.MethodPost, "/api/v1/infrastructure"},
	{http.MethodPut, "/api/v1/infrastructure/infra-x"},
	{http.MethodPost, "/api/v1/credentials"},
	{http.MethodPut, "/api/v1/credentials/cred-x"},
}

const bodyLimitZoneToken = "zone-op-token-0123456789abcdef0123456789"

func newBodyLimitTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := config.DefaultConfig()
	cfg.Server.Mode = gin.TestMode
	cfg.Server.RateLimitPerSec = 1000
	cfg.Server.RateLimitBurst = 1000
	cfg.Database.DSN = filepath.Join(t.TempDir(), "console.db")
	cfg.Auth.APIToken = adminTokenValue
	cfg.Auth.Tokens = []config.ScopedToken{
		{Name: "zone-op", Token: bodyLimitZoneToken, Scope: "control", Zones: []string{"zone-a"}},
	}

	deps, err := initDependencies(cfg)
	require.NoError(t, err)
	t.Cleanup(deps.Close)
	return setupRouter(cfg, deps)
}

func TestJSONBodyRoutesRejectOversizedBodies(t *testing.T) {
	router := newBodyLimitTestRouter(t)

	oversized := []byte(`{"pad":"` + strings.Repeat("x", int(config.DefaultMaxBodyBytes)) + `"}`)
	for _, route := range jsonBodyRoutes {
		for _, chunked := range []bool{false, true} {
			name := route.method + " " + route.path
			if chunked {
				name += " chunked"
			}
			t.Run(name, func(t *testing.T) {
				req := httptest.NewRequest(route.method, route.path, bytes.NewReader(oversized))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+adminTokenValue)
				if chunked {
					req.ContentLength = -1
					req.TransferEncoding = []string{"chunked"}
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
			})
		}
	}
}

func sendBodyLimitRequest(t *testing.T, router http.Handler, method, path, token, body string, chunked bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.RemoteAddr = "127.0.0.1:40000"
	if chunked {
		req.ContentLength = -1
		req.TransferEncoding = []string{"chunked"}
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestSmallInvalidJSONPrefixWithOversizedBodyRejected(t *testing.T) {
	router := newBodyLimitTestRouter(t)
	body := `{}` + strings.Repeat(" ", int(config.DefaultMaxBodyBytes)+10)
	for _, path := range []string{"/api/v1/credentials", "/api/v1/zones", "/api/v1/qubes", "/api/v1/infrastructure"} {
		for _, chunked := range []bool{false, true} {
			name := path
			if chunked {
				name += " chunked"
			}
			t.Run(name, func(t *testing.T) {
				w := sendBodyLimitRequest(t, router, http.MethodPost, path, adminTokenValue, body, chunked)
				assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
			})
		}
	}
}

func TestZoneTokenOversizedQubeCreateReturns413(t *testing.T) {
	router := newBodyLimitTestRouter(t)
	body := `{"name":"q","type":"app","zone_id":"zone-a"}` + strings.Repeat(" ", int(config.DefaultMaxBodyBytes)+10)
	for _, chunked := range []bool{false, true} {
		name := "declared"
		if chunked {
			name = "chunked"
		}
		t.Run(name, func(t *testing.T) {
			w := sendBodyLimitRequest(t, router, http.MethodPost, "/api/v1/qubes", bodyLimitZoneToken, body, chunked)
			assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
		})
	}
}

func TestDesktopRoutesRejectOversizedTrailingJSON(t *testing.T) {
	router := newBodyLimitTestRouter(t)
	trailing := strings.Repeat("x", int(config.DefaultMaxBodyBytes)+10)
	for _, tc := range []struct{ path, prefix string }{
		{"/api/v1/qubes/qube-1/desktop-access", `{"operation":"frame"}`},
		{"/api/v1/qubes/qube-1/desktop-frame", `{"grant":"x"}`},
	} {
		for _, chunked := range []bool{false, true} {
			name := tc.path
			if chunked {
				name += " chunked"
			}
			t.Run(name, func(t *testing.T) {
				w := sendBodyLimitRequest(t, router, http.MethodPost, tc.path, adminTokenValue, tc.prefix+trailing, chunked)
				assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
			})
		}
	}
}

func TestOversizedTrailingJSONBodyRejectedWithoutCreatingRecord(t *testing.T) {
	valid := `{"name":"body-limit-proof","type":"proxmox","secret":"x"}`
	body := []byte(valid + strings.Repeat("x", int(config.DefaultMaxBodyBytes)+1))
	cases := []struct {
		name    string
		chunked bool
	}{
		{name: "declared length"},
		{name: "chunked", chunked: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := newBodyLimitTestRouter(t)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/credentials", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+adminTokenValue)
			if tc.chunked {
				req.ContentLength = -1
				req.TransferEncoding = []string{"chunked"}
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())

			list := httptest.NewRequest(http.MethodGet, "/api/v1/credentials", nil)
			list.Header.Set("Authorization", "Bearer "+adminTokenValue)
			lw := httptest.NewRecorder()
			router.ServeHTTP(lw, list)
			require.Equal(t, http.StatusOK, lw.Code, lw.Body.String())
			var resp struct {
				Total int `json:"total"`
			}
			require.NoError(t, json.Unmarshal(lw.Body.Bytes(), &resp))
			assert.Zero(t, resp.Total, "oversized request must not create a credential")
		})
	}
}
