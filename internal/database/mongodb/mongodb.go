package mongodb

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// authenticationFailedCode is the MongoDB server error code for failed authentication
	authenticationFailedCode = 18
	// namespaceExistsCode is the MongoDB server error code for creating a collection that already exists
	namespaceExistsCode = 48
	// initCollection is the collection created to make a new database exist, as MongoDB creates databases lazily
	initCollection = "init"
)

// systemDatabases are the databases MongoDB manages itself, they do not count towards the load
var systemDatabases = []string{"admin", "local", "config"}

// MongoDBInterface interface defines the operations that can be performed on a MongoDB client
type MongoDBInterface interface {
	// GetClient returns a connected MongoDB client from the cache or creates a new one
	GetClient(ctx context.Context, mop MongoDBClientOptions) (*mongo.Client, error)
	// Version retrieves the version of the MongoDB server.
	Version(ctx context.Context, mop MongoDBClientOptions) (string, error)
	// Ping checks if the MongoDB server is reachable
	Ping(ctx context.Context, mop MongoDBClientOptions) error
	// Load of the server measured in KB of data and index size of all non system databases.
	// Higher values indicate more data and indexes.
	Load(ctx context.Context, mop MongoDBClientOptions) (int, error)
	// EnsureDatabase makes the database, user and password on the server match info.
	// It creates the database and user if they do not exist, resets the password of an existing user
	// and grants the user read and write permissions on the database.
	// This function is idempotent and can be called multiple times without side effects.
	EnsureDatabase(ctx context.Context, mop MongoDBClientOptions, info MongoDBInfo) error
	// DropDatabase drops the database and the user on the server if they exist.
	// This function is idempotent and can be called multiple times without side effects.
	DropDatabase(ctx context.Context, mop MongoDBClientOptions, username, dbname string) error
}

// MongoDBInfo contains the username, password, and database name of a MongoDB user
type MongoDBInfo struct {
	// Username is the username of the MongoDB user
	Username string
	// Password is the password of the MongoDB user
	Password string
	// Dbname is the name of the MongoDB database
	Dbname string
}

// MongoDBClientOptions contains the options required to connect to a MongoDB server
type MongoDBClientOptions struct {
	Name      string
	Hostname  string
	Port      int
	Username  string
	Password  string
	Mechanism string
	Source    string
	TLS       bool
}

// clientOptions returns the options required to connect to a MongoDB server
func (mco *MongoDBClientOptions) clientOptions() *options.ClientOptions {
	credential := options.Credential{
		AuthSource:    mco.Source,
		Username:      mco.Username,
		Password:      mco.Password,
		AuthMechanism: mco.Mechanism,
	}
	uri := fmt.Sprintf("mongodb://%s:%d", mco.Hostname, mco.Port)
	clientOpts := options.Client().ApplyURI(uri).
		SetAuth(credential)
	if mco.TLS {
		clientOpts.SetTLSConfig(&tls.Config{InsecureSkipVerify: true})
	}
	return clientOpts
}

// MongoDBImpl encapsulates the MongoDB client and operations
type MongoDBImpl struct {
	connectionCache map[MongoDBClientOptions]*mongo.Client
}

// Make sure MongoDBImpl implements MongoDBInterface
var _ MongoDBInterface = (*MongoDBImpl)(nil)

// NewMongoDBImpl creates a new instance of MongoDBImpl with initialized properties
func NewMongoDBImpl() *MongoDBImpl {
	return &MongoDBImpl{
		connectionCache: make(map[MongoDBClientOptions]*mongo.Client),
	}
}

// GetClient returns a connected MongoDB client from the cache or creates a new one
func (mi *MongoDBImpl) GetClient(ctx context.Context, mop MongoDBClientOptions) (*mongo.Client, error) {
	if client, ok := mi.connectionCache[mop]; ok {
		return client, nil
	}

	client, err := mongo.Connect(ctx, mop.clientOptions())
	if err != nil {
		return nil, fmt.Errorf("failed to connect to MongoDB: %w", err)
	}

	mi.connectionCache[mop] = client
	return client, nil
}

// Load returns the load of the MongoDB server measured in KB of data and index size of all non system databases.
func (mi *MongoDBImpl) Load(ctx context.Context, mop MongoDBClientOptions) (int, error) {
	log.FromContext(ctx).Info("Getting database load", "dbType", "mongodb")
	client, err := mi.GetClient(ctx, mop)
	if err != nil {
		return 0, fmt.Errorf("load failed to get MongoDB client: %w", err)
	}
	result, err := client.ListDatabases(ctx, bson.M{"name": bson.M{"$nin": systemDatabases}})
	if err != nil {
		return 0, fmt.Errorf("load failed to list MongoDB databases: %w", err)
	}
	return int(result.TotalSize / 1024), nil
}

