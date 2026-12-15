package database

import (
	"context"
	"database/sql"
)

// Make sure RelationalDatabaseMock implements RelationalDatabaseInterface
var _ RelationalDatabaseInterface = (*RelationalDatabaseMock)(nil)

// RelationalDatabaseMock is a mock implementation of the RelationalDatabase database
type RelationalDatabaseMock struct{}

// Ping pings the relational database
func (mi *RelationalDatabaseMock) Ping(ctx context.Context, dsn string, kind string) error {
	return nil
}

// Version returns the version of the RelationalDatabase database
func (mi *RelationalDatabaseMock) Version(ctx context.Context, dsn string, kind string) (string, error) {
	return "5.7.34", nil
}

// EnsureDatabase is a no-op in the mock
func (mi *RelationalDatabaseMock) EnsureDatabase(
	ctx context.Context, dsn, kind, providerUsername string, info RelationalDatabaseInfo) error {
	return nil
}

// DropDatabase is a no-op in the mock
func (mi *RelationalDatabaseMock) DropDatabase(ctx context.Context, dsn, kind, username, dbname string) error {
	return nil
}

func (mi *RelationalDatabaseMock) Load(ctx context.Context, dsn string, kind string) (int, error) {
	return 10, nil
}

func (mi *RelationalDatabaseMock) GetConnection(ctx context.Context, dsn string, kind string) (*sql.DB, error) {
	return nil, nil
}
