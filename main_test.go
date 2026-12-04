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

	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goneko/internal/metrics"
	"goneko/internal/nyaa"
)

// fakeDB is an in-memory releaseStore.
type fakeDB struct {
	ids        map[int64]bool
	isEmptyErr error
	upsertErr  error // every Upsert fails with this, if set
	upserts    int   // Upsert calls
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
	f.upserts++
	if f.upsertErr != nil {
		return false, f.upsertErr
	}
	isNew := !f.ids[r.ID]
	f.ids[r.ID] = true
	return isNew, nil
}

func (f *fakeDB) Count(context.Context) (int64, error) { return int64(len(f.ids)), nil }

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

func TestScrape_Metrics(t *testing.T) {
	scrapes := func(result string) float64 { return testutil.ToFloat64(metrics.Scrapes.WithLabelValues(result)) }
	ok, failed, empty := scrapes("ok"), scrapes("error"), scrapes("empty")
	newTrusted := testutil.ToFloat64(metrics.NewReleases.WithLabelValues("Anime - Raw", "trusted"))

	s, _, _ := newHealthScraper()
	ctx := context.Background()
	s.scrape(ctx, &fakeFetcher{err: errors.New("status 429")})
	s.scrape(ctx, &fakeFetcher{releases: nil})
	s.scrape(ctx, &fakeFetcher{releases: []nyaa.Release{
		{ID: 2, Category: "Anime - Raw", Trusted: true, PubDate: time.Now().Add(-time.Minute)},
		{ID: 1, Category: "Anime - Raw", Trusted: true},
	}})

	assert.Equal(t, 1.0, scrapes("ok")-ok)
	assert.Equal(t, 1.0, scrapes("error")-failed)
	assert.Equal(t, 1.0, scrapes("empty")-empty)
	assert.Equal(t, 2.0, testutil.ToFloat64(metrics.ScrapeReleases))
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.NewReleases.WithLabelValues("Anime - Raw", "trusted"))-newTrusted,
		"release 1 was already stored")
	assert.Equal(t, 2.0, testutil.ToFloat64(metrics.ReleasesStored))
	assert.InDelta(t, float64(time.Now().Unix()), testutil.ToFloat64(metrics.LastScrapeSuccess), 5)
}

func TestProcess_CountsPagesWhereEverythingIsNew(t *testing.T) {
	allNew := func() float64 { return testutil.ToFloat64(metrics.PagesAllNew) }
	before := allNew()

	s, _, logs := newTestScraper(newFakeDB(1), false)
	s.process(context.Background(), page(2, 3))
	assert.Equal(t, 1.0, allNew()-before, "nothing on the page was stored: releases were probably missed")
	assert.Contains(t, logs.String(), "probably missed")

	s.process(context.Background(), page(3, 4))
	assert.Equal(t, 1.0, allNew()-before, "release 3 overlaps with the last page")

	s, _, _ = newTestScraper(newFakeDB(), true)
	s.process(context.Background(), page(1, 2))
	assert.Equal(t, 1.0, allNew()-before, "an empty database isn't a gap")
}

func TestProcess_DetectDelaySkipsAnEmptyDatabase(t *testing.T) {
	var m dto.Metric
	count := func() uint64 {
		require.NoError(t, metrics.DetectDelay.Write(&m))
		return m.GetHistogram().GetSampleCount()
	}
	before := count()
	old := []nyaa.Release{{ID: 1, PubDate: time.Now().Add(-5 * time.Hour)}}

	s, _, _ := newTestScraper(newFakeDB(), true)
	s.process(context.Background(), old)
	assert.Equal(t, before, count(), "a first page isn't a detection delay")

	s.process(context.Background(), []nyaa.Release{{ID: 2, PubDate: time.Now().Add(-20 * time.Second)}})
	assert.Equal(t, before+1, count())
}

