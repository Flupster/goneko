package store

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"goneko/internal/nyaa"
)

// These tests need a real MongoDB. Run them with e.g.
//
//	docker compose -f docker-compose.dev.yml up -d mongo
//	MONGO_TEST_URI="mongodb://neko:neko@localhost:27017/neko_test?authSource=admin" go test ./internal/store
//
// The database named in the URI is dropped afterwards, so never point this at
// the real one.
func testStore(t *testing.T) *Store {
	t.Helper()
	uri := os.Getenv("MONGO_TEST_URI")
	if uri == "" {
		t.Skip("MONGO_TEST_URI not set")
	}
	ctx := context.Background()
	s, err := Connect(ctx, uri, zerolog.Nop())
	require.NoError(t, err)
	require.NotEqual(t, "neko", s.releases.Database().Name(), "refusing to run against the production database")
	_, err = s.releases.DeleteMany(ctx, bson.M{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = s.releases.Database().Drop(context.Background())
		_ = s.Close(context.Background())
	})
	return s
}

func TestUpsertReportsNewOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	r := nyaa.Release{ID: 1, Title: "first", Seeders: 1, PubDate: time.Now().UTC().Truncate(time.Millisecond)}

	isNew, err := s.Upsert(ctx, r)
	require.NoError(t, err)
	require.True(t, isNew, "first upsert should be new")
	created := mustGet(t, s, 1).CreatedAt

	r.Seeders, r.Title = 50, "renamed"
	isNew, err = s.Upsert(ctx, r)
	require.NoError(t, err)
	require.False(t, isNew, "second upsert should not be new")

	got := mustGet(t, s, 1)
	assert.Equal(t, int64(50), got.Seeders)
	assert.Equal(t, "renamed", got.Title)
	assert.True(t, got.CreatedAt.Equal(created), "createdAt changed on update: %v -> %v", created, got.CreatedAt)
	assert.True(t, got.PubDate.Equal(r.PubDate), "pubDate = %v, want %v", got.PubDate, r.PubDate)
}

func TestGetMissing(t *testing.T) {
	s := testStore(t)
	got, err := s.Get(context.Background(), 404)
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestLatestOrderAndLimit(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for _, id := range []int64{5, 9, 7, 1, 3} {
		_, err := s.Upsert(ctx, nyaa.Release{ID: id})
		require.NoError(t, err)
	}

	got, err := s.Latest(ctx, 3)
	require.NoError(t, err)
	var ids []int64
	for _, r := range got {
		ids = append(ids, r.ID)
	}
	assert.Equal(t, []int64{9, 7, 5}, ids)
}

func TestLatestEmpty(t *testing.T) {
	s := testStore(t)
	got, err := s.Latest(context.Background(), 100)
	require.NoError(t, err)
	assert.NotNil(t, got, "should be an empty slice so the API returns [] not null")
	assert.Empty(t, got)
}

func mustGet(t *testing.T, s *Store, id int64) *nyaa.Release {
	t.Helper()
	r, err := s.Get(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, r, "release %d not found", id)
	return r
}

func TestIsEmpty(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	empty, err := s.IsEmpty(ctx)
	require.NoError(t, err)
	assert.True(t, empty, "fresh collection")

	_, err = s.Upsert(ctx, nyaa.Release{ID: 1})
	require.NoError(t, err)
	empty, err = s.IsEmpty(ctx)
	require.NoError(t, err)
	assert.False(t, empty, "after storing a release")
}
