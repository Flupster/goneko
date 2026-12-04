package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"

	"goneko/internal/nyaa"
)

// fakeDB is an in-memory releaseStore.
type fakeDB struct {
	ids        map[int64]bool
	isEmptyErr error
}

func newFakeDB(ids ...int64) *fakeDB {
	db := &fakeDB{ids: map[int64]bool{}}
	for _, id := range ids {
		db.ids[id] = true
	}
	return db
}

func (f *fakeDB) IsEmpty(context.Context) (bool, error) {
	return len(f.ids) == 0, f.isEmptyErr
}

func (f *fakeDB) Upsert(_ context.Context, r nyaa.Release) (bool, error) {
	isNew := !f.ids[r.ID]
	f.ids[r.ID] = true
	return isNew, nil
}

// fakeAnnouncer records what would have gone to IRC.
type fakeAnnouncer struct{ ids []int64 }

func (f *fakeAnnouncer) Release(r nyaa.Release) error {
	f.ids = append(f.ids, r.ID)
	return nil
}

// page returns releases newest first, like nyaa lists them.
func page(ids ...int64) []nyaa.Release {
	var rs []nyaa.Release
	for i := len(ids) - 1; i >= 0; i-- {
		rs = append(rs, nyaa.Release{ID: ids[i], Title: "release"})
	}
	return rs
}

func newTestScraper(db releaseStore, announceOnEmptyDB bool) (*scraper, *fakeAnnouncer, *bytes.Buffer) {
	var logs bytes.Buffer
	ann := &fakeAnnouncer{}
	return &scraper{log: zerolog.New(&logs), db: db, ann: ann, announceOnEmptyDB: announceOnEmptyDB}, ann, &logs
}

func TestProcess_EmptyDBSavesWithoutAnnouncing(t *testing.T) {
	db := newFakeDB()
	s, ann, logs := newTestScraper(db, false)

	s.process(context.Background(), page(1, 2, 3))

	assert.Empty(t, ann.ids, "nothing announced when the database was empty")
	assert.Len(t, db.ids, 3, "but everything was saved")
	assert.Contains(t, logs.String(), `"level":"warn"`)
	assert.Contains(t, logs.String(), "database is empty")
	assert.Contains(t, logs.String(), `"new":3,"announced":0`)

	// Next scrape: the database has data again, so new releases are
	// announced as normal and already-seen ones aren't.
	s.process(context.Background(), page(2, 3, 4, 5))
	assert.Equal(t, []int64{4, 5}, ann.ids)
}

func TestProcess_EmptyDBAnnouncesWhenEnabled(t *testing.T) {
	s, ann, logs := newTestScraper(newFakeDB(), true)

	s.process(context.Background(), page(1, 2, 3))

	assert.Equal(t, []int64{1, 2, 3}, ann.ids, "oldest first")
	assert.Contains(t, logs.String(), "ANNOUNCE_ON_EMPTY_DB=true")
	assert.Contains(t, logs.String(), `"level":"warn"`)
}

func TestProcess_AnnouncesOnlyNewReleases(t *testing.T) {
	s, ann, logs := newTestScraper(newFakeDB(1, 2), false)

	s.process(context.Background(), page(1, 2, 3))

	assert.Equal(t, []int64{3}, ann.ids)
	assert.NotContains(t, logs.String(), "database is empty")
}

func TestProcess_AnnouncesIfEmptyCheckFails(t *testing.T) {
	db := newFakeDB(1)
	db.isEmptyErr = errors.New("mongo hiccup")
	s, ann, logs := newTestScraper(db, false)

	s.process(context.Background(), page(1, 2))

	assert.Equal(t, []int64{2}, ann.ids, "can't tell, so behave normally")
	assert.Contains(t, logs.String(), "couldn't check whether the database is empty")
}

// fakeFetcher returns a fixed page or error.
type fakeFetcher struct {
	releases []nyaa.Release
	err      error
}

