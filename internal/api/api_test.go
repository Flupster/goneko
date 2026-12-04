package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goneko/internal/health"
)

type fakeHealth struct{ report health.Report }

func (f fakeHealth) Report() health.Report { return f.report }

func do(h HealthReporter, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	(&Server{Health: h}).Handler().
		ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestHealth(t *testing.T) {
	healthy := health.Report{Healthy: true, Checks: map[string]health.Result{"mongo": {OK: true}}}
	for _, path := range []string{"/api/health", "/api/health/"} {
		rec := do(fakeHealth{healthy}, http.MethodGet, path)
		assert.Equal(t, http.StatusOK, rec.Code, path)
		assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
		var got health.Report
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, healthy, got)
	}

	rec := do(fakeHealth{health.Report{Checks: map[string]health.Result{"irc": {Error: "disconnected"}}}},
		http.MethodGet, "/api/health")
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "Docker's healthcheck goes by the status")
	assert.Contains(t, rec.Body.String(), `"irc":{"ok":false,"error":"disconnected"}`)
}

func TestRemovedAndUnknownRoutes(t *testing.T) {
	h := fakeHealth{health.Report{Healthy: true}}
	for _, path := range []string{"/api/release", "/api/release/1", "/api/search", "/"} {
		assert.Equal(t, http.StatusNotFound, do(h, http.MethodGet, path).Code, path)
	}
	assert.Equal(t, http.StatusMethodNotAllowed, do(h, http.MethodPost, "/api/health").Code)
}

func TestMetrics(t *testing.T) {
	rec := do(fakeHealth{}, http.MethodGet, "/metrics")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/plain")
	assert.Contains(t, rec.Body.String(), "go_goroutines ", "Prometheus text format, with the Go runtime metrics")
}
