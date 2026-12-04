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

	"goneko/internal/nyaa"
)

type Store struct {
	client   *mongo.Client
	releases *mongo.Collection
	log      zerolog.Logger
}

func Connect(ctx context.Context, uri string, log zerolog.Logger) (*Store, error) {
	cs, err := connstring.ParseAndValidate(uri)
	if err != nil {
		return nil, fmt.Errorf("parse MONGO_CONNECT: %w", err)
	}
	dbName := cs.Database
	if dbName == "" {
		dbName = "neko"
	}

	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx, nil); err != nil {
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
func (s *Store) Ping(ctx context.Context) error { return s.client.Ping(ctx, nil) }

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
	res, err := s.releases.UpdateOne(ctx, bson.M{"id": r.ID}, update, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return false, err
	}
	return res.UpsertedCount > 0, nil
}

// IsEmpty reports whether no releases are stored at all, e.g. on the very
// first run or after the database lost its data.
func (s *Store) IsEmpty(ctx context.Context) (bool, error) {
	err := s.releases.FindOne(ctx, bson.M{}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return true, nil
	}
	return false, err
}

func (s *Store) Get(ctx context.Context, id int64) (*nyaa.Release, error) {
	var r nyaa.Release
	err := s.releases.FindOne(ctx, bson.M{"id": id}).Decode(&r)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Latest returns the newest n releases. nyaa ids only ever increase, so
// sorting by id (which has a unique index) gives newest-first.
func (s *Store) Latest(ctx context.Context, n int64) ([]nyaa.Release, error) {
	opts := options.Find().SetSort(bson.D{{Key: "id", Value: -1}}).SetLimit(n).SetProjection(bson.M{"_id": 0})
	cur, err := s.releases.Find(ctx, bson.M{}, opts)
	if err != nil {
		return nil, err
	}
	out := []nyaa.Release{}
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}
