/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	crdv1alpha1 "github.com/uselagoon/dbaas-controller/api/v1alpha1"
	"github.com/uselagoon/dbaas-controller/internal/database"
	"github.com/uselagoon/dbaas-controller/internal/database/mongodb"
)

const databaseRequestFinalizer = "databaserequest.crd.lagoon.sh/finalizer"

var (
	// ErrInvalidDatabaseType is the error for an invalid database type
	ErrInvalidDatabaseType = errors.New("invalid database type")

	// Prometheus metrics
	// promDatabaseRequestReconcileCounter is the counter for the reconciled database requests
	promDatabaseRequestReconcileCounter = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "databaserequest_reconcile_total",
			Help: "The total number of reconciled database requests",
		},
		[]string{"name", "namespace"},
	)

	// promDatabaseRequestReconcileErrorCounter is the counter for the reconciled database requests errors
	promDatabaseRequestReconcileErrorCounter = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "databaserequest_reconcile_error_total",
			Help: "The total number of reconciled database requests errors",
		},
		[]string{"name", "namespace", "selector", "type", "username", "databasename", "error"},
	)

	// promDatabaseRequestReconcileStatus is the status of the reconciled database requests
	promDatabaseRequestReconcileStatus = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "databaserequest_reconcile_status",
			Help: "The status of the reconciled database requests",
		},
		[]string{"name", "namespace", "selector", "type", "username", "databasename"},
	)
)

// DatabaseRequestReconciler reconciles a DatabaseRequest object
type DatabaseRequestReconciler struct {
	client.Client
	Scheme                   *runtime.Scheme
	Recorder                 events.EventRecorder
	RelationalDatabaseClient database.RelationalDatabaseInterface
	MongoDBClient            mongodb.MongoDBInterface
	Locks                    sync.Map
}

const (
	// mysqlType is the MySQL database type
	mysqlType = "mysql"
	// postgresType is the PostgreSQL database type
	postgresType = "postgres"
	// mongodbType is the MongoDB database type
	mongodbType = "mongodb"
)

//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=crd.lagoon.sh,resources=databaserequests,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=crd.lagoon.sh,resources=databaserequests/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=crd.lagoon.sh,resources=databaserequests/finalizers,verbs=update
//+kubebuilder:rbac:groups=crd.lagoon.sh,resources=relationaldatabaseproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=crd.lagoon.sh,resources=mongodbproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete

// Reconcile is the main logic of the controller
func (r *DatabaseRequestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithName("databaserequest_controller")
	logger.Info("Reconciling DatabaseRequest")
	promDatabaseRequestReconcileCounter.WithLabelValues(req.Name, req.Namespace).Inc()

	// We guard any operation by a lock per name and namespace. This is to avoid
	// creating or deleting the same database in parallel. Note that the controller
	// is running in parallel and we allow it to run in parallel for different databases.
	lockKey := fmt.Sprintf("%s/%s", req.Namespace, req.Name)
	r.lock(lockKey)
	defer r.unlock(lockKey)

	databaseRequest := &crdv1alpha1.DatabaseRequest{}
	if err := r.Get(ctx, req.NamespacedName, databaseRequest); err != nil {
		if !apierrors.IsNotFound(err) {
			promDatabaseRequestReconcileErrorCounter.WithLabelValues(req.Name, req.Namespace, "", "", "get-dbreq", "", "").Inc()
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	logger = logger.WithValues("selector", databaseRequest.Spec.Selector, "type", databaseRequest.Spec.Type)
	log.IntoContext(ctx, logger)

	if databaseRequest.DeletionTimestamp != nil && !databaseRequest.DeletionTimestamp.IsZero() {
		return r.deleteDatabase(ctx, databaseRequest)
	}

	if controllerutil.AddFinalizer(databaseRequest, databaseRequestFinalizer) {
		if err := r.Update(ctx, databaseRequest); err != nil {
			return r.handleError(ctx, databaseRequest, "add-finalizer", err, false)
		}
	}

	// Check if we need to reconcile based on Generation and ObservedGeneration but only if
	// the status condition is not false. This makes sure that in case of an error the controller
	// will try to reconcile again.
	if databaseRequest.Status.Conditions != nil && meta.IsStatusConditionTrue(databaseRequest.Status.Conditions, "Ready") {
		if databaseRequest.Status.ObservedGeneration >= databaseRequest.Generation {
			logger.Info("No updates to reconcile")
			r.Recorder.Eventf(databaseRequest, databaseRequest, v1.EventTypeNormal, "ReconcileSkipped", "No updates to reconcile", "No updates to reconcile")
			return ctrl.Result{}, nil
		}
	}

	var dbInfo *dbInfo
	var seedToDelete *v1.SecretReference
	if databaseRequest.Spec.Seed != nil {
		seedInfo, err := r.handleSeed(ctx, databaseRequest)
		if err != nil {
			if apierrors.IsNotFound(err) &&
				time.Since(databaseRequest.CreationTimestamp.Time) < seedSecretWaitTimeout {
				logger.Info("Seed secret not found yet, waiting", "seed", databaseRequest.Spec.Seed.Name)
				return ctrl.Result{RequeueAfter: seedSecretWaitInterval}, nil
			}
			if errIsInvalidCredentials(err) || errIsDatabaseDoesNotExist(err) {
				if _, handleErr := r.handleError(ctx, databaseRequest, "invalid-seed", err, true); handleErr != nil {
					return ctrl.Result{}, handleErr
				}
				return ctrl.Result{RequeueAfter: seedRetryInterval}, nil
			}
			return r.handleError(ctx, databaseRequest, "handle-seed", err, false)
		}
		// now let's update the database request with the connection reference
		databaseRequest.Spec.DatabaseConnectionReference = seedInfo.databaseProviderRef
		seedToDelete = databaseRequest.Spec.Seed
		databaseRequest.Spec.Seed = nil
		dbInfo = seedInfo.dbInfo
		logger.Info("Seed database setup complete")
	} else {
		if databaseRequest.Spec.DatabaseConnectionReference == nil {
			createdInfo, err := r.createDatabase(ctx, databaseRequest)
			if err != nil {
				return r.handleError(ctx, databaseRequest, "create-database", err, false)
			}
			dbInfo = createdInfo
			if databaseRequest.Spec.DatabaseConnectionReference == nil {
				return r.handleError(
					ctx, databaseRequest, "missing-connection-reference", errors.New("missing database connection reference"), false)
			}
		}

		if !apiequality.Semantic.DeepEqual(
			databaseRequest.Status.ObservedDatabaseConnectionReference, databaseRequest.Spec.DatabaseConnectionReference) {
			logger.Info("Database connection reference changed")
			// This means that the database provider has changed and we need to test the connection.
			// We will also update the service and secret BUT we do not create a new database, user or password.
			//
			databaseRequest.Status.ObservedDatabaseConnectionReference = databaseRequest.Spec.DatabaseConnectionReference
		}

		// Note at the moment we only have one "primary" connection per database request
		// Implementing additional users would require to extend the logic here
		// check if the database request is already created and the secret and service exist
		switch databaseRequest.Spec.Type {
		case mysqlType, postgresType:
			// a freshly created database already carries its credentials
			if dbInfo == nil {
				logger.Info("Get relational database info")
				var err error
				dbInfo, err = r.relDBInfo(ctx, databaseRequest)
				if err != nil {
					return r.handleError(
						ctx, databaseRequest, fmt.Sprintf("get-%s-database-info", databaseRequest.Spec.Type), err, false)
				}
			}
		case mongodbType:
			if dbInfo == nil {
				logger.Info("Get mongodb database info")
				var err error
				dbInfo, err = r.mongoDBInfo(ctx, databaseRequest)
				if err != nil {
					return r.handleError(ctx, databaseRequest, "get-mongodb-database-info", err, false)
				}
			}
		default:
			logger.Error(ErrInvalidDatabaseType, "Unsupported database type", "type", databaseRequest.Spec.Type)
		}
	}

	serviceChanged, err := r.handleService(ctx, dbInfo, databaseRequest)
	if err != nil {
		return r.handleError(ctx, databaseRequest, "handle-service", err, false)
	}

	secretChanged, err := r.handleSecret(ctx, dbInfo, databaseRequest)
	if err != nil {
		return r.handleError(ctx, databaseRequest, "handle-secret", err, false)
	}

	promDatabaseRequestReconcileStatus.With(promLabels(databaseRequest, "")).Set(1)
	databaseRequest.Status.ObservedGeneration = databaseRequest.Generation
	// update the CR
	if err := r.Update(ctx, databaseRequest); err != nil {
		promDatabaseRequestReconcileErrorCounter.With(
			promLabels(databaseRequest, "cr-update")).Inc()
		return ctrl.Result{}, err
	}
	if seedToDelete != nil {
		if err := r.deleteSeedSecret(ctx, seedToDelete); err != nil {
			return r.handleError(ctx, databaseRequest, "delete-seed", err, false)
		}
	}

	// clear the error condition if set
	meta.RemoveStatusCondition(&databaseRequest.Status.Conditions, "Error")
	if serviceChanged || secretChanged {
		if meta.SetStatusCondition(&databaseRequest.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionTrue,
			Reason:  "DatabaseRequestChanged",
			Message: "The database request has been changed",
		}) {
			if err := r.Status().Update(ctx, databaseRequest); err != nil {
				return r.handleError(ctx, databaseRequest, "update-status", err, false)
			}
		}
		r.Recorder.Eventf(databaseRequest, databaseRequest, "Normal", "DatabaseRequestUpdated", "The database request has been updated", "The database request has been updated")
	} else {
		// set the status condition to true if the database request has been created
		if meta.SetStatusCondition(&databaseRequest.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionTrue,
			Reason:  "DatabaseRequestCreated",
			Message: "The database request has been created",
		}) {
			if err := r.Status().Update(ctx, databaseRequest); err != nil {
				return r.handleError(ctx, databaseRequest, "update-status", err, false)
			}
		}
		r.Recorder.Eventf(databaseRequest, databaseRequest, "Normal", "DatabaseRequestUnchanged", "The database request has been created", "The database request has been created")
	}
	return ctrl.Result{}, nil
}

