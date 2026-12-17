package controller

import (
	"context"
	"errors"
	"fmt"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	crdv1alpha1 "github.com/uselagoon/dbaas-controller/api/v1alpha1"
	"github.com/uselagoon/dbaas-controller/internal/database"
	"github.com/uselagoon/dbaas-controller/internal/database/mongodb"
)

// mongoDBResolved holds the resolved provider, connection and client options for a MongoDB operation
type mongoDBResolved struct {
	provider   *crdv1alpha1.MongoDBProvider
	connection *crdv1alpha1.MongoDBConnection
	options    mongodb.MongoDBClientOptions
}

// mongoDBPassword reads the password of a MongoDB connection from its secret
func (r *DatabaseRequestReconciler) mongoDBPassword(
	ctx context.Context, connection *crdv1alpha1.MongoDBConnection) (string, error) {
	secret := &v1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      connection.PasswordSecretRef.Name,
		Namespace: connection.PasswordSecretRef.Namespace,
	}, secret); err != nil {
		return "", fmt.Errorf("failed to get connection password from secret: %w", err)
	}
	password := string(secret.Data["password"])
	if password == "" {
		return "", errors.New("connection password is empty")
	}
	return password, nil
}

// resolveMongoDBProvider finds the provider connection to use for a MongoDB operation.
// For create it selects the enabled connection with the lowest load among the providers with a matching selector,
// for every other operation it uses the reference which is already set on the database request.
func (r *DatabaseRequestReconciler) resolveMongoDBProvider(
	ctx context.Context,
	operation string,
	databaseRequest *crdv1alpha1.DatabaseRequest,
) (*mongoDBResolved, error) {
	provider := &crdv1alpha1.MongoDBProvider{}
	connectionName := ""
	if operation == create {
		var err error
		provider, connectionName, err = r.findMongoDBProvider(ctx, databaseRequest)
		if err != nil {
			return nil, fmt.Errorf("mongodb db operation %s failed to find database provider: %w", operation, err)
		}
	} else {
		if databaseRequest.Spec.DatabaseConnectionReference == nil {
			return nil, fmt.Errorf("mongodb db operation %s failed due to missing database connection reference", operation)
		}
		if err := r.Get(ctx, client.ObjectKey{
			Name: databaseRequest.Spec.DatabaseConnectionReference.DatabaseObjectReference.Name,
		}, provider); err != nil {
			return nil, fmt.Errorf("mongodb db operation %s failed to get database provider: %w", operation, err)
		}
		connectionName = databaseRequest.Spec.DatabaseConnectionReference.Name
	}
	log.FromContext(ctx).Info("Found mongodb provider", "provider", provider.Name, "connection", connectionName)

	var connection *crdv1alpha1.MongoDBConnection
	for _, candidate := range provider.Spec.Connections {
		if candidate.Name == connectionName {
			conn := candidate
			connection = &conn
		}
	}
	if connection == nil {
		return nil, fmt.Errorf("mongodb db operation %s failed to find database connection", operation)
	}
	password, err := r.mongoDBPassword(ctx, connection)
	if err != nil {
		return nil, fmt.Errorf("mongodb db operation %s failed: %w", operation, err)
	}
	return &mongoDBResolved{
		provider:   provider,
		connection: connection,
		options: mongodb.MongoDBClientOptions{
			Name:      connection.Name,
			Hostname:  connection.Hostname,
			Port:      connection.Port,
			Username:  connection.Username,
			Password:  password,
			Mechanism: connection.Auth.Mechanism,
			Source:    connection.Auth.Source,
			TLS:       connection.Auth.TLS,
		},
	}, nil
}

// fillMongoDB sets the credentials and the connection details from a MongoDB user
func (m *dbInfo) fillMongoDB(creds database.RelationalDatabaseInfo, connection *crdv1alpha1.MongoDBConnection) {
	m.userName = creds.Username
	m.password = creds.Password
	m.database = creds.Dbname
	m.hostName = connection.Hostname
	m.port = connection.Port
	m.replicaHostnames = connection.ReplicaHostnames
}

