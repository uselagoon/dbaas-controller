package mongodb

import (
	"context"

	"go.mongodb.org/mongo-driver/mongo"
)

// MongoDBMock is a mock implementation of the MongoDB interface
type MongoDBMock struct{}

// Make sure MongoDBMock implements MongoDBInterface
var _ MongoDBInterface = (*MongoDBMock)(nil)

// GetClient returns a connected MongoDB client from the cache or creates a new one
func (m *MongoDBMock) GetClient(ctx context.Context, mop MongoDBClientOptions) (*mongo.Client, error) {
	return nil, nil
}

// EnsureDatabase is a no-op in the mock
func (m *MongoDBMock) EnsureDatabase(ctx context.Context, mop MongoDBClientOptions, info MongoDBInfo) error {
	return nil
}

// DropDatabase is a no-op in the mock
func (m *MongoDBMock) DropDatabase(ctx context.Context, mop MongoDBClientOptions, username, dbname string) error {
	return nil
}

// Load returns a fixed load in the mock
func (m *MongoDBMock) Load(ctx context.Context, mop MongoDBClientOptions) (int, error) {
	return 10, nil
}

// Version returns the version of the MongoDB server
func (m *MongoDBMock) Version(ctx context.Context, mop MongoDBClientOptions) (string, error) {
	return "4.4.0", nil
}

// Ping checks if the MongoDB server is reachable
func (m *MongoDBMock) Ping(ctx context.Context, mop MongoDBClientOptions) error {
	return nil
}