// handleError handles the error and updates the prometheus metrics. It returns the result and the error
func (r *DatabaseRequestReconciler) handleError(
	ctx context.Context,
	databaseRequest *crdv1alpha1.DatabaseRequest,
	promErr string,
	err error,
	ignoreError bool,
) (ctrl.Result, error) {
	promDatabaseRequestReconcileErrorCounter.With(
		promLabels(databaseRequest, promErr)).Inc()
	promDatabaseRequestReconcileStatus.With(promLabels(databaseRequest, "")).Set(0)
	r.Recorder.Eventf(databaseRequest, databaseRequest, v1.EventTypeWarning, "ReconcileError", "Reconcile", "%s", err.Error())

	// set status condition to false
	meta.SetStatusCondition(&databaseRequest.Status.Conditions, metav1.Condition{
		Type:    "Ready",
		Status:  metav1.ConditionFalse,
		Reason:  errTypeToEventReason(promErr),
		Message: err.Error(),
	})

	// add additional condition to reflect the error state more clearly
	meta.SetStatusCondition(&databaseRequest.Status.Conditions, metav1.Condition{
		Type:    "Error",
		Status:  metav1.ConditionTrue,
		Reason:  "ReconcileFailed",
		Message: fmt.Sprintf("An error occurred during reconciliation: %v", err),
	})

	// update the status
	if err := r.Status().Update(ctx, databaseRequest); err != nil {
		promDatabaseRequestReconcileErrorCounter.With(
			promLabels(databaseRequest, "update-status")).Inc()
		log.FromContext(ctx).Error(err, "Failed to update status")
	}

	if ignoreError {
		return ctrl.Result{}, nil
	}

	return ctrl.Result{}, err

}

const (
	// seedSecretWaitInterval is how often to check for a seed secret that does not exist yet
	seedSecretWaitInterval = 3 * time.Second
	// seedSecretWaitTimeout is how long after creation a missing seed secret is tolerated
	seedSecretWaitTimeout = 2 * time.Minute
)

// seedRetryInterval is how long to wait before retrying a seed that failed validation
const seedRetryInterval = time.Minute

func errIsInvalidCredentials(err error) bool {
	return strings.Contains(err.Error(), "invalid credentials")
}

func errIsDatabaseDoesNotExist(err error) bool {
	return strings.Contains(err.Error(), "database does not exist")
}

// handleSeed validates the seed secret, finds the matching provider connection and records the seeded database
// in the status. The credentials only move into the secret of the database request when the request is
// reconciled further, and the seed secret is deleted last, so a failure at any point can be retried.
func (r *DatabaseRequestReconciler) handleSeed(
	ctx context.Context,
	databaseRequest *crdv1alpha1.DatabaseRequest,
) (*seedDatabaseInfo, error) {
	logger := log.FromContext(ctx)
	logger.Info("Get seed database info")
	var seedInfo *seedDatabaseInfo
	var err error
	if databaseRequest.Spec.Type == mongodbType {
		seedInfo, err = r.mongoDBInfoFromSeed(ctx, databaseRequest.Spec.Seed, databaseRequest.Spec.Selector)
	} else {
		seedInfo, err = r.relationalDatabaseInfoFromSeed(
			ctx,
			databaseRequest.Spec.Seed,
			databaseRequest.Spec.Type,
			databaseRequest.Spec.Selector,
		)
	}
	if err != nil {
		return nil, err
	}
	logger.Info("Found seed connection", "connectionName", seedInfo.connectionName)

	databaseRequest.Status.DatabaseInfo = &crdv1alpha1.DatabaseInfo{
		Username:     seedInfo.dbInfo.userName,
		Databasename: seedInfo.dbInfo.database,
	}
	databaseRequest.Status.ObservedDatabaseConnectionReference = seedInfo.databaseProviderRef
	if err := r.Status().Update(ctx, databaseRequest); err != nil {
		return nil, fmt.Errorf("failed to record the seeded database in the status: %w", err)
	}
	logger.Info("Recorded seed database info", "username", seedInfo.dbInfo.userName, "database", seedInfo.dbInfo.database)
	return seedInfo, nil
}

