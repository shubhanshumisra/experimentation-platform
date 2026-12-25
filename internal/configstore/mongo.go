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
	m := &Mongo{client: client, coll: client.Database(db).Collection(Collection)}
	if err := m.ensureIndexes(ctx); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, err
	}
	return m, nil
}

// ensureIndexes: history lookups by experiment, and a unique idempotency key
// so two concurrent copies of one admin request cannot both be saved.
func (m *Mongo) ensureIndexes(ctx context.Context) error {
	_, err := m.coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "change.experiment", Value: 1}, {Key: "_id", Value: 1}}},
		{
			Keys: bson.D{{Key: "change.idempotencyKey", Value: 1}},
			Options: options.Index().SetUnique(true).
				SetPartialFilterExpression(bson.D{{Key: "change.idempotencyKey", Value: bson.D{{Key: "$type", Value: "string"}}}}),
		},
	})
	if err != nil {
		return fmt.Errorf("configstore: create indexes: %w", err)
	}
	return nil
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

// toBSON converts a value through its JSON form, so stored documents use the
// same field names as the API.
func toBSON(v any) (bson.D, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var d bson.D
	err = bson.UnmarshalExtJSON(b, false, &d)
	return d, err
}

func fromBSON(raw bson.Raw, v any) error {
	b, err := bson.MarshalExtJSON(raw, false, false)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// SaveChange implements assign.ChangeStore: it inserts cfg as version
// cfg.Version together with the change that produced it. A duplicate key,
// on _id (another writer took the version) or on the idempotency key (a
// concurrent copy of the same request), is reported as ErrVersionConflict.
func (m *Mongo) SaveChange(ctx context.Context, cfg *assign.Config, ch assign.Change) (*assign.Config, error) {
	if cfg.Version <= 0 {
		return nil, errors.New("configstore: SaveChange needs an explicit version")
	}
	ch.Version = cfg.Version
	body, err := toBSON(cfg)
	if err != nil {
		return nil, err
	}
	change, err := toBSON(&ch)
	if err != nil {
		return nil, err
	}
	if ch.IdempotencyKey == "" {
		change = removeKey(change, "idempotencyKey") // keep it out of the unique index
	}
	_, err = m.coll.InsertOne(ctx, bson.D{
		{Key: "_id", Value: cfg.Version},
		{Key: "config", Value: body},
		{Key: "change", Value: change},
		{Key: "createdAt", Value: time.Now().UTC()},
	})
	if mongo.IsDuplicateKeyError(err) {
		return nil, assign.ErrVersionConflict
	}
	if err != nil {
		return nil, err
	}
	return cfg.Clone(), nil
}

func removeKey(d bson.D, k string) bson.D {
	out := d[:0]
	for _, e := range d {
		if e.Key != k {
			out = append(out, e)
		}
	}
	return out
}

// History implements assign.ChangeStore.
func (m *Mongo) History(ctx context.Context, experiment string) ([]assign.Change, error) {
	cur, err := m.coll.Find(ctx, bson.D{{Key: "change.experiment", Value: experiment}},
		options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(bson.D{{Key: "change", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []assign.Change
	for cur.Next(ctx) {
		var doc struct {
			Change bson.Raw `bson:"change"`
		}
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		var ch assign.Change
		if err := fromBSON(doc.Change, &ch); err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, cur.Err()
}

// FindChange implements assign.ChangeStore.
func (m *Mongo) FindChange(ctx context.Context, key string) (*assign.Change, error) {
	var doc struct {
		Change bson.Raw `bson:"change"`
	}
	err := m.coll.FindOne(ctx, bson.D{{Key: "change.idempotencyKey", Value: key}},
		options.FindOne().SetProjection(bson.D{{Key: "change", Value: 1}})).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ch assign.Change
	if err := fromBSON(doc.Change, &ch); err != nil {
		return nil, err
	}
	return &ch, nil
}
