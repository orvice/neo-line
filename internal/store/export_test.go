package store

import "go.mongodb.org/mongo-driver/v2/mongo"

// NewStoreForTest wraps an already connected client and database. It exists
// only for the external (store_test) integration tests, which must import
// packages that themselves import store.
func NewStoreForTest(client *mongo.Client, db *mongo.Database) *MongoStore {
	return &MongoStore{client: client, database: db}
}