// deleteSeedSecret removes the seed secret once its credentials have been moved into the database request secret
func (r *DatabaseRequestReconciler) deleteSeedSecret(ctx context.Context, seed *v1.SecretReference) error {
	if err := r.Delete(ctx, &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: seed.Name, Namespace: seed.Namespace},
	}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	log.FromContext(ctx).Info("Deleted seed secret", "secret", seed.Name)
	return nil
}

// handleService creates or updates the service for the database request
// returns true if the service has been updated
func (r *DatabaseRequestReconciler) handleService(
	ctx context.Context, dbInfo *dbInfo, databaseRequest *crdv1alpha1.DatabaseRequest) (bool, error) {
	// Note at the moment we only have one "primary" connection per database request
	// Implementing additional users would require to extend the logic here
	service := &v1.Service{}
	serviceName := serviceNameFor(databaseRequest)
	if err := r.Get(ctx, types.NamespacedName{
		Name:      serviceName,
		Namespace: databaseRequest.Namespace,
	}, service); err != nil {
		if apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("Creating service", "service", serviceName)
			r.Recorder.Eventf(databaseRequest, databaseRequest, "Normal", "CreateService", "Creating service", "Creating service")
			service = &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: databaseRequest.Namespace,
					Labels:    primaryServiceLabels(databaseRequest),
				},
				Spec: v1.ServiceSpec{
					Type:         v1.ServiceTypeExternalName,
					ExternalName: dbInfo.hostName,
				},
			}
			if err := r.Create(ctx, service); err != nil {
				return false, fmt.Errorf("failed to create service %s: %w", serviceName, err)
			}
		} else {
			return false, fmt.Errorf("failed to get service %s: %w", serviceName, err)
		}
	} else {
		// update the service if the hostname or labels have changed
		hostnameChanged := service.Spec.ExternalName != dbInfo.hostName
		labelsChanged := mergeLabels(service, primaryServiceLabels(databaseRequest))
		if hostnameChanged || labelsChanged {
			log.FromContext(ctx).Info("Updating service", "service", service.Name, "hostname", dbInfo.hostName)
			r.Recorder.Eventf(databaseRequest, databaseRequest, "Normal", "UpdateService", "Updating service", "Updating service")
			service.Spec.ExternalName = dbInfo.hostName
			if err := r.Update(ctx, service); err != nil {
				return false, fmt.Errorf("failed to update service %s: %w", serviceName, err)
			}
			if _, err := r.handleReplicaServices(ctx, dbInfo, databaseRequest); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	replicasChanged, err := r.handleReplicaServices(ctx, dbInfo, databaseRequest)
	if err != nil {
		return false, err
	}
	return replicasChanged, nil
}

// handleReplicaServices creates or updates one ExternalName service per read replica hostname
// returns true if any service has been updated
func (r *DatabaseRequestReconciler) handleReplicaServices(
	ctx context.Context, dbInfo *dbInfo, databaseRequest *crdv1alpha1.DatabaseRequest) (bool, error) {
	changed := false
	for index, replicaHostname := range dbInfo.replicaHostnames {
		replicaName := replicaServiceNameFor(databaseRequest, index)
		service := &v1.Service{}
		if err := r.Get(ctx, types.NamespacedName{
			Name:      replicaName,
			Namespace: databaseRequest.Namespace,
		}, service); err != nil {
			if !apierrors.IsNotFound(err) {
				return false, fmt.Errorf("failed to get service %s: %w", replicaName, err)
			}
			log.FromContext(ctx).Info("Creating read replica service", "service", replicaName)
			r.Recorder.Eventf(databaseRequest, databaseRequest, "Normal", "CreateService", "Creating service", "Creating service")
			service = &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      replicaName,
					Namespace: databaseRequest.Namespace,
					Labels:    replicaServiceLabels(databaseRequest),
				},
				Spec: v1.ServiceSpec{
					Type:         v1.ServiceTypeExternalName,
					ExternalName: replicaHostname,
				},
			}
			if err := r.Create(ctx, service); err != nil {
				return false, fmt.Errorf("failed to create service %s: %w", replicaName, err)
			}
			continue
		}
		labelsChanged := mergeLabels(service, replicaServiceLabels(databaseRequest))
		if service.Spec.ExternalName != replicaHostname || labelsChanged {
			log.FromContext(ctx).Info("Updating read replica service", "service", replicaName, "hostname", replicaHostname)
			r.Recorder.Eventf(databaseRequest, databaseRequest, "Normal", "UpdateService", "Updating service", "Updating service")
			service.Spec.ExternalName = replicaHostname
			if err := r.Update(ctx, service); err != nil {
				return false, fmt.Errorf("failed to update service %s: %w", replicaName, err)
			}
			changed = true
		}
	}
	pruned, err := r.pruneReplicaServices(ctx, dbInfo, databaseRequest)
	if err != nil {
		return false, err
	}
	return changed || pruned, nil
}

// pruneReplicaServices deletes read replica services that no longer match a replica hostname
// returns true if any service has been deleted
func (r *DatabaseRequestReconciler) pruneReplicaServices(
	ctx context.Context, dbInfo *dbInfo, databaseRequest *crdv1alpha1.DatabaseRequest) (bool, error) {
	wanted := make(map[string]struct{}, len(dbInfo.replicaHostnames))
	for _, name := range replicaServiceNames(databaseRequest, len(dbInfo.replicaHostnames)) {
		wanted[name] = struct{}{}
	}
	existing := &v1.ServiceList{}
	if err := r.List(ctx, existing,
		client.InNamespace(databaseRequest.Namespace),
		client.MatchingLabels{
			"dbaas.lagoon.sh/readreplica": "true",
			"app.kubernetes.io/instance":  databaseRequest.Name,
		},
	); err != nil {
		return false, fmt.Errorf("failed to list read replica services: %w", err)
	}
	deleted := false
	for index := range existing.Items {
		service := &existing.Items[index]
		if _, ok := wanted[service.Name]; ok {
			continue
		}
		log.FromContext(ctx).Info("Deleting stale read replica service", "service", service.Name)
		r.Recorder.Eventf(databaseRequest, databaseRequest, "Normal", "DeleteService", "Deleting service", "Deleting stale read replica service")
		if err := r.Delete(ctx, service); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("failed to delete service %s: %w", service.Name, err)
		}
		deleted = true
	}
	return deleted, nil
}