func TestReleasesStored_CountsOnceThenAddsNewReleases(t *testing.T) {
	db := &countingDB{fakeDB: newFakeDB(1, 2, 3)}
	s, _, _ := newTestScraper(db, false)

	s.countStored(context.Background())
	assert.Equal(t, 3.0, testutil.ToFloat64(metrics.ReleasesStored))

	s.process(context.Background(), page(3, 4, 5))
	s.process(context.Background(), page(5, 6))
	assert.Equal(t, 6.0, testutil.ToFloat64(metrics.ReleasesStored))
	assert.Equal(t, 1, db.counts, "the collection is only counted once")
}

func TestReleasesStored_RetriesAFailedCount(t *testing.T) {
	db := &countingDB{fakeDB: newFakeDB(1), err: errors.New("mongo down")}
	s, _, logs := newTestScraper(db, false)

	s.countStored(context.Background())
	assert.False(t, s.counted)
	assert.Contains(t, logs.String(), "couldn't count stored releases")

	db.err = nil
	s.process(context.Background(), page(1, 2))
	assert.Equal(t, 2.0, testutil.ToFloat64(metrics.ReleasesStored), "counted (1) before the page, then +1")
}

// countingDB counts Count calls, and can fail them.
type countingDB struct {
	*fakeDB
	counts int
	err    error
}

func (c *countingDB) Count(ctx context.Context) (int64, error) {
	c.counts++
	if c.err != nil {
		return 0, c.err
	}
	return c.fakeDB.Count(ctx)
}

func TestProcess_EmptyDatabaseIsntNewReleases(t *testing.T) {
	newNormal := func() float64 {
		return testutil.ToFloat64(metrics.NewReleases.WithLabelValues("Anime - Raw", "normal"))
	}
	before := newNormal()
	rs := func(ids ...int64) []nyaa.Release {
		var out []nyaa.Release
		for _, id := range ids {
			out = append(out, nyaa.Release{ID: id, Category: "Anime - Raw"})
		}
		return out
	}

	s, _, _ := newTestScraper(newFakeDB(), false)
	s.process(context.Background(), rs(2, 1))
	assert.Equal(t, before, newNormal(), "a first page is just releases we hadn't stored")

	s.process(context.Background(), rs(3, 2))
	assert.Equal(t, before+1, newNormal())
}

func TestScrape_DurationIncludesFailures(t *testing.T) {
	var m dto.Metric
	count := func() uint64 {
		require.NoError(t, metrics.ScrapeDuration.Write(&m))
		return m.GetHistogram().GetSampleCount()
	}
	before := count()
	s, _, _ := newHealthScraper()
	s.scrape(context.Background(), &fakeFetcher{err: errors.New("timeout")})
	assert.Equal(t, before+1, count())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.scrape(ctx, &fakeFetcher{err: context.Canceled})
	assert.Equal(t, before+1, count(), "not when shutting down")
}

func TestProcess_DetectDelayIsNeverNegative(t *testing.T) {
	var m dto.Metric
	sum := func() float64 {
		require.NoError(t, metrics.DetectDelay.Write(&m))
		return m.GetHistogram().GetSampleSum()
	}
	before := sum()
	s, _, _ := newTestScraper(newFakeDB(1), false)
	// Our clock behind nyaa's: published "in the future".
	s.process(context.Background(), []nyaa.Release{{ID: 2, PubDate: time.Now().Add(time.Minute)}})
	assert.Equal(t, before, sum())
}

func TestProcess_GivesUpOnThePageWhenSavingKeepsFailing(t *testing.T) {
	db := newFakeDB(1)
	db.upsertErr = errors.New("server selection timeout")
	s, ann, logs := newTestScraper(db, false)

	s.process(context.Background(), page(2, 3, 4, 5, 6, 7))
	assert.Equal(t, maxSaveFailures, db.upserts, "stops trying after a few failures in a row")
	assert.Empty(t, ann.ids)
	assert.Contains(t, logs.String(), `"left":3,"message":"saving keeps failing, leaving the rest of the page for the next scrape"`)

	// Mongo is back: the next scrape finds them all still new.
	db.upsertErr = nil
	s.process(context.Background(), page(2, 3, 4, 5, 6, 7))
	assert.Equal(t, []int64{2, 3, 4, 5, 6, 7}, ann.ids)
}

