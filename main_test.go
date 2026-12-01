package main

import (
	"bytes"
	"context"
	"errors"
	"testing"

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