// handleSecret creates or updates the secret for the database request
func (r *DatabaseRequestReconciler) handleSecret(
	ctx context.Context, dbInfo *dbInfo, databaseRequest *crdv1alpha1.DatabaseRequest) (bool, error) {
	// Note at the moment we only have one "primary" connection per database request
	// Implementing additional users would require to extend the logic here
	serviceName := serviceNameFor(databaseRequest)
	secret := &v1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      databaseRequest.Name,
		Namespace: databaseRequest.Namespace,
	}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("Creating secret", "secret", databaseRequest.Name)
			r.Recorder.Eventf(databaseRequest, databaseRequest, "Normal", "CreateSecret", "Creating secret", "Creating secret")
			secret = &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      databaseRequest.Name,
					Namespace: databaseRequest.Namespace,
					Labels: map[string]string{
						"dbaas.lagoon.sh/secret":     "true",
						"app.kubernetes.io/instance": databaseRequest.Name,
					},
				},
				Data: dbInfo.getSecretData(databaseRequest.Spec.Name, serviceName, replicaServiceNames(databaseRequest, len(dbInfo.replicaHostnames))),
			}
			if err := r.Create(ctx, secret); err != nil {
				return false, fmt.Errorf("failed to create secret %s: %w", databaseRequest.Name, err)
			}
		} else {
			return false, fmt.Errorf("failed to get secret %s: %w", databaseRequest.Name, err)
		}
	} else {
		diff := cmp.Diff(secret.Data, dbInfo.getSecretData(databaseRequest.Spec.Name, serviceName, replicaServiceNames(databaseRequest, len(dbInfo.replicaHostnames))))
		if diff != "" {
			log.FromContext(ctx).Info("Updating secret due to diff")
			r.Recorder.Eventf(databaseRequest, databaseRequest, "Normal", "UpdateSecret", "Updating secret", "Updating secret")
			secret.Data = dbInfo.getSecretData(databaseRequest.Spec.Name, serviceName, replicaServiceNames(databaseRequest, len(dbInfo.replicaHostnames)))
			if err := r.Update(ctx, secret); err != nil {
				return false, fmt.Errorf("failed to update secret %s, %w", databaseRequest.Name, err)
			}
			return true, nil
		}
	}
	return false, nil
}

// deleteDatabase deletes the database based on the database request
func (r *DatabaseRequestReconciler) deleteDatabase(
	ctx context.Context, databaseRequest *crdv1alpha1.DatabaseRequest) (ctrl.Result, error) {
	// handle deletion logic
	logger := log.FromContext(ctx)
	if databaseRequest.Spec.Seed == nil && databaseRequest.Spec.DropDatabaseOnDelete {
		switch databaseRequest.Spec.Type {
		case mysqlType, postgresType:
			// handle relational database deletion
			// Note at the moment we only have one "primary" connection per database request
			// Implementing additional users would require to extend the logic here
			logger.Info("Dropping relational database")
			if err := r.relDBDeletion(ctx, databaseRequest); err != nil {
				return r.handleError(ctx, databaseRequest, fmt.Sprintf("%s-drop", databaseRequest.Spec.Type), err, false)
			}
		case mongodbType:
			// handle mongodb deletion
			logger.Info("Dropping MongoDB database")
			if databaseRequest.Status.DatabaseInfo != nil {
				if databaseRequest.Spec.DatabaseConnectionReference == nil {
					return r.handleError(ctx, databaseRequest, "mongodb-drop",
						errors.New("mongodb drop failed due to connection reference is missing"), false)
				}
				if err := r.mongoDBOperation(ctx, drop, databaseRequest, nil); err != nil {
					return r.handleError(ctx, databaseRequest, "mongodb-drop", err, false)
				}
			}
		default:
			// this should never happen, but just in case
			logger.Error(ErrInvalidDatabaseType, "Unsupported database type", "type", databaseRequest.Spec.Type)
			return r.handleError(ctx, databaseRequest, "invalid-database-type", ErrInvalidDatabaseType, false)
		}
	}
	serviceName := serviceNameFor(databaseRequest)
	if err := r.Delete(ctx, &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: databaseRequest.Namespace,
		},
	}); err != nil {
		if !apierrors.IsNotFound(err) {
			return r.handleError(ctx, databaseRequest, "delete-service", err, false)
		}
	}
	replicaServices := &v1.ServiceList{}
	if err := r.List(ctx, replicaServices,
		client.InNamespace(databaseRequest.Namespace),
		client.MatchingLabels{
			"dbaas.lagoon.sh/readreplica": "true",
			"app.kubernetes.io/instance":  databaseRequest.Name,
		},
	); err != nil {
		return r.handleError(ctx, databaseRequest, "delete-replica-services", err, false)
	}
	for index := range replicaServices.Items {
		if err := r.Delete(ctx, &replicaServices.Items[index]); err != nil && !apierrors.IsNotFound(err) {
			return r.handleError(ctx, databaseRequest, "delete-replica-services", err, false)
		}
	}
	if err := r.Delete(ctx, &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      databaseRequest.Name,
			Namespace: databaseRequest.Namespace,
		},
	}); err != nil {
		if !apierrors.IsNotFound(err) {
			return r.handleError(ctx, databaseRequest, "delete-secret", err, false)
		}
	}
	if controllerutil.RemoveFinalizer(databaseRequest, databaseRequestFinalizer) {
		if err := r.Update(ctx, databaseRequest); err != nil {
			return r.handleError(ctx, databaseRequest, "remove-finalizer", err, false)
		}
	}
	// record the event
	r.Recorder.Eventf(
		databaseRequest,
		databaseRequest,
		v1.EventTypeNormal,
		"DeletedDatabase",
		fmt.Sprintf("Deleted database %s/%s", databaseRequest.Namespace, databaseRequest.Name),
		fmt.Sprintf("Deleted database %s/%s", databaseRequest.Namespace, databaseRequest.Name),
	)
	// cleanup metrics
	promDatabaseRequestReconcileStatus.DeletePartialMatch(prometheus.Labels{
		"name":      databaseRequest.Name,
		"namespace": databaseRequest.Namespace,
	})
	return ctrl.Result{}, nil
}

