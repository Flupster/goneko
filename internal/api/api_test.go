package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goneko/internal/health"
	"goneko/internal/nyaa"
)

type fakeStore struct {
	releases []nyaa.Release // newest first
	err      error
	gotLimit int64
}

func (f *fakeStore) Latest(_ context.Context, n int64) ([]nyaa.Release, error) {
	f.gotLimit = n
	if f.err != nil {
		return nil, f.err
	}
	return f.releases, nil
}

func (f *fakeStore) Get(_ context.Context, id int64) (*nyaa.Release, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, r := range f.releases {
		if r.ID == id {
			return &r, nil
		}
	}
	return nil, nil
}

func do(st Releases, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	(&Server{Store: st, Log: zerolog.Nop()}).Handler().ServeHTTP(rec, req)
	return rec
}

func get(st Releases, path string) *httptest.ResponseRecorder {
	return do(st, httptest.NewRequest(http.MethodGet, path, nil))
}

func TestLatest(t *testing.T) {
	st := &fakeStore{releases: []nyaa.Release{{ID: 9, Title: "new"}, {ID: 5, Title: "old"}}}

	for _, path := range []string{"/api/release", "/api/release/"} {
		t.Run(path, func(t *testing.T) {
			rec := get(st, path)
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")

			var got []nyaa.Release
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			require.Len(t, got, 2)
			assert.Equal(t, int64(9), got[0].ID)
			assert.Equal(t, int64(5), got[1].ID)
			assert.Equal(t, int64(100), st.gotLimit, "should ask the store for 100 releases")
		})
	}
}

func TestLatest_EmptyIsArray(t *testing.T) {
	rec := get(&fakeStore{releases: []nyaa.Release{}}, "/api/release")
	assert.JSONEq(t, "[]", rec.Body.String())
}

func TestGetRelease(t *testing.T) {
	st := &fakeStore{releases: []nyaa.Release{{ID: 7, Title: "mid"}}}

	cases := []struct {
		path string
		code int
		body string // substring
	}{
		{"/api/release/7", http.StatusOK, `"title":"mid"`},
		{"/api/release/7/", http.StatusOK, `"title":"mid"`},
		{"/api/release/8", http.StatusNotFound, `"error":"release not found"`},
		{"/api/release/abc", http.StatusBadRequest, `"error":"id must be a positive integer"`},
		{"/api/release/0", http.StatusBadRequest, `"error"`},
		{"/api/release/-1", http.StatusBadRequest, `"error"`},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			rec := get(st, tc.path)
			assert.Equal(t, tc.code, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.body)
		})
	}
}

func TestStoreErrors(t *testing.T) {
	st := &fakeStore{err: errors.New("mongo down")}
	for _, path := range []string{"/api/release", "/api/release/1"} {
		t.Run(path, func(t *testing.T) {
			rec := get(st, path)
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.NotContains(t, rec.Body.String(), "mongo down", "internal error leaked to client")
		})
	}
}

func TestRemovedAndUnknownRoutes(t *testing.T) {
	for _, path := range []string{"/api/search", "/api/v1/release", "/", "/api/release/1/extra"} {
		assert.Equal(t, http.StatusNotFound, get(&fakeStore{}, path).Code, path)
	}
	rec := do(&fakeStore{}, httptest.NewRequest(http.MethodPost, "/api/release", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestCORS(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/release", nil)
	req.Header.Set("Origin", "https://example.com")
	rec := do(&fakeStore{}, req)
	assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))

	preflight := httptest.NewRequest(http.MethodOptions, "/api/release", nil)
	preflight.Header.Set("Origin", "https://example.com")
	preflight.Header.Set("Access-Control-Request-Method", http.MethodGet)
	rec = do(&fakeStore{}, preflight)
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Contains(t, rec.Header().Get("Access-Control-Allow-Methods"), http.MethodGet)
}

type fakeHealth struct{ report health.Report }

func (f fakeHealth) Report() health.Report { return f.report }

func getHealth(h HealthReporter) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	(&Server{Store: &fakeStore{}, Health: h, Log: zerolog.Nop()}).Handler().
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	return rec
}

func TestHealth(t *testing.T) {
	healthy := health.Report{Healthy: true, Checks: map[string]health.Result{"mongo": {OK: true}}}
	rec := getHealth(fakeHealth{healthy})
	assert.Equal(t, http.StatusOK, rec.Code)
	var got health.Report
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, healthy, got)

	rec = getHealth(fakeHealth{health.Report{Checks: map[string]health.Result{"irc": {Error: "disconnected"}}}})
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "Docker's healthcheck goes by the status")
	assert.Contains(t, rec.Body.String(), `"irc":{"ok":false,"error":"disconnected"}`)
}

func TestHealth_OnlyWithAMonitor(t *testing.T) {
	assert.Equal(t, http.StatusNotFound, get(&fakeStore{}, "/api/health").Code)
}
