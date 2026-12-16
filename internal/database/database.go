package database

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	md "github.com/go-sql-driver/mysql"
	"github.com/lib/pq"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// maxUsernameLength MySQL and PostgreSQL username must use valid characters and be at most 16 characters long
	maxUsernameLength = 16
	// maxPasswordLength MySQL and PostgreSQL password must use valid characters and be at most 24 characters long
	maxPasswordLength = 24
	// maxDatabaseNameLength MySQL and PostgreSQL database name must use valid characters and be at most 63 characters long
	maxDatabaseNameLength = 63
	// mysql is the type for MySQL
	mysql = "mysql"
	// postgres is the type for PostgreSQL
	postgres = "postgres"
)

// RelationalDatabaseInfo contains the username, password, and database name of a relational database
type RelationalDatabaseInfo struct {
	// Username is the username for the database
	Username string
	// Password is the password for the database
	Password string
	// Dbname is the database name
	Dbname string
}

// RelationalDatabaseInterface is the interface for a relational database
// Note that the implementation of this interface should be idempotent.
type RelationalDatabaseInterface interface {
	// GetConnection returns a connection to the relational database
	GetConnection(ctx context.Context, dsn string, dbType string) (*sql.DB, error)

	// Ping pings the relational database
	Ping(ctx context.Context, dsn string, dbType string) error

	// Version returns the version of the relational database
	Version(ctx context.Context, dsn string, dbType string) (string, error)

	// Load of the database measured in KB of data and index size.
	// Higher values indicate more data and indexes.
	Load(ctx context.Context, dsn string, dbType string) (int, error)

	// EnsureDatabase makes the database, user and password on the server match info.
	// It creates the database and user if they do not exist, resets the password of an existing user
	// and grants the user permissions on the database.
	// This function is idempotent and can be called multiple times without side effects.
	EnsureDatabase(ctx context.Context, dsn, dbType, providerUsername string, info RelationalDatabaseInfo) error

	// DropDatabase drops the database and the user on the server if they exist.
	// This function is idempotent and can be called multiple times without side effects.
	DropDatabase(ctx context.Context, dsn, dbType, username, dbname string) error
}

// RelationalDatabaseImpl is the implementation of the RelationalDatabaseInterface
type RelationalDatabaseImpl struct {
	connectionCache map[string]*sql.DB
}

// Make sure RelationalDatabaseBasicImpl implements RelationalDatabaseBasicInterface
var _ RelationalDatabaseInterface = (*RelationalDatabaseImpl)(nil)

// NewRelationalDatabaseBasicImpl creates a new RelationalDatabaseBasicImpl
func New() *RelationalDatabaseImpl {
	return &RelationalDatabaseImpl{
		connectionCache: make(map[string]*sql.DB),
	}
}

// GetConnection returns a connection to the MySQL or PostgreSQL database
func (ri *RelationalDatabaseImpl) GetConnection(ctx context.Context, dsn string, dbType string) (*sql.DB, error) {
	if db, ok := ri.connectionCache[dsn]; ok {
		return db, nil
	}

	log.FromContext(ctx).Info("Opening new database connection", "dbType", dbType)
	db, err := sql.Open(dbType, dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open %s database: %w", dbType, err)
	}

	ri.connectionCache[dsn] = db
	return db, nil
}

// Ping pings the relational database
func (ri *RelationalDatabaseImpl) Ping(ctx context.Context, dsn string, dbType string) error {
	log.FromContext(ctx).Info("Pinging database", "dbType", dbType)
	db, err := ri.GetConnection(ctx, dsn, dbType)
	if err != nil {
		return fmt.Errorf("ping failed to open %s database: %w", dbType, err)
	}

	if err := db.PingContext(ctx); err != nil {
		switch dbType {
		case mysql:
			var driverErr *md.MySQLError
			if errors.As(err, &driverErr) {
				switch driverErr.Number {
				case 1044, 1045:
					return fmt.Errorf("failed to ping %s database due to invalid credentials: %w", dbType, err)
				case 1049:
					return fmt.Errorf("failed to ping %s database due to database does not exist: %w", dbType, err)
				default:
					return fmt.Errorf("failed to ping %s database: %w", dbType, err)
				}
			}
		case postgres:
			var driverErr *pq.Error
			if errors.As(err, &driverErr) {
				switch driverErr.Code {
				case "28P01":
					return fmt.Errorf("failed to ping %s database due to invalid credentials: %w", dbType, err)
				case "3D000":
					return fmt.Errorf("failed to ping %s database due to database does not exist: %w", dbType, err)
				default:
					return fmt.Errorf("failed to ping %s database: %w", dbType, err)
				}
			}
		}
		return fmt.Errorf("failed to ping %s database: %w", dbType, err)
	}

	return nil
}

// Version returns the version of the MySQL or PostgreSQL database
func (ri *RelationalDatabaseImpl) Version(ctx context.Context, dsn string, dbType string) (string, error) {
	log.FromContext(ctx).Info("Getting database version", "dbType", dbType)
	db, err := ri.GetConnection(ctx, dsn, dbType)
	if err != nil {
		return "", fmt.Errorf("version failed to open %s database: %w", dbType, err)
	}

	var version string
	err = db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version)
	if err != nil {
		return "", fmt.Errorf("version failed to get %s database version: %w", dbType, err)
	}

	return version, nil
}