// createDatabase creates the database based on the database request
func (r *DatabaseRequestReconciler) createDatabase(
	ctx context.Context, databaseRequest *crdv1alpha1.DatabaseRequest) (*dbInfo, error) {
	logger := log.FromContext(ctx)
	switch databaseRequest.Spec.Type {
	case mysqlType, postgresType:
		// handle relational database creation
		// Note at the moment we only have one "primary" connection per database request
		// Implementing additional users would require to extend the logic here
		logger.Info("Creating relational database")
		created := &dbInfo{}
		if err := r.relationalDatabaseOperation(ctx, create, databaseRequest, created); err != nil {
			return nil, fmt.Errorf("%s db creation failed: %w", databaseRequest.Spec.Type, err)
		}
		if databaseRequest.Spec.DatabaseConnectionReference == nil {
			return nil, fmt.Errorf("%s db creation failed due to missing database connection reference", databaseRequest.Spec.Type)
		}
		if databaseRequest.Status.DatabaseInfo == nil {
			return nil, fmt.Errorf("%s db creation failed due to missing database info", databaseRequest.Spec.Type)
		}
		return created, nil
	case mongodbType:
		logger.Info("Creating MongoDB database")
		created := &dbInfo{}
		if err := r.mongoDBOperation(ctx, create, databaseRequest, created); err != nil {
			return nil, fmt.Errorf("mongodb db creation failed: %w", err)
		}
		return created, nil
	default:
		// this should never happen, but just in case
		logger.Error(ErrInvalidDatabaseType, "Unsupported database type", "type", databaseRequest.Spec.Type)
		return nil, fmt.Errorf("failed to create database: %w", ErrInvalidDatabaseType)
	}
}

// seedDatabase returns the database information from the seed secret
func (r *DatabaseRequestReconciler) seedDatabase(
	ctx context.Context,
	seed *v1.SecretReference,
) (*dbInfo, error) {
	secret := &v1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      seed.Name,
		Namespace: seed.Namespace,
	}, secret); err != nil {
		return nil, fmt.Errorf("failed to get seed secret %s: %w", seed.Name, err)
	}
	return dbInfoFromSeed(secret)
}

// promLabels returns the prometheus labels for the database request
func promLabels(databaseRequest *crdv1alpha1.DatabaseRequest, withError string) prometheus.Labels {
	var username, databaseName string
	if databaseRequest.Status.DatabaseInfo != nil {
		username = databaseRequest.Status.DatabaseInfo.Username
		databaseName = databaseRequest.Status.DatabaseInfo.Databasename
	}
	labels := prometheus.Labels{
		"name":         databaseRequest.Name,
		"namespace":    databaseRequest.Namespace,
		"selector":     databaseRequest.Spec.Selector,
		"type":         databaseRequest.Spec.Type,
		"username":     username,
		"databasename": databaseName,
	}
	if withError != "" {
		labels["error"] = withError
	}
	return labels
}

// SetupWithManager sets up the controller with the Manager.
func (r *DatabaseRequestReconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrentReconciles int) error {
	metrics.Registry.MustRegister(
		promDatabaseRequestReconcileCounter,
		promDatabaseRequestReconcileErrorCounter,
		promDatabaseRequestReconcileStatus,
	)
	r.Recorder = mgr.GetEventRecorder("DatabaseRequestReconciler")
	return ctrl.NewControllerManagedBy(mgr).
		For(&crdv1alpha1.DatabaseRequest{}).
		// re-reconcile requests when their provider changes, e.g. new read replica hostnames
		Watches(
			&crdv1alpha1.RelationalDatabaseProvider{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForProvider(mysqlType, postgresType)),
		).
		Watches(
			&crdv1alpha1.MongoDBProvider{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForProvider(mongodbType)),
		).
		// do only reconcile on spec changes
		WithEventFilter(predicate.GenerationChangedPredicate{}).
		// allow running in parallel
		WithOptions(controller.Options{
			MaxConcurrentReconciles: maxConcurrentReconciles,
		}).
		Complete(r)
}

// requestsForProvider returns a mapper that enqueues all database requests of the given types
// that use the changed provider
func (r *DatabaseRequestReconciler) requestsForProvider(dbTypes ...string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		requests := &crdv1alpha1.DatabaseRequestList{}
		if err := r.List(ctx, requests); err != nil {
			log.FromContext(ctx).Error(err, "failed to list database requests for provider", "provider", obj.GetName())
			return nil
		}
		var result []reconcile.Request
		for _, request := range requests.Items {
			ref := request.Spec.DatabaseConnectionReference
			if ref == nil || ref.DatabaseObjectReference.Name != obj.GetName() || !slices.Contains(dbTypes, request.Spec.Type) {
				continue
			}
			result = append(result, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: request.Name, Namespace: request.Namespace},
			})
		}
		return result
	}
}

const (
	drop   = "drop"
	create = "create"
	info   = "info"
)

// dbInfo is a simple struct to hold the database information
type dbInfo struct {
	database string
	hostName string
	// replicaHostnames are the read replica hostnames of the selected connection
	replicaHostnames []string
	userName         string
	password         string
	port             int
}

// getSecretData returns the secret data for the database
func (m *dbInfo) getSecretData(name, serviceName string, replicaServices []string) map[string][]byte {
	name = secretKeyPrefix(name)
	data := map[string][]byte{
		fmt.Sprintf("%s_USERNAME", strings.ToUpper(name)): []byte(m.userName),
		fmt.Sprintf("%s_PASSWORD", strings.ToUpper(name)): []byte(m.password),
		fmt.Sprintf("%s_DATABASE", strings.ToUpper(name)): []byte(m.database),
		fmt.Sprintf("%s_HOST", strings.ToUpper(name)):     []byte(serviceName),
		fmt.Sprintf("%s_PORT", strings.ToUpper(name)):     fmt.Appendf(nil, "%d", m.port),
	}
	if len(replicaServices) > 0 {
		data[fmt.Sprintf("%s_READREPLICA_HOSTS", name)] = []byte(strings.Join(replicaServices, ","))
	}
	return data
}