// mongoDBOperation performs the MongoDB operations to create, drop and get database information
func (r *DatabaseRequestReconciler) mongoDBOperation(
	ctx context.Context,
	operation string,
	databaseRequest *crdv1alpha1.DatabaseRequest,
	databaseInfo *dbInfo,
) error {
	if r.MongoDBClient == nil {
		return errors.New("mongodb db operation failed due to missing mongodb client")
	}
	log.FromContext(ctx).Info("Performing mongodb operation", "operation", operation)
	resolved, err := r.resolveMongoDBProvider(ctx, operation, databaseRequest)
	if err != nil {
		return err
	}
	switch operation {
	case create:
		creds, _, err := r.resolveCredentials(ctx, databaseRequest)
		if err != nil {
			return fmt.Errorf("mongodb db operation %s failed: %w", operation, err)
		}
		if err := r.MongoDBClient.EnsureDatabase(ctx, resolved.options, mongoInfoFrom(creds)); err != nil {
			return fmt.Errorf("mongodb db operation %s failed: %w", operation, err)
		}
		ref := &crdv1alpha1.DatabaseConnectionReference{
			Name: resolved.connection.Name,
			DatabaseObjectReference: v1.ObjectReference{
				Kind:            resolved.provider.Kind,
				Name:            resolved.provider.Name,
				UID:             resolved.provider.UID,
				ResourceVersion: resolved.provider.ResourceVersion,
			},
		}
		databaseRequest.Status.ObservedDatabaseConnectionReference = ref
		databaseRequest.Status.DatabaseInfo = &crdv1alpha1.DatabaseInfo{
			Username:     creds.Username,
			Databasename: creds.Dbname,
		}
		if err := r.Status().Update(ctx, databaseRequest); err != nil {
			return fmt.Errorf("mongodb db operation %s failed to update database request: %w", operation, err)
		}
		// set after the status update, which refreshes the object from the server
		databaseRequest.Spec.DatabaseConnectionReference = ref
		if databaseInfo != nil {
			databaseInfo.fillMongoDB(creds, resolved.connection)
		}
		return nil
	case drop:
		if databaseRequest.Status.DatabaseInfo == nil {
			return fmt.Errorf("mongodb db operation %s failed due to missing database info", operation)
		}
		if err := r.MongoDBClient.DropDatabase(
			ctx,
			resolved.options,
			databaseRequest.Status.DatabaseInfo.Username,
			databaseRequest.Status.DatabaseInfo.Databasename,
		); err != nil {
			return fmt.Errorf("mongodb db operation %s failed: %w", operation, err)
		}
		databaseRequest.Status.ObservedDatabaseConnectionReference = nil
		if err := r.Status().Update(ctx, databaseRequest); err != nil {
			return fmt.Errorf("mongodb db operation %s failed to update database request: %w", operation, err)
		}
		databaseRequest.Spec.DatabaseConnectionReference = nil
		return nil
	case info:
		if databaseInfo == nil {
			return fmt.Errorf("mongodb db operation %s failed due to missing dbInfo", operation)
		}
		creds, regenerated, err := r.resolveCredentials(ctx, databaseRequest)
		if err != nil {
			return fmt.Errorf("mongodb db operation %s failed to get database information: %w", operation, err)
		}
		if regenerated {
			// the secret was lost, make the provider match the new password
			log.FromContext(ctx).Info("Credentials secret is missing, setting a new password", "database", databaseRequest.Name)
			if err := r.MongoDBClient.EnsureDatabase(ctx, resolved.options, mongoInfoFrom(creds)); err != nil {
				return fmt.Errorf("mongodb db operation %s failed to reset the password: %w", operation, err)
			}
			databaseRequest.Status.DatabaseInfo = &crdv1alpha1.DatabaseInfo{
				Username:     creds.Username,
				Databasename: creds.Dbname,
			}
			if err := r.Status().Update(ctx, databaseRequest); err != nil {
				return fmt.Errorf("mongodb db operation %s failed to update database request: %w", operation, err)
			}
		}
		databaseInfo.fillMongoDB(creds, resolved.connection)
		return nil
	default:
		return fmt.Errorf("mongodb db operation %s failed due to invalid operation", operation)
	}
}

// mongoInfoFrom converts the credentials of a database request to the MongoDB client type
func mongoInfoFrom(creds database.RelationalDatabaseInfo) mongodb.MongoDBInfo {
	return mongodb.MongoDBInfo{Username: creds.Username, Password: creds.Password, Dbname: creds.Dbname}
}

