// Package configstore holds shared config stores: the one place every server
// instance reads the assignment config from, so all of them converge on the
// same version.
package configstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
)

// Collection is where config versions live.
const Collection = "experiment_configs"

// saveAttempts bounds the retries when concurrent publishers race for the
// same auto-assigned version.
const saveAttempts = 5

// Mongo is an append-only, versioned config store in MongoDB. Every published
// config is one document whose _id is its version:
//
//	{ _id: 7, config: { version: 7, holdout: {...}, layers: [...], experiments: [...] }, createdAt: ... }
//
// Using the version as _id makes writes safe without transactions: two
// publishers that both try to insert version 8 cannot both succeed (the
// second gets a duplicate-key error and retries as 9), and the history doubles
// as an audit log and a rollback source. The latest config is simply the
// document with the highest _id, found through the built-in _id index.
//
// Mongo implements assign.Source, assign.VersionSource and assign.Store.
type Mongo struct {
	client *mongo.Client
	coll   *mongo.Collection
}

// OpenMongo connects and pings. db is the database name.
func OpenMongo(ctx context.Context, uri, db string) (*Mongo, error) {
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		return nil, err
	}
	if err := client.Ping(ctx, nil); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, fmt.Errorf("configstore: ping mongo: %w", err)
	}
	return &Mongo{client: client, coll: client.Database(db).Collection(Collection)}, nil
}

// Close disconnects.
func (m *Mongo) Close(ctx context.Context) error { return m.client.Disconnect(ctx) }

var newestFirst = bson.D{{Key: "_id", Value: -1}}

// LatestVersion returns the highest stored version (0 when empty). It reads
// only the _id from the index, which is what makes a short poll cheap.
func (m *Mongo) LatestVersion(ctx context.Context) (int64, error) {
	var doc struct {
		ID int64 `bson:"_id"`
	}
	opts := options.FindOne().SetSort(newestFirst).SetProjection(bson.D{{Key: "_id", Value: 1}})
	err := m.coll.FindOne(ctx, bson.D{}, opts).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return doc.ID, nil
}

// Fetch returns the latest config.
func (m *Mongo) Fetch(ctx context.Context) (*assign.Config, error) {
	var doc struct {
		ID     int64    `bson:"_id"`
		Config bson.Raw `bson:"config"`
	}
	err := m.coll.FindOne(ctx, bson.D{}, options.FindOne().SetSort(newestFirst)).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, errors.New("configstore: no config stored")
	}
	if err != nil {
		return nil, err
	}
	// The config is stored with its JSON field names; go back through JSON
	// so the wire format and the stored format are one and the same.
	b, err := bson.MarshalExtJSON(doc.Config, false, false)
	if err != nil {
		return nil, err
	}
	cfg, err := assign.Unmarshal(b)
	if err != nil {
		return nil, err
	}
	cfg.Version = doc.ID
	return cfg, nil
}

// Save inserts cfg as a new version. Version 0 means "latest + 1"; an
// explicit version must be newer than the latest, else ErrVersionConflict.
func (m *Mongo) Save(ctx context.Context, cfg *assign.Config) (*assign.Config, error) {
	for attempt := 0; attempt < saveAttempts; attempt++ {
		cur, err := m.LatestVersion(ctx)
		if err != nil {
			return nil, err
		}
		cp := *cfg
		switch {
		case cfg.Version == 0:
			cp.Version = cur + 1
		case cfg.Version <= cur:
			return nil, assign.ErrVersionConflict
		}
		b, err := json.Marshal(&cp)
		if err != nil {
			return nil, err
		}
		var body bson.D
		if err := bson.UnmarshalExtJSON(b, false, &body); err != nil {
			return nil, err
		}
		_, err = m.coll.InsertOne(ctx, bson.D{
			{Key: "_id", Value: cp.Version},
			{Key: "config", Value: body},
			{Key: "createdAt", Value: time.Now().UTC()},
		})
		if err == nil {
			return &cp, nil
		}
		if !mongo.IsDuplicateKeyError(err) {
			return nil, err
		}
		if cfg.Version != 0 {
			return nil, assign.ErrVersionConflict
		}
		// Another publisher took this version; read the new latest and retry.
	}
	return nil, assign.ErrVersionConflict
}

// Seed stores cfg only if the collection is empty, so the first instance to
// start writes the initial config and every later one reads it. It reports
// whether this call stored it.
func (m *Mongo) Seed(ctx context.Context, cfg *assign.Config) (bool, error) {
	cur, err := m.LatestVersion(ctx)
	if err != nil || cur > 0 {
		return false, err
	}
	cp := *cfg
	cp.Version = 1 // explicit, so a racing instance gets a conflict, not version 2
	if _, err := m.Save(ctx, &cp); err != nil {
		if errors.Is(err, assign.ErrVersionConflict) {
			return false, nil // another instance seeded first
		}
		return false, err
	}
	return true, nil
}