// secretKeyPrefix returns the prefix of the keys in the secret of a database request
func secretKeyPrefix(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// dbInfoFromSeed returns a dbInfo struct from the seed secret
func dbInfoFromSeed(secret *v1.Secret) (*dbInfo, error) {
	// check if the secret has all the required keys
	info := &dbInfo{}
	if val, ok := secret.Data["database"]; !ok {
		return nil, errors.New("missing database key in seed secret")
	} else {
		info.database = string(val)
	}

	if val, ok := secret.Data["hostname"]; !ok {
		return nil, errors.New("missing hostname key in seed secret")
	} else {
		info.hostName = string(val)
	}

	if val, ok := secret.Data["username"]; !ok {
		return nil, errors.New("missing username key in seed secret")
	} else {
		info.userName = string(val)
	}

	if val, ok := secret.Data["password"]; !ok {
		return nil, errors.New("missing password key in seed secret")
	} else {
		info.password = string(val)
	}

	if val, ok := secret.Data["port"]; !ok {
		return nil, errors.New("missing port key in seed secret")
	} else {
		port, err := strconv.Atoi(string(val))
		if err != nil {
			return nil, fmt.Errorf("failed to convert port to int: %w", err)
		}
		info.port = port
	}

	return info, nil
}

// relationalProvider holds the resolved provider, connection and connection details for a database request
type relationalProvider struct {
	provider   *crdv1alpha1.RelationalDatabaseProvider
	connection *crdv1alpha1.Connection
	conn       reldbConn
}

// resolveRelationalProvider finds the provider connection to use for a relational database operation.
// For create it selects the provider connection with the lowest load, for every other operation
// it uses the reference which is already set on the database request.
func (r *DatabaseRequestReconciler) resolveRelationalProvider(
	ctx context.Context,
	operation string,
	databaseRequest *crdv1alpha1.DatabaseRequest,
) (*relationalProvider, error) {
	databaseProvider := &crdv1alpha1.RelationalDatabaseProvider{}
	connectionName := ""
	if operation == create {
		var err error
		databaseProvider, connectionName, err = r.findRelationalDatabaseProvider(ctx, databaseRequest)
		if err != nil {
			return nil, fmt.Errorf(
				"%s db operation %s failed to find database provider: %w", databaseRequest.Spec.Type, operation, err)
		}
	} else {
		if databaseRequest.Spec.DatabaseConnectionReference == nil {
			return nil, fmt.Errorf(
				"%s db operation %s failed due to missing database connection reference", databaseRequest.Spec.Type, operation)
		}
		if err := r.Get(ctx, client.ObjectKey{
			Name: databaseRequest.Spec.DatabaseConnectionReference.DatabaseObjectReference.Name,
		}, databaseProvider); err != nil {
			return nil, fmt.Errorf(
				"%s db operation %s failed to get database provider: %w", databaseRequest.Spec.Type, operation, err)
		}
		connectionName = databaseRequest.Spec.DatabaseConnectionReference.Name
	}
	log.FromContext(ctx).Info(
		"Found relational database provider", "provider", databaseProvider.Name, "connection", connectionName)

	var connection *crdv1alpha1.Connection
	for _, c := range databaseProvider.Spec.Connections {
		if c.Name == connectionName {
			conn := c
			connection = &conn
		}
	}
	if connection == nil {
		return nil, fmt.Errorf("%s db operation %s failed to find database connection", databaseRequest.Spec.Type, operation)
	}

	secret := &v1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      connection.PasswordSecretRef.Name,
		Namespace: connection.PasswordSecretRef.Namespace,
	}, secret); err != nil {
		return nil, fmt.Errorf(
			"%s db operation %s failed to get connection password from secret: %w", databaseRequest.Spec.Type, operation, err)
	}

	password := string(secret.Data["password"])
	if password == "" {
		return nil, fmt.Errorf("%s db operation %s failed due to empty password", databaseRequest.Spec.Type, operation)
	}

	return &relationalProvider{
		provider:   databaseProvider,
		connection: connection,
		conn: reldbConn{
			dbType:   databaseRequest.Spec.Type,
			name:     connection.Name,
			hostname: connection.Hostname,
			username: connection.Username,
			password: password,
			port:     connection.Port,
		},
	}, nil
}

// resolveCredentials returns the credentials of the database request. The username and the database name are taken
// from the status, or derived from the name and namespace if the request has not been created yet. The password is
// taken from the secret of the database request. If there is no usable password a new one is generated and
// regenerated is true, so the caller must make the provider match the returned credentials.
func (r *DatabaseRequestReconciler) resolveCredentials(
	ctx context.Context,
	databaseRequest *crdv1alpha1.DatabaseRequest,
) (info database.RelationalDatabaseInfo, regenerated bool, err error) {
	secret := &v1.Secret{}
	err = r.Get(ctx, types.NamespacedName{Name: databaseRequest.Name, Namespace: databaseRequest.Namespace}, secret)
	if err != nil && !apierrors.IsNotFound(err) {
		return info, false, fmt.Errorf("failed to get secret %s: %w", databaseRequest.Name, err)
	}

	status := databaseRequest.Status.DatabaseInfo
	if err == nil && status != nil {
		password := secret.Data[secretKeyPrefix(databaseRequest.Spec.Name)+"_PASSWORD"]
		if len(password) > 0 {
			return database.RelationalDatabaseInfo{
				Username: status.Username,
				Password: string(password),
				Dbname:   status.Databasename,
			}, false, nil
		}
	}

	if status != nil {
		info.Username = status.Username
		info.Dbname = status.Databasename
	} else {
		info.Username, info.Dbname = database.DeriveNames(databaseRequest.Namespace, databaseRequest.Name)
	}
	info.Password, err = database.GeneratePassword()
	if err != nil {
		return info, false, err
	}
	return info, true, nil
}

// relationalDatabaseOperation performs the relational database operations to create, drop and get database information
func (r *DatabaseRequestReconciler) relationalDatabaseOperation(
	ctx context.Context,
	operation string,
	databaseRequest *crdv1alpha1.DatabaseRequest,
	databaseInfo *dbInfo,
) error {
	log.FromContext(ctx).Info("Performing relational database operation", "operation", operation)

	rp, err := r.resolveRelationalProvider(ctx, operation, databaseRequest)
	if err != nil {
		return err
	}
	conn := rp.conn
	dbType := databaseRequest.Spec.Type
	replicaHostnames := rp.connection.ReplicaHostnames

	switch operation {
	case create:
		log.FromContext(ctx).Info("Creating relational database", "database", databaseRequest.Name)
		creds, _, err := r.resolveCredentials(ctx, databaseRequest)
		if err != nil {
			return fmt.Errorf("%s db operation %s failed: %w", dbType, operation, err)
		}
		if err := r.RelationalDatabaseClient.EnsureDatabase(ctx, conn.getDSN(false), dbType, conn.username, creds); err != nil {
			return fmt.Errorf("%s db operation %s failed: %w", dbType, operation, err)
		}
		dbRef := &crdv1alpha1.DatabaseConnectionReference{
			Name: rp.connection.Name,
			DatabaseObjectReference: v1.ObjectReference{
				Kind:            rp.provider.Kind,
				Name:            rp.provider.Name,
				UID:             rp.provider.UID,
				ResourceVersion: rp.provider.ResourceVersion,
			},
		}
		databaseRequest.Status.ObservedDatabaseConnectionReference = dbRef
		databaseRequest.Status.DatabaseInfo = &crdv1alpha1.DatabaseInfo{
			Username:     creds.Username,
			Databasename: creds.Dbname,
		}
		if err := r.Status().Update(ctx, databaseRequest); err != nil {
			return fmt.Errorf("%s db operation %s failed to update database request: %w", dbType, operation, err)
		}
		databaseRequest.Spec.DatabaseConnectionReference = dbRef
		if databaseInfo != nil {
			databaseInfo.fill(creds, conn)
		}
		return nil
	case drop:
		if databaseRequest.Status.DatabaseInfo == nil {
			return fmt.Errorf("%s db operation %s failed due to missing database info", dbType, operation)
		}
		if err := r.RelationalDatabaseClient.DropDatabase(
			ctx,
			conn.getDSN(false),
			dbType,
			databaseRequest.Status.DatabaseInfo.Username,
			databaseRequest.Status.DatabaseInfo.Databasename,
		); err != nil {
			return fmt.Errorf("%s db operation %s failed: %w", dbType, operation, err)
		}
		databaseRequest.Status.ObservedDatabaseConnectionReference = nil
		if err := r.Status().Update(ctx, databaseRequest); err != nil {
			return fmt.Errorf("%s db operation %s failed to update database request: %w", dbType, operation, err)
		}
		databaseRequest.Spec.DatabaseConnectionReference = nil
		return nil
	case info:
		if databaseInfo == nil {
			return fmt.Errorf("%s db operation %s failed due to missing dbInfo", dbType, operation)
		}
		creds, regenerated, err := r.resolveCredentials(ctx, databaseRequest)
		if err != nil {
			return fmt.Errorf("%s db operation %s failed to get database information: %w", dbType, operation, err)
		}
		if regenerated {
			// the secret was lost, make the provider match the new password
			log.FromContext(ctx).Info("Credentials secret is missing, setting a new password", "database", databaseRequest.Name)
			if err := r.RelationalDatabaseClient.EnsureDatabase(
				ctx, conn.getDSN(false), dbType, conn.username, creds); err != nil {
				return fmt.Errorf("%s db operation %s failed to reset the password: %w", dbType, operation, err)
			}
			databaseRequest.Status.DatabaseInfo = &crdv1alpha1.DatabaseInfo{
				Username:     creds.Username,
				Databasename: creds.Dbname,
			}
			if err := r.Status().Update(ctx, databaseRequest); err != nil {
				return fmt.Errorf("%s db operation %s failed to update database request: %w", dbType, operation, err)
			}
		}
		databaseInfo.fill(creds, conn)
		databaseInfo.replicaHostnames = replicaHostnames
		return nil
	default:
		return fmt.Errorf("%s db operation %s failed due to invalid operation", dbType, operation)
	}
}