// findMongoDBProvider finds the enabled connection with the same selector and the lowest load
// returns the provider, connection name and an error
func (r *DatabaseRequestReconciler) findMongoDBProvider(
	ctx context.Context,
	databaseRequest *crdv1alpha1.DatabaseRequest,
) (*crdv1alpha1.MongoDBProvider, string, error) {
	providers := &crdv1alpha1.MongoDBProviderList{}
	if err := r.List(ctx, providers); err != nil {
		return nil, "", fmt.Errorf("failed to list database providers: %w", err)
	}
	load := int(^uint(0) >> 1)
	var found *crdv1alpha1.MongoDBProvider
	var connectionName string
	for _, candidate := range providers.Items {
		if candidate.Spec.Selector != databaseRequest.Spec.Selector {
			continue
		}
		for _, connection := range candidate.Spec.Connections {
			if !connection.Enabled {
				continue
			}
			password, err := r.mongoDBPassword(ctx, &connection)
			if err != nil {
				return nil, "", err
			}
			connectionLoad, err := r.MongoDBClient.Load(ctx, mongodb.MongoDBClientOptions{
				Name:      connection.Name,
				Hostname:  connection.Hostname,
				Port:      connection.Port,
				Username:  connection.Username,
				Password:  password,
				Mechanism: connection.Auth.Mechanism,
				Source:    connection.Auth.Source,
				TLS:       connection.Auth.TLS,
			})
			if err != nil {
				return nil, "", fmt.Errorf("failed to get load: %w", err)
			}
			if connectionLoad < load {
				found = candidate.DeepCopy()
				connectionName = connection.Name
				load = connectionLoad
				log.FromContext(ctx).Info("Found mongodb provider", "provider", candidate.Name,
					"connection", connection.Name, "load", connectionLoad)
			}
		}
	}
	if found == nil {
		return nil, "", errors.New("provider not found")
	}
	return found, connectionName, nil
}

// mongoDBInfo retrieves the MongoDB database information
func (r *DatabaseRequestReconciler) mongoDBInfo(
	ctx context.Context, databaseRequest *crdv1alpha1.DatabaseRequest) (*dbInfo, error) {
	result := &dbInfo{}
	if err := r.mongoDBOperation(ctx, info, databaseRequest, result); err != nil {
		return nil, fmt.Errorf("mongodb db info failed: %w", err)
	}
	return result, nil
}

// mongoDBInfoFromSeed finds the MongoDB provider connection matching the seed secret and validates the seed credentials
func (r *DatabaseRequestReconciler) mongoDBInfoFromSeed(
	ctx context.Context,
	seed *v1.SecretReference,
	selector string,
) (*seedDatabaseInfo, error) {
	if r.MongoDBClient == nil {
		return nil, errors.New("mongodb db find connection from seed failed due to missing mongodb client")
	}
	seedDBInfo, err := r.seedDatabase(ctx, seed)
	if err != nil {
		return nil, fmt.Errorf("mongodb db find connection from seed failed to get seed database: %w", err)
	}

	providers := &crdv1alpha1.MongoDBProviderList{}
	if err := r.List(ctx, providers); err != nil {
		return nil, fmt.Errorf("mongodb db find connection from seed failed to list database providers: %w", err)
	}
	var connection *crdv1alpha1.MongoDBConnection
	var providerRef *crdv1alpha1.DatabaseConnectionReference
	for _, provider := range providers.Items {
		if provider.Spec.Selector != selector {
			continue
		}
		for _, candidate := range provider.Spec.Connections {
			if candidate.Enabled && candidate.Hostname == seedDBInfo.hostName && candidate.Port == seedDBInfo.port {
				log.FromContext(ctx).Info("Found provider", "provider", provider.Name)
				conn := candidate
				connection = &conn
				providerRef = &crdv1alpha1.DatabaseConnectionReference{
					Name: conn.Name,
					DatabaseObjectReference: v1.ObjectReference{
						Kind:            provider.Kind,
						Name:            provider.Name,
						UID:             provider.UID,
						ResourceVersion: provider.ResourceVersion,
					},
				}
			}
		}
	}
	if connection == nil {
		return nil, errors.New("mongodb db find connection from seed failed due to provider not found")
	}

	// test if the connection works with the seed credentials
	log.FromContext(ctx).Info("Testing mongodb seed connection")
	if err := r.MongoDBClient.Ping(ctx, mongodb.MongoDBClientOptions{
		Name:      connection.Name,
		Hostname:  seedDBInfo.hostName,
		Port:      seedDBInfo.port,
		Username:  seedDBInfo.userName,
		Password:  seedDBInfo.password,
		Mechanism: connection.Auth.Mechanism,
		Source:    connection.Auth.Source,
		TLS:       connection.Auth.TLS,
	}); err != nil {
		return nil, fmt.Errorf("mongodb db find connection from seed failed to test connection: %w", err)
	}
	seedDBInfo.replicaHostnames = connection.ReplicaHostnames
	return &seedDatabaseInfo{dbInfo: seedDBInfo, connectionName: connection.Name, databaseProviderRef: providerRef}, nil
}