// EnsureDatabase makes the database, the user and the user's password in the MongoDB server match info.
// The database and the user are created if they do not exist, the password of an existing user is always reset to
// info.Password and the user is granted read and write permissions on the database.
// This function is idempotent and can be called multiple times without side effects.
func (mi *MongoDBImpl) EnsureDatabase(ctx context.Context, mop MongoDBClientOptions, info MongoDBInfo) error {
	log.FromContext(ctx).Info("Ensuring database", "dbType", "mongodb", "database", info.Dbname, "username", info.Username)
	client, err := mi.GetClient(ctx, mop)
	if err != nil {
		return fmt.Errorf("ensure database failed to get MongoDB client: %w", err)
	}

	// MongoDB creates databases lazily, creating a collection makes the database exist
	if err := client.Database(info.Dbname).CreateCollection(ctx, initCollection); err != nil {
		var commandErr mongo.CommandError
		if !errors.As(err, &commandErr) || !commandErr.HasErrorCode(namespaceExistsCode) {
			return fmt.Errorf("ensure database failed to create database %s: %w", info.Dbname, err)
		}
	}

	roles := []bson.M{{"role": "readWrite", "db": info.Dbname}}
	userExists, err := mi.mongoUserExists(ctx, client, info.Username)
	if err != nil {
		return fmt.Errorf("ensure database failed to check if user exists: %w", err)
	}
	var command bson.D
	if userExists {
		command = bson.D{
			{Key: "updateUser", Value: info.Username},
			{Key: "pwd", Value: info.Password},
			{Key: "roles", Value: roles},
		}
	} else {
		command = bson.D{
			{Key: "createUser", Value: info.Username},
			{Key: "pwd", Value: info.Password},
			{Key: "roles", Value: roles},
		}
	}
	if err := client.Database("admin").RunCommand(ctx, command).Err(); err != nil {
		return fmt.Errorf("ensure database failed to create or update MongoDB user %s: %w", info.Username, err)
	}
	return nil
}

// DropDatabase drops the database and the user in the MongoDB server if they exist.
func (mi *MongoDBImpl) DropDatabase(ctx context.Context, mop MongoDBClientOptions, username, dbname string) error {
	log.FromContext(ctx).Info("Dropping database", "dbType", "mongodb", "database", dbname, "username", username)
	client, err := mi.GetClient(ctx, mop)
	if err != nil {
		return fmt.Errorf("drop database failed to get MongoDB client: %w", err)
	}
	if err := client.Database(dbname).Drop(ctx); err != nil {
		return fmt.Errorf("drop database failed to drop database %s: %w", dbname, err)
	}
	userExists, err := mi.mongoUserExists(ctx, client, username)
	if err != nil {
		return fmt.Errorf("drop database failed to check if user exists: %w", err)
	}
	if userExists {
		command := bson.D{{Key: "dropUser", Value: username}}
		if err := client.Database("admin").RunCommand(ctx, command).Err(); err != nil {
			return fmt.Errorf("drop database failed to drop MongoDB user %s: %w", username, err)
		}
	}
	return nil
}

// Version retrieves the version of the MongoDB server.
func (mi *MongoDBImpl) Version(ctx context.Context, mop MongoDBClientOptions) (string, error) {
	log.FromContext(ctx).Info("Retrieve MongoDB version")
	client, err := mi.GetClient(ctx, mop)
	if err != nil {
		return "", fmt.Errorf("failed to get version: %w", err)
	}
	var result bson.M
	if err := client.Database("admin").RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&result); err != nil {
		return "", fmt.Errorf("failed to execute buildInfo command: %w", err)
	}

	version, ok := result["version"].(string)
	if !ok {
		return "", fmt.Errorf("version not found in buildInfo response")
	}
	return version, nil
}

// Ping checks if the MongoDB server is reachable
func (mi *MongoDBImpl) Ping(ctx context.Context, mop MongoDBClientOptions) error {
	log.FromContext(ctx).Info("Ping MongoDB server")
	client, err := mi.GetClient(ctx, mop)
	if err != nil {
		return fmt.Errorf("failed to ping MongoDB server: %w", err)
	}
	if err := client.Ping(ctx, nil); err != nil {
		var commandErr mongo.CommandError
		if errors.As(err, &commandErr) && commandErr.HasErrorCode(authenticationFailedCode) {
			return fmt.Errorf("failed to ping MongoDB server due to invalid credentials: %w", err)
		}
		return fmt.Errorf("failed to ping MongoDB server: %w", err)
	}
	return nil
}

// mongoUserExists checks if a user exists in the MongoDB admin database
// This function is idempotent.
func (mi *MongoDBImpl) mongoUserExists(
	ctx context.Context,
	client *mongo.Client,
	username string,
) (bool, error) {
	log.FromContext(ctx).Info("Check if user exists", "user", username)
	adminDB := client.Database("admin")
	command := bson.D{{Key: "usersInfo", Value: bson.M{"user": username, "db": "admin"}}}

	var result bson.M
	err := adminDB.RunCommand(ctx, command).Decode(&result)
	if err != nil {
		return false, fmt.Errorf("failed to run usersInfo command: %w", err)
	}

	users, ok := result["users"].(primitive.A)
	// Make sure this assertion matches the actual data structure	fmt.Printf("Users: %+v\n", users)
	if !ok || len(users) == 0 {
		return false, nil
	}

	return true, nil
}