// fill sets the credentials and the connection details
func (m *dbInfo) fill(creds database.RelationalDatabaseInfo, conn reldbConn) {
	m.userName = creds.Username
	m.password = creds.Password
	m.database = creds.Dbname
	m.hostName = conn.hostname
	m.port = conn.port
}

// seedDatabaseInfo is a struct to hold the seed database information
type seedDatabaseInfo struct {
	dbInfo              *dbInfo
	connectionName      string
	databaseProviderRef *crdv1alpha1.DatabaseConnectionReference
}

// relationalDatabaseInfoFromSeed finds the relational database provider based on the seed secret
func (r *DatabaseRequestReconciler) relationalDatabaseInfoFromSeed(
	ctx context.Context,
	seed *v1.SecretReference,
	dbType string,
	selector string,
) (*seedDatabaseInfo, error) {
	dbInfo, err := r.seedDatabase(ctx, seed)
	if err != nil {
		return nil, fmt.Errorf("%s db find connection from seed failed to get seed database: %w", dbType, err)
	}

	// test if the connection works with the seed
	if err := r.relDBTestSeedConnection(ctx, dbInfo, dbType); err != nil {
		return nil, fmt.Errorf("%s db find connection from seed failed to test connection: %w", dbType, err)
	}

	dbProviders := &crdv1alpha1.RelationalDatabaseProviderList{}
	if err := r.List(ctx, dbProviders); err != nil {
		return nil, fmt.Errorf("%s db find connection from seed failed to list database providers: %w",
			dbType, err,
		)
	}

	var connection *crdv1alpha1.Connection
	var databaseProviderRef *crdv1alpha1.DatabaseConnectionReference
	for _, dbProvider := range dbProviders.Items {
		if dbProvider.Spec.Selector == selector && dbProvider.Spec.Type == dbType {
			for _, dbConnection := range dbProvider.Spec.Connections {
				if dbConnection.Enabled && dbConnection.Hostname == dbInfo.hostName &&
					dbConnection.Port == dbInfo.port {
					log.FromContext(ctx).Info("Found provider", "provider", dbProvider.Name)
					conn := dbConnection
					connection = &conn
					databaseProviderRef = &crdv1alpha1.DatabaseConnectionReference{
						Name: connection.Name,
						DatabaseObjectReference: v1.ObjectReference{
							Kind:            dbProvider.Kind,
							Name:            dbProvider.Name,
							UID:             dbProvider.UID,
							ResourceVersion: dbProvider.ResourceVersion,
						},
					}
				}
			}
		}
	}

	if connection == nil {
		return nil, fmt.Errorf("%s db find connection from seed failed due to provider not found", dbType)
	}

	secret := &v1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      connection.PasswordSecretRef.Name,
		Namespace: connection.PasswordSecretRef.Namespace,
	}, secret); err != nil {
		return nil, fmt.Errorf("%s db find connection from seed failed to get connection password from secret: %w",
			dbType, err,
		)
	}

	password := string(secret.Data["password"])
	if password == "" {
		return nil, fmt.Errorf("%s db find connection from seed failed due to empty password", dbType)
	}

	conn := &reldbConn{
		dbType:   dbType,
		name:     connection.Name,
		hostname: connection.Hostname,
		username: connection.Username,
		password: password,
		port:     connection.Port,
	}

	return &seedDatabaseInfo{dbInfo: dbInfo, connectionName: conn.name, databaseProviderRef: databaseProviderRef}, nil
}

