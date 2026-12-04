// Package store persists releases in MongoDB.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"

	"goneko/internal/metrics"
	"goneko/internal/nyaa"
)

type Store struct {
	client   *mongo.Client
	releases *mongo.Collection
	log      zerolog.Logger
}

// opTimeout bounds every operation, server selection included, so a dead
// Mongo fails fast instead of holding up the scrape loop (the driver would
// otherwise wait 30s to select a server, per call). timeoutMS in
// MONGO_CONNECT overrides it.
const opTimeout = 10 * time.Second

func Connect(ctx context.Context, uri string, log zerolog.Logger) (*Store, error) {
	cs, err := connstring.ParseAndValidate(uri)
	if err != nil {
		return nil, fmt.Errorf("parse MONGO_CONNECT: %w", err)
	}
	dbName := cs.Database
	if dbName == "" {
		dbName = "neko"
	}

	client, err := mongo.Connect(options.Client().SetTimeout(opTimeout).ApplyURI(uri))
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx, nil); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, fmt.Errorf("ping mongo: %w", err)
	}

	// Same collection name mongoose used for the "Release" model.
	s := &Store{client: client, releases: client.Database(dbName).Collection("releases"), log: log}
	s.ensureIndexes(ctx)
	log.Info().Str("db", dbName).Msg("connected to mongo")
	return s, nil
}

func (s *Store) ensureIndexes(ctx context.Context) {
	_, err := s.releases.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "id", Value: 1}}, Options: options.Index().SetUnique(true)},
	})
	if err != nil {
		// Not fatal: an existing DB may already have conflicting indexes.
		s.log.Warn().Err(err).Msg("failed to create indexes")
	}
}

func (s *Store) Close(ctx context.Context) error { return s.client.Disconnect(ctx) }

// Ping checks that Mongo is reachable (for the health check).
func (s *Store) Ping(ctx context.Context) error {
	start := time.Now()
	err := s.client.Ping(ctx, nil)
	observe("ping", start, err)
	return err
}

// Count estimates how many releases are stored (from collection metadata,
// so it's cheap).
func (s *Store) Count(ctx context.Context) (int64, error) {
	start := time.Now()
	n, err := s.releases.EstimatedDocumentCount(ctx)
	observe("count", start, err)
	return n, err
}

// observe records an operation's latency, and its failure if it failed.
func observe(op string, start time.Time, err error) {
	metrics.MongoDuration.WithLabelValues(op).Observe(time.Since(start).Seconds())
	if err != nil {
		metrics.MongoErrors.WithLabelValues(op).Inc()
	}
}

// Upsert inserts or updates a release and reports whether it was new.
func (s *Store) Upsert(ctx context.Context, r nyaa.Release) (bool, error) {
	now := time.Now().UTC()
	update := bson.M{
		"$set": bson.M{
			"title": r.Title, "category": r.Category, "infoHash": r.InfoHash,
			"magnet": r.Magnet, "downloads": r.Downloads, "leechers": r.Leechers,
			"seeders": r.Seeders, "size": r.Size, "pubDate": r.PubDate,
			"remake": r.Remake, "trusted": r.Trusted, "batch": r.Batch,
			"updatedAt": now,
		},
		"$setOnInsert": bson.M{"createdAt": now},
	}
	start := time.Now()
	res, err := s.releases.UpdateOne(ctx, bson.M{"id": r.ID}, update, options.UpdateOne().SetUpsert(true))
	observe("upsert", start, err)
	if err != nil {
		return false, err
	}
	return res.UpsertedCount > 0, nil
}

// IsEmpty reports whether no releases are stored at all, e.g. on the very
// first run or after the database lost its data.
func (s *Store) IsEmpty(ctx context.Context) (bool, error) {
	start := time.Now()
	err := s.releases.FindOne(ctx, bson.M{}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		observe("is_empty", start, nil)
		return true, nil
	}
	observe("is_empty", start, err)
	return false, err
}