func TestProcess_OneFailureDoesntStopThePage(t *testing.T) {
	db := &flakyDB{fakeDB: newFakeDB(1), failID: 3}
	s, ann, _ := newTestScraper(db, false)
	s.process(context.Background(), page(2, 3, 4))
	assert.Equal(t, []int64{2, 4}, ann.ids)
}

func TestProcess_StopsMidPageOnShutdown(t *testing.T) {
	db := newFakeDB(1)
	s, ann, _ := newTestScraper(db, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.process(ctx, page(2, 3))
	assert.Zero(t, db.upserts)
	assert.Empty(t, ann.ids)
}

// flakyDB fails to save one release.
type flakyDB struct {
	*fakeDB
	failID int64
}

func (f *flakyDB) Upsert(ctx context.Context, r nyaa.Release) (bool, error) {
	if r.ID == f.failID {
		return false, errors.New("bad document")
	}
	return f.fakeDB.Upsert(ctx, r)
}

func TestReleasesStored_ResetsWhenTheDatabaseEmpties(t *testing.T) {
	db := newFakeDB(1, 2, 3)
	s, _, _ := newTestScraper(db, false)
	s.countStored(context.Background())
	assert.Equal(t, 3.0, testutil.ToFloat64(metrics.ReleasesStored))

	clear(db.ids) // Mongo lost its data
	s.process(context.Background(), page(1, 2))
	assert.Equal(t, 2.0, testutil.ToFloat64(metrics.ReleasesStored), "not 3+2")
}

func TestIRCConfig(t *testing.T) {
	env := func(kv ...string) *viper.Viper {
		v := viper.New()
		v.Set("IRC_HOST", "znc.example")
		v.Set("IRC_PORT", "6697")
		v.Set("IRC_NICK", "NekoNeko")
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v
	}

	c, err := ircConfig(env())
	require.NoError(t, err)
	assert.Equal(t, []string{"#nyaannounce", "#subsplease"}, c.Channels)
	assert.Nil(t, c.TLS, "plain TCP unless IRC_TLS")

	c, err = ircConfig(env("IRC_TLS", "true"))
	require.NoError(t, err)
	require.NotNil(t, c.TLS)
	assert.Equal(t, "znc.example", c.TLS.ServerName)

	c, err = ircConfig(env("IRC_TLS", "true", "IRC_TLS_FINGERPRINT", strings.Repeat("AB:", 31)+"AB"))
	require.NoError(t, err)
	assert.NotNil(t, c.TLS.VerifyPeerCertificate)

	for _, tc := range []struct {
		kv   []string
		want string
	}{
		{[]string{"IRC_HOST", ""}, "IRC_HOST, IRC_PORT and IRC_NICK must be set"},
		{[]string{"IRC_PORT", "70000"}, "not a valid port"},
		{[]string{"IRC_TLS_FINGERPRINT", strings.Repeat("ab", 32)}, "set IRC_TLS=true"},
		{[]string{"IRC_TLS", "true", "IRC_TLS_FINGERPRINT", "nope"}, "isn't a SHA-256 fingerprint"},
	} {
		_, err := ircConfig(env(tc.kv...))
		assert.ErrorContains(t, err, tc.want, tc.kv)
	}
}

func TestIsRemote(t *testing.T) {
	for host, want := range map[string]bool{
		"znc.minusten.tv": true,
		"203.0.113.5":     true,
		"127.0.0.1":       false,
		"::1":             false,
		"10.0.0.5":        false,
		"192.168.1.2":     false,
		"localhost":       false,
		"plexus":          false, // a Docker service name
	} {
		assert.Equal(t, want, isRemote(host), host)
	}
}