// findRelationalDatabaseProvider finds the relational database provider with the same selector and the lower load
// returns the provider, connection name and an error
func (r *DatabaseRequestReconciler) findRelationalDatabaseProvider(
	ctx context.Context,
	databaseRequest *crdv1alpha1.DatabaseRequest,
) (*crdv1alpha1.RelationalDatabaseProvider, string, error) {
	dbProviders := &crdv1alpha1.RelationalDatabaseProviderList{}
	if err := r.List(ctx, dbProviders); err != nil {
		return nil, "", fmt.Errorf("%s db find provider failed to list database providers: %w",
			databaseRequest.Spec.Type, err,
		)
	}

	// find the provider with the same selector
	// set load to the max int value to find the provider with the lower
	load := int(^uint(0) >> 1)
	var provider *crdv1alpha1.RelationalDatabaseProvider
	var connName string
	for _, dbProvider := range dbProviders.Items {
		if dbProvider.Spec.Selector == databaseRequest.Spec.Selector && dbProvider.Spec.Type == databaseRequest.Spec.Type {
			log.FromContext(ctx).Info("Found provider", "provider", dbProvider.Name)
			for _, dbConnection := range dbProvider.Spec.Connections {
				if dbConnection.Enabled {
					// fetch the password from the secret
					secret := &v1.Secret{}
					if err := r.Get(ctx, types.NamespacedName{
						Name:      dbConnection.PasswordSecretRef.Name,
						Namespace: dbConnection.PasswordSecretRef.Namespace,
					}, secret); err != nil {
						return nil, "", fmt.Errorf("%s db find provider failed to get connection password from secret: %w",
							databaseRequest.Spec.Type, err,
						)
					}

					password := string(secret.Data["password"])
					if password == "" {
						return nil, "", fmt.Errorf("%s db find provider failed due to empty password", databaseRequest.Spec.Type)
					}

					conn := reldbConn{
						dbType:   databaseRequest.Spec.Type,
						name:     dbConnection.Name,
						hostname: dbConnection.Hostname,
						username: dbConnection.Username,
						password: password,
						port:     dbConnection.Port,
					}

					// check the load of the provider connection
					// we select the provider with the lower load
					log.FromContext(ctx).Info("Checking provider database connection", "connection", dbConnection.Name)
					dbLoad, err := r.RelationalDatabaseClient.Load(ctx, conn.getDSN(false), databaseRequest.Spec.Type)
					if err != nil {
						return nil, "", fmt.Errorf("%s db find provider failed to get load: %w", databaseRequest.Spec.Type, err)
					}
					if dbLoad < load {
						p := dbProvider
						provider = &p
						connName = dbConnection.Name
						load = dbLoad
						log.FromContext(ctx).Info("Found relational database provider", "provider",
							dbProvider.Name, "connection", dbConnection.Name, "load", dbLoad)
					}
				}
			}
		}
	}
	if provider == nil {
		return nil, "", fmt.Errorf("%s db find provider failed due to provider not found", databaseRequest.Spec.Type)
	}
	return provider, connName, nil
}

// relDBDeletion deletes the relational database
func (r *DatabaseRequestReconciler) relDBDeletion(
	ctx context.Context,
	databaseRequest *crdv1alpha1.DatabaseRequest,
) error {
	log.FromContext(ctx).Info("Deleting relational database")

	if databaseRequest.Status.DatabaseInfo == nil {
		// nothing was ever created on a provider
		return nil
	}
	// check the status to find the object reference to the database provider
	if databaseRequest.Spec.DatabaseConnectionReference == nil {
		// if there is no reference, we can't delete the database.
		return errors.New("relational db drop failed due to connection reference is missing")
	}
	return r.relationalDatabaseOperation(ctx, drop, databaseRequest, nil)
}

// relDBInfo retrieves the relational database information
func (r *DatabaseRequestReconciler) relDBInfo(
	ctx context.Context,
	databaseRequest *crdv1alpha1.DatabaseRequest,
) (*dbInfo, error) {
	log.FromContext(ctx).Info("Retrieving relational database information")

	dbInfo := dbInfo{}
	if err := r.relationalDatabaseOperation(ctx, info, databaseRequest, &dbInfo); err != nil {
		return nil, fmt.Errorf("relational db info failed: %w", err)
	}
	return &dbInfo, nil
}

// relDBTestSeedConnection tests a mysql or postgres connection
func (r *DatabaseRequestReconciler) relDBTestSeedConnection(
	ctx context.Context,
	dbi *dbInfo,
	dbType string,
) error {
	log.FromContext(ctx).Info("Testing relational database connection connection")
	conn := reldbConn{
		dbType:   dbType,
		hostname: dbi.hostName,
		username: dbi.userName,
		password: dbi.password,
		port:     dbi.port,
		name:     dbi.database,
	}
	if err := r.RelationalDatabaseClient.Ping(ctx, conn.getDSN(true), dbType); err != nil {
		return fmt.Errorf("relational database test connection failed: %w", err)
	}
	return nil
}

// lock is a simple lock implementation to avoid creating the same database in parallel
func (r *DatabaseRequestReconciler) lock(key string) {
	mu, _ := r.Locks.LoadOrStore(key, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
}

// unlock is a simple lock implementation to avoid creating the same database in parallel
func (r *DatabaseRequestReconciler) unlock(key string) {
	if mu, ok := r.Locks.Load(key); ok {
		mu.(*sync.Mutex).Unlock()
	} // the not ok case should never happen...
}

// maxServiceNameLength is the maximum length of a service name (RFC 1035 DNS label).
const maxServiceNameLength = 63

// buildServiceName joins base and tail, shortening base so the result fits in a DNS label.
// The tail (index and UID) is always preserved so names stay unique.
func buildServiceName(base, tail string) string {
	if maxBase := maxServiceNameLength - len(tail); len(base) > maxBase {
		base = base[:maxBase]
	}
	base = strings.TrimRight(base, "-.")
	return base + tail
}

// serviceNameFor returns the service name for a database request, suffixed with
// the request's UID so that names are unique and stable across reconciles.
func serviceNameFor(databaseRequest *crdv1alpha1.DatabaseRequest) string {
	return buildServiceName(databaseRequest.Spec.Name, "-"+string(databaseRequest.UID))
}

// replicaServiceNameFor returns the service name for the read replica at the given index.
func replicaServiceNameFor(databaseRequest *crdv1alpha1.DatabaseRequest, index int) string {
	tail := "-" + string(databaseRequest.UID)
	if index > 0 {
		tail = fmt.Sprintf("-%d%s", index, tail)
	}
	return buildServiceName("readreplica-"+databaseRequest.Spec.Name, tail)
}

// replicaServiceNames returns the read replica service names for the given number of replicas.
func replicaServiceNames(databaseRequest *crdv1alpha1.DatabaseRequest, count int) []string {
	names := make([]string, 0, count)
	for index := 0; index < count; index++ {
		names = append(names, replicaServiceNameFor(databaseRequest, index))
	}
	return names
}

// primaryServiceLabels returns the labels expected on the primary service.
func primaryServiceLabels(databaseRequest *crdv1alpha1.DatabaseRequest) map[string]string {
	return map[string]string{
		"dbaas.lagoon.sh/service":    "true", // The label could be used to find services in case the hostname changed.
		"app.kubernetes.io/instance": databaseRequest.Name,
		"lagoon.sh/service":          databaseRequest.Spec.Name,
		"lagoon.sh/managed-by":       "dbaas-controller",
	}
}

// replicaServiceLabels returns the labels expected on read replica services.
func replicaServiceLabels(databaseRequest *crdv1alpha1.DatabaseRequest) map[string]string {
	labels := primaryServiceLabels(databaseRequest)
	labels["dbaas.lagoon.sh/readreplica"] = "true"
	return labels
}

// mergeLabels sets the expected labels on the service, keeping any other existing labels.
// returns true if the service labels were changed
func mergeLabels(service *v1.Service, expected map[string]string) bool {
	changed := false
	if service.Labels == nil {
		service.Labels = make(map[string]string, len(expected))
	}
	for key, value := range expected {
		if service.Labels[key] != value {
			service.Labels[key] = value
			changed = true
		}
	}
	return changed
}