// Load returns the load of the MySQL or PostgreSQL database measured in KB of data and index size.
// Note it doesn't include CPU or memory usage which could be obtained from other sources.
func (ri *RelationalDatabaseImpl) Load(ctx context.Context, dsn string, dbType string) (int, error) {
	log.FromContext(ctx).Info("Getting database load", "dbType", dbType)
	db, err := ri.GetConnection(ctx, dsn, dbType)
	if err != nil {
		return 0, fmt.Errorf("load failed to open %s database: %w", dbType, err)
	}

	var totalLoad float64
	switch dbType {
	case mysql:
		err = db.QueryRowContext(ctx, `SELECT COALESCE(SUM(data_length + index_length), 0)
FROM information_schema.tables
WHERE table_schema NOT IN ('information_schema','mysql','sys','performance_schema')`).Scan(&totalLoad)
		if err != nil {
			return 0, fmt.Errorf("load failed to get %s database load: %w", dbType, err)
		}
	case postgres:
		err = db.QueryRowContext(ctx, "SELECT pg_database_size(current_database())").Scan(&totalLoad)
		if err != nil {
			return 0, fmt.Errorf("load failed to get %s database load: %w", dbType, err)
		}
	default:
		return 0, fmt.Errorf("load failed to get %s database load: unsupported dbType", dbType)
	}
	// convert bytes to KB
	return int(totalLoad / 1024), nil
}