func (f *fakeFetcher) FetchList(context.Context, int) ([]nyaa.Release, error) {
	return f.releases, f.err
}

// newHealthScraper returns a scraper that has gone without a successful
// scrape for longer than staleAfter since it started.
func newHealthScraper() (*scraper, *fakeAnnouncer, *bytes.Buffer) {
	s, ann, logs := newTestScraper(newFakeDB(1), false)
	s.staleAfter = time.Minute
	s.started = time.Now().Add(-2 * time.Minute)
	return s, ann, logs
}

func TestHealth_HealthyAtStartup(t *testing.T) {
	s, _, _ := newTestScraper(newFakeDB(), false)
	s.staleAfter, s.started = time.Minute, time.Now()
	assert.NoError(t, s.health(context.Background()), "the first scrape hasn't had a chance yet")
}

func TestHealth_FailingScrapes(t *testing.T) {
	s, _, logs := newHealthScraper()
	ctx := context.Background()

	s.scrape(ctx, &fakeFetcher{err: errors.New("GET https://nyaa.si/?p=0: status 429")})
	err := s.health(ctx)
	assert.ErrorContains(t, err, "no successful scrape since startup for 2m0s")
	assert.ErrorContains(t, err, "last error: GET https://nyaa.si/?p=0: status 429")
	assert.Contains(t, logs.String(), "scrape failed")

	s.scrape(ctx, &fakeFetcher{releases: page(1, 2)})
	assert.NoError(t, s.health(ctx), "healthy again after a good scrape")

	// Stale again later, mentioning the last good scrape rather than startup.
	s.lastOK = time.Now().Add(-90 * time.Second)
	s.scrape(ctx, &fakeFetcher{err: errors.New("timeout")})
	assert.ErrorContains(t, s.health(ctx), "no successful scrape for 1m30s (last error: timeout)")
}

func TestScrape_EmptyPageIsAFailure(t *testing.T) {
	s, ann, logs := newHealthScraper()
	ctx := context.Background()

	s.scrape(ctx, &fakeFetcher{releases: nil})

	assert.Empty(t, ann.ids)
	assert.Contains(t, logs.String(), `"level":"warn","message":"nyaa page had no releases: blocked, or the page layout changed?"`)
	assert.ErrorContains(t, s.health(ctx), "nyaa page had no releases")
}

func TestScrape_ProcessesAGoodPage(t *testing.T) {
	s, ann, _ := newHealthScraper()
	s.scrape(context.Background(), &fakeFetcher{releases: page(1, 2, 3)})
	assert.Equal(t, []int64{2, 3}, ann.ids)
	assert.NoError(t, s.health(context.Background()))
}

func TestScrape_ShutdownIsNotAFailure(t *testing.T) {
	s, _, logs := newTestScraper(newFakeDB(), false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.scrape(ctx, &fakeFetcher{err: context.Canceled})
	assert.NotContains(t, logs.String(), "scrape failed")
	assert.Nil(t, s.lastErr)
}

func TestRunHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/health", r.URL.Path)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"healthy":true}`))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	_, port, _ := strings.Cut(addr, ":")

	var out bytes.Buffer
	assert.Equal(t, 0, runHealthcheck(addr, &out))
	assert.Contains(t, out.String(), `{"healthy":true}`)
	assert.Equal(t, 0, runHealthcheck(":"+port, &out), "no host means this machine")

	status = http.StatusServiceUnavailable
	assert.Equal(t, 1, runHealthcheck(addr, &out))
}

func TestRunHealthcheck_Unreachable(t *testing.T) {
	var out bytes.Buffer
	assert.Equal(t, 1, runHealthcheck("", &out))
	assert.Contains(t, out.String(), "the API is disabled")

	srv := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(srv.URL, "http://")
	srv.Close() // nothing listening any more
	out.Reset()
	assert.Equal(t, 1, runHealthcheck(addr, &out))
	assert.Contains(t, out.String(), "GET http://"+addr+"/api/health")
}