// EnsureDatabase makes the database, the user and the user's password in the MySQL or PostgreSQL server match info.
// The database and the user are created if they do not exist, the password of an existing user is always reset to
// info.Password and the user is granted permissions on the database.
// This function is idempotent and can be called multiple times without side effects.
func (ri *RelationalDatabaseImpl) EnsureDatabase(
	ctx context.Context,
	dsn, dbType, providerUsername string,
	info RelationalDatabaseInfo,
) error {
	log.FromContext(ctx).Info("Ensuring database", "dbType", dbType, "database", info.Dbname, "username", info.Username)
	db, err := ri.GetConnection(ctx, dsn, dbType)
	if err != nil {
		return fmt.Errorf("ensure database failed to open %s database: %w", dbType, err)
	}

	switch dbType {
	case mysql:
		_, err = db.ExecContext(ctx, fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s`", info.Dbname))
		if err != nil {
			return fmt.Errorf(
				"ensure %s database error in creating the database `%s`: %w", dbType, info.Dbname, err)
		}
		_, err = db.ExecContext(
			ctx, fmt.Sprintf("CREATE USER IF NOT EXISTS '%s'@'%%' IDENTIFIED BY '%s'", info.Username, info.Password))
		if err != nil {
			return fmt.Errorf("ensure %s database error creating user `%s`: %w", dbType, info.Username, err)
		}
		_, err = db.ExecContext(
			ctx, fmt.Sprintf("ALTER USER '%s'@'%%' IDENTIFIED BY '%s'", info.Username, info.Password))
		if err != nil {
			return fmt.Errorf("ensure %s database error setting password for user `%s`: %w", dbType, info.Username, err)
		}
		_, err = db.ExecContext(ctx, fmt.Sprintf(
			"GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, REFERENCES, "+
				"INDEX, ALTER, CREATE TEMPORARY TABLES, LOCK TABLES, "+
				"EXECUTE, CREATE VIEW, SHOW VIEW, CREATE ROUTINE, ALTER ROUTINE, EVENT, TRIGGER ON `%s`.* TO '%s'@'%%'",
			info.Dbname, info.Username))
		if err != nil {
			return fmt.Errorf(
				"ensure %s database error granting privileges to user `%s` on database `%s`: %w",
				dbType, info.Username, info.Dbname, err)
		}
		_, err = db.ExecContext(ctx, "FLUSH PRIVILEGES")
		if err != nil {
			return fmt.Errorf("ensure %s database error flushing privileges: %w", dbType, err)
		}
	case postgres:
		var userExists int
		if err := db.QueryRowContext(
			ctx, "SELECT 1 FROM pg_roles WHERE rolname = $1", info.Username,
		).Scan(&userExists); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf(
				"ensure %s database error in check if user exists in database `%s`: %w", dbType, info.Dbname, err)
		}

		if userExists == 0 {
			if _, err := db.ExecContext(
				ctx, fmt.Sprintf("CREATE USER \"%s\" WITH ENCRYPTED PASSWORD '%s'", info.Username, info.Password),
			); err != nil {
				return fmt.Errorf(
					"ensure %s database error in create user in database `%s`: %w", dbType, info.Dbname, err)
			}
		} else {
			if _, err := db.ExecContext(
				ctx, fmt.Sprintf("ALTER USER \"%s\" WITH ENCRYPTED PASSWORD '%s'", info.Username, info.Password),
			); err != nil {
				return fmt.Errorf(
					"ensure %s database error in setting password for user `%s`: %w", dbType, info.Username, err)
			}
		}

		// Give the provider user access to the user
		if _, err := db.ExecContext(
			ctx, fmt.Sprintf("GRANT \"%s\" TO \"%s\";", info.Username, providerUsername),
		); err != nil {
			return fmt.Errorf(
				"ensure %s database error in grant user access to `%s`: %w", dbType, info.Username, err)
		}

		if _, err := db.ExecContext(
			ctx, fmt.Sprintf("CREATE DATABASE \"%s\" OWNER \"%s\"", info.Dbname, info.Username),
		); err != nil {
			if pqErr, ok := err.(*pq.Error); !ok || ok && pqErr.Code != "42P04" {
				// either the error is not a pq.Error or it is a pq.Error but not a duplicate_database error
				// 42P04 is the error code for duplicate_database
				return fmt.Errorf(
					"ensure %s database error in creating the database `%s`: %w", dbType, info.Dbname, err)
			}
		}
	default:
		return fmt.Errorf("ensure database failed to ensure %s database: unsupported dbType", dbType)
	}

	return nil
}

// DropDatabase drops the database and the user in the MySQL or PostgreSQL server if they exist.
func (ri *RelationalDatabaseImpl) DropDatabase(ctx context.Context, dsn, dbType, username, dbname string) error {
	log.FromContext(ctx).Info("Dropping database", "dbType", dbType, "database", dbname, "username", username)
	db, err := ri.GetConnection(ctx, dsn, dbType)
	if err != nil {
		return fmt.Errorf("drop database failed to open %s database: %w", dbType, err)
	}

	switch dbType {
	case mysql:
		_, err = db.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", dbname))
		if err != nil {
			return fmt.Errorf("drop database failed to drop %s database: %w", dbType, err)
		}
		_, err = db.ExecContext(ctx, fmt.Sprintf("DROP USER IF EXISTS '%s'@'%%'", username))
		if err != nil {
			return fmt.Errorf("drop database failed to drop user: %w", err)
		}
		_, err = db.ExecContext(ctx, "FLUSH PRIVILEGES")
		if err != nil {
			return fmt.Errorf("drop database failed to flush privileges: %w", err)
		}
	case postgres:
		// Disconnect all users from the database
		_, err = db.ExecContext(
			ctx,
			"SELECT pg_terminate_backend(pg_stat_activity.pid) FROM pg_stat_activity WHERE pg_stat_activity.datname = $1 AND pid <> pg_backend_pid()", // nolint: lll
			dbname,
		)
		if err != nil {
			return fmt.Errorf("drop database failed to disconnect users from %s database: %w", dbType, err)
		}
		_, err = db.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS \"%s\"", dbname))
		if err != nil {
			return fmt.Errorf("drop database failed to drop %s database: %w", dbType, err)
		}
		_, err = db.ExecContext(ctx, fmt.Sprintf("DROP USER IF EXISTS \"%s\"", username))
		if err != nil {
			return fmt.Errorf("drop database failed to drop user: %w", err)
		}
	default:
		return fmt.Errorf("drop database failed to drop %s database: unsupported dbType", dbType)
	}
	return nil
}

// GeneratePassword generates a random password that is valid for MySQL and PostgreSQL
func GeneratePassword() (string, error) {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	result := make([]byte, maxPasswordLength)
	limit := big.NewInt(int64(len(chars)))
	for i := range result {
		idx, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", fmt.Errorf("failed to generate password: %w", err)
		}
		result[i] = chars[idx.Int64()]
	}
	return string(result), nil
}

func hashValue(namespace, name string) string {
	sum := sha256.Sum256([]byte(namespace + "/" + name))
	hash := hex.EncodeToString(sum[:])
	return hash
}

// DeriveNames deterministically derives the username and the database name for a database request.
// The same name and namespace always result in the same username and database name, which makes it possible
// to recover from a lost credentials secret by only resetting the password.
func DeriveNames(namespace, name string) (username, dbname string) {
	hash := hashValue(namespace, name)

	username = deriveUsername(namespace, name, hash)

	prefix := namespace
	if len(prefix) > 50 {
		prefix = prefix[:50]
	}
	suffixLength := maxDatabaseNameLength - len(prefix) - 1
	if suffixLength > len(hash) {
		suffixLength = len(hash)
	}
	dbname = fmt.Sprintf("%s_%s", prefix, hash[:suffixLength])
	return username, dbname
}

// deriveUsername builds a username that contains as much of the namespace and name as fits in the
// maximum username length, followed by a short hash to keep it unique.
func deriveUsername(namespace, name, hash string) string {
	const hashLength = 7
	combined := sanitizeIdentifier(namespace) + "_" + sanitizeIdentifier(name)
	if limit := maxUsernameLength - hashLength - 1; len(combined) > limit {
		combined = combined[:limit]
	}
	username := combined + "_" + hash[:hashLength]
	if username[0] >= '0' && username[0] <= '9' {
		username = "u" + username[1:]
	}
	return username
}

func sanitizeIdentifier(value string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(value) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}
