/*
Copyright 2019 The Kubernetes Authors.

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

package kubeadmconfig

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/blang/semver/v4"
	"github.com/go-logr/logr"
	pkgerrors "github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	clientcmdv1 "k8s.io/client-go/tools/clientcmd/api/v1"
	bootstrapapi "k8s.io/cluster-bootstrap/token/api"
	bootstrapsecretutil "k8s.io/cluster-bootstrap/util/secrets"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/yaml"

	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/bootstrap/kubeadm/pkg/cloudinit"
	"sigs.k8s.io/cluster-api/bootstrap/kubeadm/pkg/ignition"
	"sigs.k8s.io/cluster-api/bootstrap/kubeadm/pkg/locking"
	kubeadmtypes "sigs.k8s.io/cluster-api/bootstrap/kubeadm/pkg/types"
	"sigs.k8s.io/cluster-api/bootstrap/kubeadm/pkg/types/upstream"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/internal/contract"
	"sigs.k8s.io/cluster-api/internal/util/taints"
	"sigs.k8s.io/cluster-api/pkg/features"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	capicontrollerutil "sigs.k8s.io/cluster-api/util/controller"
	logutil "sigs.k8s.io/cluster-api/util/log"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/cluster-api/util/predicates"
	"sigs.k8s.io/cluster-api/util/secret"
)

const (
	// DefaultTokenTTL is the default TTL used for tokens.
	DefaultTokenTTL = 15 * time.Minute

	// logRateLimitInterval is the interval at which log lines repeated on every reconcile while waiting for something are logged.
	logRateLimitInterval = time.Minute

	// healthProbesFailingRequeueAfter is the requeue interval while waiting because health probes of the connection to the
	// workload cluster are failing; it matches the default interval of the health probes.
	healthProbesFailingRequeueAfter = 10 * time.Second
)

// InitLocker is a lock that is used around kubeadm init.
type InitLocker interface {
	Lock(ctx context.Context, cluster *clusterv1.Cluster, machine *clusterv1.Machine) bool
	Unlock(ctx context.Context, cluster *clusterv1.Cluster) bool
}

// +kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=kubeadmconfigs;kubeadmconfigs/status;kubeadmconfigs/finalizers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;clusters/status;machinesets;machines;machines/status;machinepools;machinepools/status,verbs=get;list;watch
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=kubeadmcontrolplanes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets;configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch

// Reconciler reconciles a KubeadmConfig object.
type Reconciler struct {
	Client              client.Client
	SecretCachingClient client.Client
	// APIReader is used to read objects without caching them, e.g. the referenced control plane object when
	// resolving the control plane version. This avoids setting up an informer (and its memory cost) for kinds
	// like KubeadmControlPlane that the controller otherwise does not watch.
	APIReader       client.Reader
	ClusterCache    clustercache.ClusterCache
	KubeadmInitLock InitLocker
	logRateLimiter  *logutil.Limiter

	// WatchFilterValue is the label value used to filter events prior to reconciliation.
	WatchFilterValue string

	// TokenTTL is the amount of time a bootstrap token (and therefore a KubeadmConfig) will be valid.
	TokenTTL time.Duration

	controller capicontrollerutil.Controller
}

// Scope is a scoped struct used during reconciliation.
type Scope struct {
	logr.Logger
	Config      *bootstrapv1.KubeadmConfig
	ConfigOwner *ConfigOwner
	Cluster     *clusterv1.Cluster
}

// SetupWithManager sets up the reconciler with the Manager.
func (r *Reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, options controller.Options) error {
	if r.Client == nil || r.SecretCachingClient == nil || r.ClusterCache == nil || r.TokenTTL == time.Duration(0) {
		return pkgerrors.New("Client, SecretCachingClient and ClusterCache must not be nil and TokenTTL must not be 0")
	}

	if r.KubeadmInitLock == nil {
		r.KubeadmInitLock = locking.NewControlPlaneInitMutex(mgr.GetClient())
	}
	if r.TokenTTL == 0 {
		r.TokenTTL = DefaultTokenTTL
	}

	predicateLog := ctrl.LoggerFrom(ctx).WithValues("controller", "kubeadmconfig")
	b := capicontrollerutil.NewControllerManagedBy(mgr, predicateLog).
		For(&bootstrapv1.KubeadmConfig{}).
		WithOptions(options).
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(r.MachineToBootstrapMapFunc),
		).WithEventFilter(predicates.ResourceHasFilterLabel(mgr.GetScheme(), predicateLog, r.WatchFilterValue))

	if features.Gates.Enabled(features.MachinePool) {
		b = b.Watches(
			&clusterv1.MachinePool{},
			handler.EnqueueRequestsFromMapFunc(r.MachinePoolToBootstrapMapFunc),
		)
	}

	b = b.Watches(
		&clusterv1.Cluster{},
		handler.EnqueueRequestsFromMapFunc(r.ClusterToKubeadmConfigs),
		predicates.ClusterPausedTransitionsOrInfrastructureProvisioned(mgr.GetScheme(), predicateLog),
		predicates.ResourceHasFilterLabel(mgr.GetScheme(), predicateLog, r.WatchFilterValue),
	).WatchesRawSource(r.ClusterCache.GetClusterSource("kubeadmconfig", r.ClusterToKubeadmConfigs))

	c, err := b.Build(ctx, r)
	if err != nil {
		return pkgerrors.Wrap(err, "failed setting up with a controller manager")
	}

	r.controller = c
	r.logRateLimiter = logutil.New(ctx)
	return nil
}

// Reconcile reconciles the passed in object.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (retRes ctrl.Result, rerr error) {
	log := ctrl.LoggerFrom(ctx)

	// Look up the kubeadm config
	config := &bootstrapv1.KubeadmConfig{}
	if err := r.Client.Get(ctx, req.NamespacedName, config); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Look up the owner of this kubeadm config if there is one
	configOwner, err := GetTypedConfigOwner(ctx, r.Client, config)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Could not find the owner yet, this is not an error and will rereconcile when the owner gets set.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to get owner")
	}
	if configOwner == nil {
		return ctrl.Result{}, nil
	}
	log = log.WithValues(configOwner.GetKind(), klog.KRef(configOwner.GetNamespace(), configOwner.GetName()), "resourceVersion", configOwner.GetResourceVersion())
	ctx = ctrl.LoggerInto(ctx, log)

	if configOwner.GetKind() == "Machine" {
		// AddOwners adds the owners of Machine as k/v pairs to the logger.
		// Specifically, it will add KubeadmControlPlane, MachineSet and MachineDeployment.
		ctx, log, err = logutil.AddOwners(ctx, r.Client, configOwner)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	log = log.WithValues("Cluster", klog.KRef(configOwner.GetNamespace(), configOwner.ClusterName()))
	ctx = ctrl.LoggerInto(ctx, log)

	// Lookup the cluster the config owner is associated with
	cluster, err := util.GetClusterByName(ctx, r.Client, configOwner.GetNamespace(), configOwner.ClusterName())
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Cluster does not exist yet, waiting until it is created")
			return ctrl.Result{}, nil
		}
		log.Error(err, "Could not get cluster with metadata")
		return ctrl.Result{}, err
	}

	// Initialize the patch helper.
	patchHelper, err := patch.NewHelper(config, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	if isPaused, requeue, err := paused.EnsurePausedCondition(ctx, r.Client, cluster, config); err != nil || isPaused || requeue {
		return ctrl.Result{}, err
	}

	scope := &Scope{
		Logger:      log,
		Config:      config,
		ConfigOwner: configOwner,
		Cluster:     cluster,
	}

	// Attempt to Patch the KubeadmConfig object and status after each reconciliation if no error occurs.
	defer func() {
		// always update the readyCondition; the summary is represented using the "1 of x completed" notation.
		v1beta1conditions.SetSummary(config,
			v1beta1conditions.WithConditions(
				bootstrapv1.DataSecretAvailableV1Beta1Condition,
				bootstrapv1.CertificatesAvailableV1Beta1Condition,
			),
		)
		if err := conditions.SetSummaryCondition(config, config, bootstrapv1.KubeadmConfigReadyCondition,
			conditions.ForConditionTypes{
				bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
				bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
			},
			// Using a custom merge strategy to override reasons applied during merge and to ignore some
			// info message so the ready condition aggregation in other resources is less noisy.
			conditions.CustomMergeStrategy{
				MergeStrategy: conditions.DefaultMergeStrategy(
					// Use custom reasons.
					conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
						bootstrapv1.KubeadmConfigNotReadyReason,
						bootstrapv1.KubeadmConfigReadyUnknownReason,
						bootstrapv1.KubeadmConfigReadyReason,
					)),
				),
			},
		); err != nil {
			rerr = kerrors.NewAggregate([]error{rerr, err})
		}
		// Patch ObservedGeneration only if the reconciliation completed successfully
		patchOpts := []patch.Option{
			patch.WithOwnedV1Beta1Conditions{Conditions: []clusterv1.ConditionType{
				clusterv1.ReadyV1Beta1Condition,
				bootstrapv1.DataSecretAvailableV1Beta1Condition,
				bootstrapv1.CertificatesAvailableV1Beta1Condition,
			}},
			patch.WithOwnedConditions{Conditions: []string{
				clusterv1.PausedCondition,
				bootstrapv1.KubeadmConfigReadyCondition,
				bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
				bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
			}},
		}
		if rerr == nil {
			patchOpts = append(patchOpts, patch.WithStatusObservedGeneration{})
		}
		if err := patchHelper.Patch(ctx, config, patchOpts...); err != nil {
			rerr = kerrors.NewAggregate([]error{rerr, err})
		}
	}()

	// Ignore deleted KubeadmConfigs.
	if !config.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	return r.reconcile(ctx, scope, cluster, config, configOwner)
}

func (r *Reconciler) reconcile(ctx context.Context, scope *Scope, cluster *clusterv1.Cluster, config *bootstrapv1.KubeadmConfig, configOwner *ConfigOwner) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	// Ensure the bootstrap secret associated with this KubeadmConfig has the correct ownerReference.
	if err := r.ensureBootstrapSecretOwnersRef(ctx, scope); err != nil {
		return ctrl.Result{}, err
	}
	switch {
	// Wait for the infrastructure to be provisioned.
	case !ptr.Deref(cluster.Status.Initialization.InfrastructureProvisioned, false):
		log.Info("Cluster infrastructure is not ready, waiting")
		v1beta1conditions.MarkFalse(config, bootstrapv1.DataSecretAvailableV1Beta1Condition, bootstrapv1.WaitingForClusterInfrastructureV1Beta1Reason, clusterv1.ConditionSeverityInfo, "")
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
			Message: "Waiting for Cluster status.initialization.infrastructureProvisioned to be true",
		})
		return ctrl.Result{}, nil
	// Reconcile status for machines that already have a secret reference, but our status isn't up to date.
	// This case solves the pivoting scenario (or a backup restore) which doesn't preserve the status subresource on objects.
	case configOwner.DataSecretName() != nil && (!ptr.Deref(config.Status.Initialization.DataSecretCreated, false) || config.Status.DataSecretName == ""):
		config.Status.Initialization.DataSecretCreated = new(true)
		config.Status.DataSecretName = *configOwner.DataSecretName()
		v1beta1conditions.MarkTrue(config, bootstrapv1.DataSecretAvailableV1Beta1Condition)
		conditions.Set(scope.Config, metav1.Condition{
			Type:   bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status: metav1.ConditionTrue,
			Reason: bootstrapv1.KubeadmConfigDataSecretAvailableReason,
		})
		conditions.Set(scope.Config, metav1.Condition{
			Type:   bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
			Status: metav1.ConditionTrue,
			Reason: bootstrapv1.KubeadmConfigCertificatesAvailableReason,
		})
		return ctrl.Result{}, nil
	// Status is ready means a config has been generated.
	// This also solves the upgrade scenario to a version which includes v1beta2 to ensure v1beta2 conditions are properly set.
	case ptr.Deref(config.Status.Initialization.DataSecretCreated, false):
		// Based on existing code paths status.Ready is only true if status.dataSecretName is set
		// So we can assume that the DataSecret is available.
		v1beta1conditions.MarkTrue(config, bootstrapv1.DataSecretAvailableV1Beta1Condition)
		conditions.Set(scope.Config, metav1.Condition{
			Type:   bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status: metav1.ConditionTrue,
			Reason: bootstrapv1.KubeadmConfigDataSecretAvailableReason,
		})
		// Same applies for the CertificatesAvailable, which must have been the case to generate
		// the DataSecret.
		conditions.Set(scope.Config, metav1.Condition{
			Type:   bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
			Status: metav1.ConditionTrue,
			Reason: bootstrapv1.KubeadmConfigCertificatesAvailableReason,
		})
		if config.Spec.JoinConfiguration.Discovery.BootstrapToken.IsDefined() {
			if !configOwner.HasNodeRefs() {
				// If the BootstrapToken has been generated for a join but the config owner has no nodeRefs,
				// this indicates that the node has not yet joined and the token in the join config has not
				// been consumed and it may need a refresh.
				return r.refreshBootstrapTokenIfNeeded(ctx, config, cluster, scope)
			}
			if configOwner.IsMachinePool() {
				// If the BootstrapToken has been generated and infrastructure is ready but the configOwner is a MachinePool,
				// we rotate the token to keep it fresh for future scale ups.
				return r.rotateMachinePoolBootstrapToken(ctx, config, cluster, scope)
			}
		}
		// In any other case just return as the config is already generated and need not be generated again.
		return ctrl.Result{}, nil
	}

	// Note: can't use IsFalse here because we need to handle the absence of the condition as well as false.
	if !conditions.IsTrue(cluster, clusterv1.ClusterControlPlaneInitializedCondition) {
		return r.handleClusterNotInitialized(ctx, scope)
	}

	// Every other case it's a join scenario
	// Nb. in this case ClusterConfiguration and InitConfiguration should not be defined by users, but in case of misconfigurations, CABPK simply ignore them

	// Unlock any locks that might have been set during init process
	r.KubeadmInitLock.Unlock(ctx, cluster)

	// Short circuit the join operation if it is required to create a token to perform the join and the connection to the
	// workload cluster is not available.
	if res, wait := r.waitForConnection(ctx, scope.Cluster); wait &&
		!config.Spec.JoinConfiguration.Discovery.File.IsDefined() && config.Spec.JoinConfiguration.Discovery.BootstrapToken.Token == "" {
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
			Message: "Waiting for connection to create a bootstrap token for kubeadm join",
		})
		r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, waitForConnectionKey(config, "CreateToken"), "Waiting for connection to create a bootstrap token for kubeadm join")
		return res, nil
	}
	r.logRateLimiter.Forget(waitForConnectionKey(config, "CreateToken"))

	// it's a control plane join
	if configOwner.IsControlPlaneMachine() {
		return r.joinControlplane(ctx, scope)
	}

	// It's a worker join
	return r.joinWorker(ctx, scope)
}

// waitForConnection returns true if operations on the workload cluster have to wait for the connection, and the result
// to return in this case.
// Note: Operations wait as soon as a health probe fails, because calls to the workload cluster are likely to fail, while
// the ClusterCache drops the connection only after a few consecutive failures.
func (r *Reconciler) waitForConnection(ctx context.Context, cluster *clusterv1.Cluster) (ctrl.Result, bool) {
	clusterKey := util.ObjectKey(cluster)

	// Note: It is not required to requeue, because the controller will get an event as soon as the connection is created.
	if !r.ClusterCache.Connected(ctx, clusterKey) {
		return ctrl.Result{}, true
	}

	// Note: It is required to requeue, because there is no event if probes recover before the connection is dropped.
	if r.ClusterCache.GetHealthCheckingState(ctx, clusterKey).ConsecutiveFailures > 0 {
		return ctrl.Result{RequeueAfter: healthProbesFailingRequeueAfter}, true
	}

	return ctrl.Result{}, false
}

// waitForConnectionKey returns the key of the log lines about waiting for the connection to the workload cluster.
// Note: The operation is a value of the key, so all the operations share the same scope and the duration of the wait
// counts from the first operation waiting for the connection.
func waitForConnectionKey(config *bootstrapv1.KubeadmConfig, operation string) logutil.Key {
	return logutil.NewKey("WaitingForConnection", logutil.WithObjects(config), logutil.WithValues(operation))
}

func (r *Reconciler) refreshBootstrapTokenIfNeeded(ctx context.Context, config *bootstrapv1.KubeadmConfig, cluster *clusterv1.Cluster, scope *Scope) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	token := config.Spec.JoinConfiguration.Discovery.BootstrapToken.Token

	// Short circuit the refresh operation if the connection to the workload cluster is not available.
	if res, wait := r.waitForConnection(ctx, scope.Cluster); wait {
		r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, waitForConnectionKey(config, "RefreshToken"), "Waiting for connection to refresh the bootstrap token for kubeadm join")
		return res, nil
	}
	r.logRateLimiter.Forget(waitForConnectionKey(config, "RefreshToken"))

	remoteClient, err := r.ClusterCache.GetClient(ctx, util.ObjectKey(cluster))
	if err != nil {
		return ctrl.Result{}, err
	}

	secret, err := getToken(ctx, remoteClient, token)
	if err != nil {
		if apierrors.IsNotFound(err) && scope.ConfigOwner.IsMachinePool() {
			log.Info("Bootstrap token secret not found, triggering creation of new token")
			config.Spec.JoinConfiguration.Discovery.BootstrapToken.Token = ""
			return r.recreateBootstrapToken(ctx, config, scope, remoteClient)
		}
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to get bootstrap token secret in order to refresh it")
	}
	log = log.WithValues("Secret", klog.KObj(secret))

	secretExpiration := bootstrapsecretutil.GetData(secret, bootstrapapi.BootstrapTokenExpirationKey)
	if secretExpiration == "" {
		log.Info(fmt.Sprintf("Token has no valid value for %s, writing new expiration timestamp", bootstrapapi.BootstrapTokenExpirationKey))
	} else {
		// Assuming UTC, since we create the label value with that timezone
		expiration, err := time.Parse(time.RFC3339, secretExpiration)
		if err != nil {
			return ctrl.Result{}, pkgerrors.Wrapf(err, "can't parse expiration time of bootstrap token")
		}

		now := time.Now().UTC()
		skipTokenRefreshIfExpiringAfter := now.Add(r.skipTokenRefreshIfExpiringAfter())
		if expiration.After(skipTokenRefreshIfExpiringAfter) {
			log.V(3).Info("Token needs no refresh", "tokenExpiresInSeconds", expiration.Sub(now).Seconds())
			return ctrl.Result{
				RequeueAfter: r.tokenCheckRefreshOrRotationInterval(),
			}, nil
		}
	}

	// Extend TTL for existing token
	newExpiration := time.Now().UTC().Add(r.TokenTTL).Format(time.RFC3339)
	secret.Data[bootstrapapi.BootstrapTokenExpirationKey] = []byte(newExpiration)
	log.Info("Refreshing token until the infrastructure has a chance to consume it", "oldExpiration", secretExpiration, "newExpiration", newExpiration)
	err = remoteClient.Update(ctx, secret)
	if err != nil {
		if apierrors.IsNotFound(err) && scope.ConfigOwner.IsMachinePool() {
			log.Info("Bootstrap token secret not found, triggering creation of new token")
			config.Spec.JoinConfiguration.Discovery.BootstrapToken.Token = ""
			return r.recreateBootstrapToken(ctx, config, scope, remoteClient)
		}
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to refresh bootstrap token")
	}
	return ctrl.Result{
		RequeueAfter: r.tokenCheckRefreshOrRotationInterval(),
	}, nil
}

func (r *Reconciler) recreateBootstrapToken(ctx context.Context, config *bootstrapv1.KubeadmConfig, scope *Scope, remoteClient client.Client) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	token, err := createToken(ctx, remoteClient, r.TokenTTL)
	if err != nil {
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to create new bootstrap token")
	}

	config.Spec.JoinConfiguration.Discovery.BootstrapToken.Token = token
	log.V(3).Info("Altering JoinConfiguration.Discovery.BootstrapToken.Token")

	// Update the bootstrap data
	return r.joinWorker(ctx, scope)
}

func (r *Reconciler) rotateMachinePoolBootstrapToken(ctx context.Context, config *bootstrapv1.KubeadmConfig, cluster *clusterv1.Cluster, scope *Scope) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	token := config.Spec.JoinConfiguration.Discovery.BootstrapToken.Token

	// Short circuit the rotate operation if the connection to the workload cluster is not available.
	if res, wait := r.waitForConnection(ctx, scope.Cluster); wait {
		r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, waitForConnectionKey(config, "RotateToken"), "Waiting for connection to rotate the bootstrap token for kubeadm join")
		return res, nil
	}
	r.logRateLimiter.Forget(waitForConnectionKey(config, "RotateToken"))

	remoteClient, err := r.ClusterCache.GetClient(ctx, util.ObjectKey(cluster))
	if err != nil {
		return ctrl.Result{}, err
	}

	shouldRotate, err := shouldRotate(ctx, remoteClient, token, r.TokenTTL)
	if err != nil {
		return ctrl.Result{}, err
	}
	if shouldRotate {
		log.Info("Creating new bootstrap token, the existing one should be rotated")
		return r.recreateBootstrapToken(ctx, config, scope, remoteClient)
	}
	return ctrl.Result{
		RequeueAfter: r.tokenCheckRefreshOrRotationInterval(),
	}, nil
}

func (r *Reconciler) handleClusterNotInitialized(ctx context.Context, scope *Scope) (_ ctrl.Result, reterr error) {
	// initialize the DataSecretAvailableCondition if missing.
	// this is required in order to avoid the condition's LastTransitionTime to flicker in case of errors surfacing
	// using the DataSecretGeneratedFailedReason
	if !conditions.Has(scope.Config, bootstrapv1.KubeadmConfigDataSecretAvailableCondition) {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.DataSecretAvailableV1Beta1Condition, clusterv1.WaitingForControlPlaneAvailableV1Beta1Reason, clusterv1.ConditionSeverityInfo, "")
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
			Message: "Waiting for Cluster control plane to be initialized",
		})
	}

	// if it's NOT a control plane machine, requeue
	if !scope.ConfigOwner.IsControlPlaneMachine() {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	machine := &clusterv1.Machine{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(scope.ConfigOwner.Object, machine); err != nil {
		return ctrl.Result{}, pkgerrors.Wrapf(err, "cannot convert %s to Machine", scope.ConfigOwner.GetKind())
	}

	// acquire the init lock so that only the first machine configured
	// as control plane get processed here
	// if not the first, requeue
	if !r.KubeadmInitLock.Lock(ctx, scope.Cluster, machine) {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	defer func() {
		if reterr != nil {
			if !r.KubeadmInitLock.Unlock(ctx, scope.Cluster) {
				reterr = kerrors.NewAggregate([]error{reterr, pkgerrors.New("failed to unlock the kubeadm init lock")})
			}
		}
	}()

	scope.Info("Creating BootstrapData for the first control plane")

	// Nb. in this case JoinConfiguration should not be defined by users, but in case of misconfigurations, CABPK simply ignore it

	// get both of ClusterConfiguration and InitConfiguration strings to pass to the cloud init control plane generator
	// kubeadm allows one of these values to be empty; CABPK replace missing values with an empty config, so the cloud init generation
	// should not handle special cases.

	kubernetesVersion := scope.ConfigOwner.KubernetesVersion()
	parsedVersion, err := semver.ParseTolerant(kubernetesVersion)
	if err != nil {
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to parse kubernetes version %q", kubernetesVersion)
	}

	additionalData := r.computeClusterConfigurationAndAdditionalData(scope.Cluster, machine, &scope.Config.Spec.ClusterConfiguration, &scope.Config.Spec.InitConfiguration)

	clusterdata, err := kubeadmtypes.MarshalClusterConfigurationForVersion(&scope.Config.Spec.ClusterConfiguration, parsedVersion, additionalData)
	if err != nil {
		scope.Error(err, "Failed to marshal cluster configuration")
		return ctrl.Result{}, err
	}

	initdata, err := kubeadmtypes.MarshalInitConfigurationForVersion(&scope.Config.Spec.InitConfiguration, parsedVersion)
	if err != nil {
		scope.Error(err, "Failed to marshal init configuration")
		return ctrl.Result{}, err
	}

	certificates := secret.NewCertificatesForInitialControlPlane(&scope.Config.Spec.ClusterConfiguration)

	// If the Cluster does not have a ControlPlane reference look up and generate the certificates.
	// Otherwise rely on certificates generated by the ControlPlane controller.
	// Note: A cluster does not have a ControlPlane reference when using standalone CP machines.
	if !scope.Cluster.Spec.ControlPlaneRef.IsDefined() {
		err = certificates.LookupOrGenerateCached(
			ctx,
			r.SecretCachingClient,
			r.Client,
			util.ObjectKey(scope.Cluster),
			*metav1.NewControllerRef(scope.Config, bootstrapv1.GroupVersion.WithKind("KubeadmConfig")))
	} else {
		err = certificates.LookupCached(ctx,
			r.SecretCachingClient,
			r.Client,
			util.ObjectKey(scope.Cluster))
	}
	if err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.CertificatesAvailableV1Beta1Condition, bootstrapv1.CertificatesGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  bootstrapv1.KubeadmConfigCertificatesAvailableInternalErrorReason,
			Message: "Please check controller logs for errors",
		})
		return ctrl.Result{}, err
	}

	v1beta1conditions.MarkTrue(scope.Config, bootstrapv1.CertificatesAvailableV1Beta1Condition)
	conditions.Set(scope.Config, metav1.Condition{
		Type:   bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: bootstrapv1.KubeadmConfigCertificatesAvailableReason,
	})

	verbosityFlag := ""
	if scope.Config.Spec.Verbosity != nil {
		verbosityFlag = fmt.Sprintf("--v %s", strconv.Itoa(int(*scope.Config.Spec.Verbosity)))
	}

	files, err := r.resolveFiles(ctx, scope.Config, scope.Cluster)
	if err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.DataSecretAvailableV1Beta1Condition, bootstrapv1.DataSecretGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
			Message: fmt.Sprintf("Failed to prepare spec.files: %v", err),
		})
		return ctrl.Result{}, err
	}

	users, err := r.resolveUsers(ctx, scope.Config)
	if err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.DataSecretAvailableV1Beta1Condition, bootstrapv1.DataSecretGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
			Message: "Failed to read password from secrets for spec.users",
		})
		return ctrl.Result{}, err
	}

	controlPlaneInput := &cloudinit.ControlPlaneInput{
		BaseUserData: cloudinit.BaseUserData{
			AdditionalFiles: files,
			NTP: func() *bootstrapv1.NTP {
				if scope.Config.Spec.NTP.IsDefined() {
					return &scope.Config.Spec.NTP
				}
				return nil
			}(),
			BootCommands:        scope.Config.Spec.BootCommands,
			PreKubeadmCommands:  scope.Config.Spec.PreKubeadmCommands,
			PostKubeadmCommands: scope.Config.Spec.PostKubeadmCommands,
			Users:               users,
			Mounts:              scope.Config.Spec.Mounts,
			DiskSetup: func() *bootstrapv1.DiskSetup {
				if scope.Config.Spec.DiskSetup.IsDefined() {
					return &scope.Config.Spec.DiskSetup
				}
				return nil
			}(),
			KubeadmVerbosity:  verbosityFlag,
			KubernetesVersion: parsedVersion,
		},
		InitConfiguration:    initdata,
		ClusterConfiguration: clusterdata,
		Certificates:         certificates,
	}

	var bootstrapInitData []byte
	switch scope.Config.Spec.Format {
	case bootstrapv1.Ignition:
		bootstrapInitData, _, err = ignition.NewInitControlPlane(&ignition.ControlPlaneInput{
			ControlPlaneInput: controlPlaneInput,
			Ignition:          &scope.Config.Spec.Ignition,
		})
	default:
		bootstrapInitData, err = cloudinit.NewInitControlPlane(controlPlaneInput)
	}

	if err != nil {
		scope.Error(err, "Failed to generate user data for bootstrap control plane")
		return ctrl.Result{}, err
	}

	if err := r.storeBootstrapData(ctx, scope, bootstrapInitData); err != nil {
		scope.Error(err, "Failed to store bootstrap data")
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *Reconciler) joinWorker(ctx context.Context, scope *Scope) (ctrl.Result, error) {
	scope.Info("Creating BootstrapData for the worker node")

	certificates := secret.NewCertificatesForWorker(scope.Config.Spec.JoinConfiguration.CACertPath)
	err := certificates.LookupCached(
		ctx,
		r.SecretCachingClient,
		r.Client,
		util.ObjectKey(scope.Cluster),
	)
	if err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.CertificatesAvailableV1Beta1Condition, bootstrapv1.CertificatesCorruptedV1Beta1Reason, clusterv1.ConditionSeverityError, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  bootstrapv1.KubeadmConfigCertificatesAvailableInternalErrorReason,
			Message: "Please check controller logs for errors",
		})
		return ctrl.Result{}, err
	}
	if err := certificates.EnsureAllExist(); err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.CertificatesAvailableV1Beta1Condition, bootstrapv1.CertificatesCorruptedV1Beta1Reason, clusterv1.ConditionSeverityError, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  bootstrapv1.KubeadmConfigCertificatesAvailableInternalErrorReason,
			Message: "Please check controller logs for errors",
		})
		return ctrl.Result{}, err
	}
	v1beta1conditions.MarkTrue(scope.Config, bootstrapv1.CertificatesAvailableV1Beta1Condition)
	conditions.Set(scope.Config, metav1.Condition{
		Type:   bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: bootstrapv1.KubeadmConfigCertificatesAvailableReason,
	})

	// Ensure that joinConfiguration.Discovery is properly set for joining node on the current cluster.
	if res, err := r.reconcileDiscovery(ctx, scope.Cluster, scope.Config, certificates); err != nil {
		return ctrl.Result{}, err
	} else if !res.IsZero() {
		return res, nil
	}

	// The joining Machine's Kubernetes version selects the kubeadm JoinConfiguration API version (the YAML
	// schema). The control plane version is intentionally NOT used here: a newer kubeadm binary can consume a
	// JoinConfiguration written for an older (worst case n-3) kubeadm API version, and kubeadm rarely drops API
	// versions. The control plane version is instead surfaced to operators via the .controlPlane.version
	// template variable in spec.files (see resolveFiles / getControlPlaneVersion).
	parsedVersion, err := semver.ParseTolerant(scope.ConfigOwner.KubernetesVersion())
	if err != nil {
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to parse kubernetes version %q", scope.ConfigOwner.KubernetesVersion())
	}

	// Add the node uninitialized taint to the list of taints.
	// DeepCopy the JoinConfiguration to prevent updating the actual KubeadmConfig.
	// Do not modify the KubeadmConfig in etcd as this is a temporary taint that will be dropped after the node
	// is initialized by ClusterAPI.
	joinConfiguration := scope.Config.Spec.JoinConfiguration.DeepCopy()
	if !taints.HasTaint(ptr.Deref(joinConfiguration.NodeRegistration.Taints, []corev1.Taint{}), clusterv1.NodeUninitializedTaint) {
		joinConfiguration.NodeRegistration.Taints = new(append(ptr.Deref(joinConfiguration.NodeRegistration.Taints, []corev1.Taint{}), clusterv1.NodeUninitializedTaint))
	}

	// NOTE: It is not required to provide in input ClusterConfiguration because only clusterConfiguration.APIServer.TimeoutForControlPlane
	// has been migrated to JoinConfiguration in the kubeadm v1beta4 API version, and this field does not apply to workers.
	joinData, err := kubeadmtypes.MarshalJoinConfigurationForVersion(joinConfiguration, parsedVersion)
	if err != nil {
		scope.Error(err, "Failed to marshal join configuration")
		return ctrl.Result{}, err
	}

	if scope.Config.Spec.JoinConfiguration.ControlPlane != nil {
		return ctrl.Result{}, pkgerrors.New("Machine is a Worker, but JoinConfiguration.ControlPlane is set in the KubeadmConfig object")
	}

	verbosityFlag := ""
	if scope.Config.Spec.Verbosity != nil {
		verbosityFlag = fmt.Sprintf("--v %s", strconv.Itoa(int(*scope.Config.Spec.Verbosity)))
	}

	files, err := r.resolveFiles(ctx, scope.Config, scope.Cluster)
	if err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.DataSecretAvailableV1Beta1Condition, bootstrapv1.DataSecretGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
			Message: fmt.Sprintf("Failed to prepare spec.files: %v", err),
		})
		return ctrl.Result{}, err
	}

	users, err := r.resolveUsers(ctx, scope.Config)
	if err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.DataSecretAvailableV1Beta1Condition, bootstrapv1.DataSecretGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
			Message: "Failed to read password from secrets for spec.users",
		})
		return ctrl.Result{}, err
	}

	if discoveryFile := scope.Config.Spec.JoinConfiguration.Discovery.File; discoveryFile.KubeConfig.IsDefined() {
		kubeconfig, err := r.resolveDiscoveryKubeConfig(discoveryFile)
		if err != nil {
			v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.DataSecretAvailableV1Beta1Condition, bootstrapv1.DataSecretGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
			conditions.Set(scope.Config, metav1.Condition{
				Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
				Status:  metav1.ConditionFalse,
				Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
				Message: "Failed to create kubeconfig for spec.joinConfiguration.discovery.file",
			})
			return ctrl.Result{}, err
		}
		files = append(files, *kubeconfig)
	}

	nodeInput := &cloudinit.NodeInput{
		BaseUserData: cloudinit.BaseUserData{
			AdditionalFiles: files,
			NTP: func() *bootstrapv1.NTP {
				if scope.Config.Spec.NTP.IsDefined() {
					return &scope.Config.Spec.NTP
				}
				return nil
			}(),
			BootCommands:        scope.Config.Spec.BootCommands,
			PreKubeadmCommands:  scope.Config.Spec.PreKubeadmCommands,
			PostKubeadmCommands: scope.Config.Spec.PostKubeadmCommands,
			Users:               users,
			Mounts:              scope.Config.Spec.Mounts,
			DiskSetup: func() *bootstrapv1.DiskSetup {
				if scope.Config.Spec.DiskSetup.IsDefined() {
					return &scope.Config.Spec.DiskSetup
				}
				return nil
			}(),
			KubeadmVerbosity:  verbosityFlag,
			KubernetesVersion: parsedVersion,
		},
		JoinConfiguration: joinData,
	}

	var bootstrapJoinData []byte
	switch scope.Config.Spec.Format {
	case bootstrapv1.Ignition:
		bootstrapJoinData, _, err = ignition.NewNode(&ignition.NodeInput{
			NodeInput: nodeInput,
			Ignition:  &scope.Config.Spec.Ignition,
		})
	default:
		bootstrapJoinData, err = cloudinit.NewNode(nodeInput)
	}

	if err != nil {
		scope.Error(err, "Failed to create a worker join configuration")
		return ctrl.Result{}, err
	}

	if err := r.storeBootstrapData(ctx, scope, bootstrapJoinData); err != nil {
		scope.Error(err, "Failed to store bootstrap data")
		return ctrl.Result{}, err
	}

	// Ensure reconciling this object again so we keep refreshing the bootstrap token until it is consumed
	return ctrl.Result{RequeueAfter: r.tokenCheckRefreshOrRotationInterval()}, nil
}

// getControlPlaneVersion returns the control plane version from the cluster's ControlPlaneRef,
// e.g. KubeadmControlPlane.spec.version. Returns ("", nil) if the cluster has no ControlPlaneRef or the referenced
// control plane does not expose spec.version (ErrFieldNotFound or unset). Returns an error if the control plane
// object cannot be fetched or if the version field cannot be read for any other reason.
//
// This is the single source for the "controlPlane.version" template variable rendered into spec.files entries
// with contentFormat "Template". It does not influence the kubeadm JoinConfiguration API version, which is
// selected from the joining Machine's own Kubernetes version.
func (r *Reconciler) getControlPlaneVersion(ctx context.Context, cluster *clusterv1.Cluster) (string, error) {
	if cluster == nil || !cluster.Spec.ControlPlaneRef.IsDefined() {
		return "", nil
	}
	controlPlane, err := external.GetObjectFromContractVersionedRef(ctx, r.APIReader, cluster.Spec.ControlPlaneRef, cluster.Namespace)
	if err != nil {
		return "", pkgerrors.Wrap(err, "failed to read control plane version")
	}
	cpVersion, err := contract.ControlPlane().Version().Get(controlPlane)
	if err != nil {
		if pkgerrors.Is(err, contract.ErrFieldNotFound) {
			return "", nil
		}
		return "", pkgerrors.Wrap(err, "failed to read control plane version")
	}
	if cpVersion == nil {
		return "", nil
	}
	return *cpVersion, nil
}

func (r *Reconciler) joinControlplane(ctx context.Context, scope *Scope) (ctrl.Result, error) {
	scope.Info("Creating BootstrapData for the joining control plane")

	if !scope.ConfigOwner.IsControlPlaneMachine() {
		return ctrl.Result{}, fmt.Errorf("%s is not a valid control plane kind, only Machine is supported", scope.ConfigOwner.GetKind())
	}

	if scope.Config.Spec.JoinConfiguration.ControlPlane == nil {
		scope.Config.Spec.JoinConfiguration.ControlPlane = &bootstrapv1.JoinControlPlane{}
	}

	certificates := secret.NewControlPlaneJoinCerts(&scope.Config.Spec.ClusterConfiguration)
	err := certificates.LookupCached(
		ctx,
		r.SecretCachingClient,
		r.Client,
		util.ObjectKey(scope.Cluster),
	)
	if err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.CertificatesAvailableV1Beta1Condition, bootstrapv1.CertificatesCorruptedV1Beta1Reason, clusterv1.ConditionSeverityError, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  bootstrapv1.KubeadmConfigCertificatesAvailableInternalErrorReason,
			Message: "Please check controller logs for errors",
		})
		return ctrl.Result{}, err
	}
	if err := certificates.EnsureAllExist(); err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.CertificatesAvailableV1Beta1Condition, bootstrapv1.CertificatesCorruptedV1Beta1Reason, clusterv1.ConditionSeverityError, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  bootstrapv1.KubeadmConfigCertificatesAvailableInternalErrorReason,
			Message: "Please check controller logs for errors",
		})
		return ctrl.Result{}, err
	}

	v1beta1conditions.MarkTrue(scope.Config, bootstrapv1.CertificatesAvailableV1Beta1Condition)
	conditions.Set(scope.Config, metav1.Condition{
		Type:   bootstrapv1.KubeadmConfigCertificatesAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: bootstrapv1.KubeadmConfigCertificatesAvailableReason,
	})

	// Ensure that joinConfiguration.Discovery is properly set for joining node on the current cluster.
	if res, err := r.reconcileDiscovery(ctx, scope.Cluster, scope.Config, certificates); err != nil {
		return ctrl.Result{}, err
	} else if !res.IsZero() {
		return res, nil
	}

	kubernetesVersion := scope.ConfigOwner.KubernetesVersion()
	parsedVersion, err := semver.ParseTolerant(kubernetesVersion)
	if err != nil {
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to parse kubernetes version %q", kubernetesVersion)
	}

	joinData, err := kubeadmtypes.MarshalJoinConfigurationForVersion(&scope.Config.Spec.JoinConfiguration, parsedVersion)
	if err != nil {
		scope.Error(err, "Failed to marshal join configuration")
		return ctrl.Result{}, err
	}

	verbosityFlag := ""
	if scope.Config.Spec.Verbosity != nil {
		verbosityFlag = fmt.Sprintf("--v %s", strconv.Itoa(int(*scope.Config.Spec.Verbosity)))
	}

	files, err := r.resolveFiles(ctx, scope.Config, scope.Cluster)
	if err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.DataSecretAvailableV1Beta1Condition, bootstrapv1.DataSecretGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
			Message: fmt.Sprintf("Failed to prepare spec.files: %v", err),
		})
		return ctrl.Result{}, err
	}

	users, err := r.resolveUsers(ctx, scope.Config)
	if err != nil {
		v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.DataSecretAvailableV1Beta1Condition, bootstrapv1.DataSecretGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.Set(scope.Config, metav1.Condition{
			Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
			Message: "Failed to read password from secrets for spec.users",
		})
		return ctrl.Result{}, err
	}

	if discoveryFile := scope.Config.Spec.JoinConfiguration.Discovery.File; discoveryFile.KubeConfig.IsDefined() {
		kubeconfig, err := r.resolveDiscoveryKubeConfig(discoveryFile)
		if err != nil {
			v1beta1conditions.MarkFalse(scope.Config, bootstrapv1.DataSecretAvailableV1Beta1Condition, bootstrapv1.DataSecretGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
			conditions.Set(scope.Config, metav1.Condition{
				Type:    bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
				Status:  metav1.ConditionFalse,
				Reason:  bootstrapv1.KubeadmConfigDataSecretNotAvailableReason,
				Message: "Failed to create kubeconfig for spec.joinConfiguration.discovery.file",
			})
			return ctrl.Result{}, err
		}
		files = append(files, *kubeconfig)
	}

	controlPlaneJoinInput := &cloudinit.ControlPlaneJoinInput{
		JoinConfiguration: joinData,
		Certificates:      certificates,
		BaseUserData: cloudinit.BaseUserData{
			AdditionalFiles: files,
			NTP: func() *bootstrapv1.NTP {
				if scope.Config.Spec.NTP.IsDefined() {
					return &scope.Config.Spec.NTP
				}
				return nil
			}(),
			BootCommands:        scope.Config.Spec.BootCommands,
			PreKubeadmCommands:  scope.Config.Spec.PreKubeadmCommands,
			PostKubeadmCommands: scope.Config.Spec.PostKubeadmCommands,
			Users:               users,
			Mounts:              scope.Config.Spec.Mounts,
			DiskSetup: func() *bootstrapv1.DiskSetup {
				if scope.Config.Spec.DiskSetup.IsDefined() {
					return &scope.Config.Spec.DiskSetup
				}
				return nil
			}(),
			KubeadmVerbosity:  verbosityFlag,
			KubernetesVersion: parsedVersion,
		},
	}

	var bootstrapJoinData []byte
	switch scope.Config.Spec.Format {
	case bootstrapv1.Ignition:
		bootstrapJoinData, _, err = ignition.NewJoinControlPlane(&ignition.ControlPlaneJoinInput{
			ControlPlaneJoinInput: controlPlaneJoinInput,
			Ignition:              &scope.Config.Spec.Ignition,
		})
	default:
		bootstrapJoinData, err = cloudinit.NewJoinControlPlane(controlPlaneJoinInput)
	}

	if err != nil {
		scope.Error(err, "Failed to create a control plane join configuration")
		return ctrl.Result{}, err
	}

	if err := r.storeBootstrapData(ctx, scope, bootstrapJoinData); err != nil {
		scope.Error(err, "Failed to store bootstrap data")
		return ctrl.Result{}, err
	}

	// Ensure reconciling this object again so we keep refreshing the bootstrap token until it is consumed
	return ctrl.Result{RequeueAfter: r.tokenCheckRefreshOrRotationInterval()}, nil
}

// resolveFiles maps .Spec.Files into cloudinit.Files, resolving any object references and rendering
// template content. The control plane version used by templates is read from the cluster's ControlPlaneRef
// via getControlPlaneVersion, so callers do not need to compute it: there is one place where the
// "controlPlane.version" template variable is sourced.
//
// The .controlPlane key is omitted from the template data when the cluster has no control plane reference
// or the referenced object does not expose spec.version; authors of contentFormat "Template" files are
// responsible for handling that case (e.g. with {{ if .controlPlane }}).
func (r *Reconciler) resolveFiles(ctx context.Context, cfg *bootstrapv1.KubeadmConfig, cluster *clusterv1.Cluster) ([]bootstrapv1.File, error) {
	collected := make([]bootstrapv1.File, 0, len(cfg.Spec.Files))
	for i := range cfg.Spec.Files {
		in := cfg.Spec.Files[i]
		if in.ContentFrom.IsDefined() {
			data, err := r.resolveSecretFileContent(ctx, cfg.Namespace, in)
			if err != nil {
				return nil, pkgerrors.Wrapf(err, "failed to resolve file source")
			}
			in.ContentFrom = bootstrapv1.FileSource{}
			in.Content = string(data)
		}
		collected = append(collected, in)
	}

	// Only templates need the control plane version, and CABPK's RBAC can read only KubeadmControlPlane objects.
	if !slices.ContainsFunc(collected, func(f bootstrapv1.File) bool { return f.ContentFormat == bootstrapv1.FileContentFormatTemplate }) {
		return collected, nil
	}

	cpVersion, err := r.getControlPlaneVersion(ctx, cluster)
	if err != nil {
		return nil, err
	}
	if cpVersion != "" {
		// Normalize to a fully qualified, "v"-prefixed semver (e.g. "1.35" -> "v1.35.0") so the
		// .controlPlane.version template variable is consistent with the version field on the Cluster object
		// and with CAPI builtin variables. This also validates that the control plane version is valid semver.
		parsed, perr := semver.ParseTolerant(cpVersion)
		if perr != nil {
			return nil, pkgerrors.Wrapf(perr, "failed to parse control plane version %q for template data", cpVersion)
		}
		cpVersion = "v" + parsed.String()
	}

	rendered, err := renderTemplates(collected, templateData(cpVersion))
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to render templates")
	}
	return rendered, nil
}

// resolveSecretFileContent returns file content fetched from a referenced secret object.
func (r *Reconciler) resolveSecretFileContent(ctx context.Context, ns string, source bootstrapv1.File) ([]byte, error) {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: ns, Name: source.ContentFrom.Secret.Name}
	if err := r.Client.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, pkgerrors.Wrapf(err, "secret not found: %s", key)
		}
		return nil, pkgerrors.Wrapf(err, "failed to retrieve Secret %q", key)
	}
	data, ok := secret.Data[source.ContentFrom.Secret.Key]
	if !ok {
		return nil, pkgerrors.Errorf("secret references non-existent secret key: %q", source.ContentFrom.Secret.Key)
	}
	return data, nil
}

// resolveUsers maps .Spec.Users into cloudinit.Users, resolving any object references
// along the way.
func (r *Reconciler) resolveUsers(ctx context.Context, cfg *bootstrapv1.KubeadmConfig) ([]bootstrapv1.User, error) {
	collected := make([]bootstrapv1.User, 0, len(cfg.Spec.Users))

	for i := range cfg.Spec.Users {
		in := cfg.Spec.Users[i]
		if in.PasswdFrom.IsDefined() {
			data, err := r.resolveSecretPasswordContent(ctx, cfg.Namespace, in)
			if err != nil {
				return nil, pkgerrors.Wrapf(err, "failed to resolve passwd source")
			}
			in.PasswdFrom = bootstrapv1.PasswdSource{}
			passwdContent := string(data)
			in.Passwd = passwdContent
		}
		collected = append(collected, in)
	}

	return collected, nil
}

func (r *Reconciler) resolveDiscoveryKubeConfig(cfg bootstrapv1.FileDiscovery) (*bootstrapv1.File, error) {
	cluster := clientcmdv1.Cluster{
		Server:                   cfg.KubeConfig.Cluster.Server,
		TLSServerName:            cfg.KubeConfig.Cluster.TLSServerName,
		InsecureSkipTLSVerify:    ptr.Deref(cfg.KubeConfig.Cluster.InsecureSkipTLSVerify, false),
		CertificateAuthorityData: cfg.KubeConfig.Cluster.CertificateAuthorityData,
		ProxyURL:                 cfg.KubeConfig.Cluster.ProxyURL,
	}
	user := clientcmdv1.AuthInfo{}
	if cfg.KubeConfig.User.AuthProvider.IsDefined() {
		user.AuthProvider = &clientcmdv1.AuthProviderConfig{
			Name:   cfg.KubeConfig.User.AuthProvider.Name,
			Config: cfg.KubeConfig.User.AuthProvider.Config,
		}
	}
	if cfg.KubeConfig.User.Exec.IsDefined() {
		apiVersion := cfg.KubeConfig.User.Exec.APIVersion
		if apiVersion == "" {
			apiVersion = "client.authentication.k8s.io/v1"
		}
		user.Exec = &clientcmdv1.ExecConfig{
			Command:            cfg.KubeConfig.User.Exec.Command,
			Args:               cfg.KubeConfig.User.Exec.Args,
			APIVersion:         apiVersion,
			ProvideClusterInfo: ptr.Deref(cfg.KubeConfig.User.Exec.ProvideClusterInfo, false),
			InteractiveMode:    "Never",
		}
		for _, env := range cfg.KubeConfig.User.Exec.Env {
			user.Exec.Env = append(user.Exec.Env, clientcmdv1.ExecEnvVar{Name: env.Name, Value: env.Value})
		}
	}
	kubeconfig := clientcmdv1.Config{
		CurrentContext: "default",
		Contexts: []clientcmdv1.NamedContext{
			{
				Name: "default",
				Context: clientcmdv1.Context{
					Cluster:  "default",
					AuthInfo: "default",
				},
			},
		},
		Clusters:  []clientcmdv1.NamedCluster{{Name: "default", Cluster: cluster}},
		AuthInfos: []clientcmdv1.NamedAuthInfo{{Name: "default", AuthInfo: user}},
	}

	b, err := yaml.Marshal(kubeconfig)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to marshal kubeconfig from JoinConfiguration.Discovery.File.KubeConfig")
	}
	return &bootstrapv1.File{
		Path:        cfg.KubeConfigPath,
		Owner:       "root:root",
		Permissions: "0640",
		Content:     string(b),
	}, nil
}

// resolveSecretPasswordContent returns passwd fetched from a referenced secret object.
func (r *Reconciler) resolveSecretPasswordContent(ctx context.Context, ns string, source bootstrapv1.User) ([]byte, error) {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: ns, Name: source.PasswdFrom.Secret.Name}
	if err := r.Client.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, pkgerrors.Wrapf(err, "secret not found: %s", key)
		}
		return nil, pkgerrors.Wrapf(err, "failed to retrieve Secret %q", key)
	}
	data, ok := secret.Data[source.PasswdFrom.Secret.Key]
	if !ok {
		return nil, pkgerrors.Errorf("secret references non-existent secret key: %q", source.PasswdFrom.Secret.Key)
	}
	return data, nil
}

// skipTokenRefreshIfExpiringAfter returns a duration. If the token's expiry timestamp is after
// `now + skipTokenRefreshIfExpiringAfter()`, it does not yet need a refresh.
func (r *Reconciler) skipTokenRefreshIfExpiringAfter() time.Duration {
	// Choose according to how often reconciliation is "woken up" by `tokenCheckRefreshOrRotationInterval`.
	// Reconciliation should get triggered at least two times, i.e. have two chances to refresh the token (in case of
	// one temporary failure), while the token is not refreshed.
	return r.TokenTTL * 5 / 6
}

// tokenCheckRefreshOrRotationInterval defines when to trigger a reconciliation loop again to refresh or rotate a token.
func (r *Reconciler) tokenCheckRefreshOrRotationInterval() time.Duration {
	// This interval defines how often the reconciler should get triggered.
	//
	// `r.TokenTTL / 3` means reconciliation gets triggered at least 3 times within the expiry time of the token. The
	// third call may be too late, so the first/second call have a chance to extend the expiry (refresh/rotate),
	// allowing for one temporary failure.
	//
	// Related to `skipTokenRefreshIfExpiringAfter` and also token rotation (which is different from refreshing).
	return r.TokenTTL / 3
}

// ClusterToKubeadmConfigs is a handler.ToRequestsFunc to be used to enqueue
// requests for reconciliation of KubeadmConfigs.
func (r *Reconciler) ClusterToKubeadmConfigs(ctx context.Context, o client.Object) []ctrl.Request {
	result := []ctrl.Request{}

	c, ok := o.(*clusterv1.Cluster)
	if !ok {
		panic(fmt.Sprintf("Expected a Cluster but got a %T", o))
	}

	selectors := []client.ListOption{
		client.InNamespace(c.Namespace),
		client.MatchingLabels{
			clusterv1.ClusterNameLabel: c.Name,
		},
	}

	machineList := &clusterv1.MachineList{}
	if err := r.Client.List(ctx, machineList, selectors...); err != nil {
		return nil
	}

	for _, m := range machineList.Items {
		if m.Spec.Bootstrap.ConfigRef.IsDefined() &&
			m.Spec.Bootstrap.ConfigRef.GroupKind() == bootstrapv1.GroupVersion.WithKind("KubeadmConfig").GroupKind() {
			name := client.ObjectKey{Namespace: m.Namespace, Name: m.Spec.Bootstrap.ConfigRef.Name}
			result = append(result, ctrl.Request{NamespacedName: name})
		}
	}

	if features.Gates.Enabled(features.MachinePool) {
		machinePoolList := &clusterv1.MachinePoolList{}
		if err := r.Client.List(ctx, machinePoolList, selectors...); err != nil {
			return nil
		}

		for _, mp := range machinePoolList.Items {
			if mp.Spec.Template.Spec.Bootstrap.ConfigRef.IsDefined() &&
				mp.Spec.Template.Spec.Bootstrap.ConfigRef.GroupKind() == bootstrapv1.GroupVersion.WithKind("KubeadmConfig").GroupKind() {
				name := client.ObjectKey{Namespace: mp.Namespace, Name: mp.Spec.Template.Spec.Bootstrap.ConfigRef.Name}
				result = append(result, ctrl.Request{NamespacedName: name})
			}
		}
	}

	return result
}

// MachineToBootstrapMapFunc is a handler.ToRequestsFunc to be used to enqueue
// request for reconciliation of KubeadmConfig.
func (r *Reconciler) MachineToBootstrapMapFunc(_ context.Context, o client.Object) []ctrl.Request {
	m, ok := o.(*clusterv1.Machine)
	if !ok {
		panic(fmt.Sprintf("Expected a Machine but got a %T", o))
	}

	result := []ctrl.Request{}
	if m.Spec.Bootstrap.ConfigRef.IsDefined() && m.Spec.Bootstrap.ConfigRef.GroupKind() == bootstrapv1.GroupVersion.WithKind("KubeadmConfig").GroupKind() {
		name := client.ObjectKey{Namespace: m.Namespace, Name: m.Spec.Bootstrap.ConfigRef.Name}
		result = append(result, ctrl.Request{NamespacedName: name})
	}
	return result
}

// MachinePoolToBootstrapMapFunc is a handler.ToRequestsFunc to be used to enqueue
// request for reconciliation of KubeadmConfig.
func (r *Reconciler) MachinePoolToBootstrapMapFunc(_ context.Context, o client.Object) []ctrl.Request {
	m, ok := o.(*clusterv1.MachinePool)
	if !ok {
		panic(fmt.Sprintf("Expected a MachinePool but got a %T", o))
	}

	result := []ctrl.Request{}
	configRef := m.Spec.Template.Spec.Bootstrap.ConfigRef
	if configRef.IsDefined() && configRef.GroupKind() == bootstrapv1.GroupVersion.WithKind("KubeadmConfig").GroupKind() {
		name := client.ObjectKey{Namespace: m.Namespace, Name: configRef.Name}
		result = append(result, ctrl.Request{NamespacedName: name})
	}
	return result
}

// reconcileDiscovery ensures that config.JoinConfiguration.Discovery is properly set for the joining node.
// The implementation func respect user provided discovery configurations, but in case some of them are missing, a valid BootstrapToken object
// is automatically injected into config.JoinConfiguration.Discovery.
// This allows to simplify configuration UX, by providing the option to delegate to CABPK the configuration of kubeadm join discovery.
func (r *Reconciler) reconcileDiscovery(ctx context.Context, cluster *clusterv1.Cluster, config *bootstrapv1.KubeadmConfig, certificates secret.Certificates) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	// if config already contains a file discovery configuration, respect it without further validations
	if config.Spec.JoinConfiguration.Discovery.File.IsDefined() {
		return r.reconcileDiscoveryFile(ctx, cluster, config, certificates)
	}

	// Otherwise it is necessary to ensure token discovery is properly configured

	// If we have to update any discovery fields we directly patch the KubeadmConfig here, requeue and defer
	// the next reconcile until the cache is up-to-date. So the next reconcile will observe all fields set.
	// This avoids a race condition where we would create another token in the next reconcile because of a stale cache.
	// For more details, see: https://github.com/kubernetes-sigs/cluster-api/issues/12253#issuecomment-3571962010

	// Note: Using DeepCopy to avoid writing back to the config during Patch which would add resourceVersion,
	// managedFields etc. and then leads to issues with the patchHelper that is called in defer in Reconcile.
	// Also By making all changes here on a copy of config the patchHelper won't detect any spec changes and won't
	// issue redundant spec patches.
	config = config.DeepCopy()
	original := config.DeepCopy()

	var updated bool

	// calculate the ca cert hashes if they are not already set
	if len(config.Spec.JoinConfiguration.Discovery.BootstrapToken.CACertHashes) == 0 {
		clusterCACertificate := certificates.GetByPurpose(secret.ClusterCA)
		if clusterCACertificate == nil {
			return ctrl.Result{}, errors.New("failed to generate Cluster CA certificate hashes: failed to get cluster CA")
		}
		hashes, err := clusterCACertificate.Hashes()
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to generate Cluster CA certificate hashes: %w", err)
		}
		config.Spec.JoinConfiguration.Discovery.BootstrapToken.CACertHashes = hashes
		updated = true
	}
	// If the BootstrapToken does not contain any CACertHashes then force skip CA Verification
	if len(config.Spec.JoinConfiguration.Discovery.BootstrapToken.CACertHashes) == 0 {
		log.Info("No CAs were provided. Falling back to insecure discover method by skipping CA Cert validation")
		config.Spec.JoinConfiguration.Discovery.BootstrapToken.UnsafeSkipCAVerification = new(true)
		updated = true
	}

	// if BootstrapToken already contains an APIServerEndpoint, respect it; otherwise inject the APIServerEndpoint endpoint defined in cluster status
	if apiServerEndpoint := config.Spec.JoinConfiguration.Discovery.BootstrapToken.APIServerEndpoint; apiServerEndpoint == "" {
		if !cluster.Spec.ControlPlaneEndpoint.IsValid() {
			log.V(1).Info("Waiting for Cluster Controller to set Cluster.Spec.ControlPlaneEndpoint")
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}

		apiServerEndpoint = cluster.Spec.ControlPlaneEndpoint.String()
		config.Spec.JoinConfiguration.Discovery.BootstrapToken.APIServerEndpoint = apiServerEndpoint
		log.V(3).Info("Altering JoinConfiguration.Discovery.BootstrapToken.APIServerEndpoint", "apiServerEndpoint", apiServerEndpoint)
		updated = true
	}

	// if BootstrapToken already contains a token, respect it; otherwise create a new bootstrap token for the node to join
	if config.Spec.JoinConfiguration.Discovery.BootstrapToken.Token == "" {
		remoteClient, err := r.ClusterCache.GetClient(ctx, util.ObjectKey(cluster))
		if err != nil {
			return ctrl.Result{}, err
		}

		token, err := createToken(ctx, remoteClient, r.TokenTTL)
		if err != nil {
			return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to create new bootstrap token")
		}

		config.Spec.JoinConfiguration.Discovery.BootstrapToken.Token = token
		log.V(3).Info("Altering JoinConfiguration.Discovery.BootstrapToken.Token")
		updated = true
	}

	if updated {
		if err := r.Client.Patch(ctx, config, client.MergeFrom(original)); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to patch KubeadmConfig to set discovery fields: %w", err)
		}
		r.controller.DeferNextReconcileUntilCacheUpToDate(config, capicontrollerutil.StructuredObject(bootstrapv1.GroupVersion, "KubeadmConfig"), config.ResourceVersion)
		return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
	}

	return ctrl.Result{}, nil
}

func (r *Reconciler) reconcileDiscoveryFile(ctx context.Context, cluster *clusterv1.Cluster, config *bootstrapv1.KubeadmConfig, certificates secret.Certificates) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	cfg := &config.Spec.JoinConfiguration.Discovery.File.KubeConfig
	if !cfg.IsDefined() {
		// Nothing else to do.
		return ctrl.Result{}, nil
	}

	if cfg.Cluster.Server == "" {
		if !cluster.Spec.ControlPlaneEndpoint.IsValid() {
			log.V(1).Info("Waiting for Cluster Controller to set Cluster.Spec.ControlPlaneEndpoint")
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		cfg.Cluster.Server = fmt.Sprintf("https://%s", cluster.Spec.ControlPlaneEndpoint.String())
		log.V(3).Info("Altering JoinConfiguration.Discovery.File.KubeConfig.Cluster.Server", "server", cfg.Cluster.Server)
	}

	if len(cfg.Cluster.CertificateAuthorityData) == 0 {
		clusterCA := certificates.GetByPurpose(secret.ClusterCA)
		if clusterCA == nil || clusterCA.KeyPair == nil {
			err := errors.New("failed to retrieve Cluster CA")
			log.Error(err, "Unable to set Cluster CA for Discovery.File.KubeConfig")
			return ctrl.Result{}, err
		}
		cfg.Cluster.CertificateAuthorityData = clusterCA.KeyPair.Cert
		log.V(3).Info("Altering JoinConfiguration.Discovery.File.KubeConfig.Cluster.CertificateAuthorityData")
	}

	return ctrl.Result{}, nil
}

// computeClusterConfigurationAndAdditionalData computes additional data that must go in kubeadm's ClusterConfiguration, but exists
// in different Cluster API objects, like e.g. the Cluster object.
func (r *Reconciler) computeClusterConfigurationAndAdditionalData(cluster *clusterv1.Cluster, machine *clusterv1.Machine, clusterConfiguration *bootstrapv1.ClusterConfiguration, initConfiguration *bootstrapv1.InitConfiguration) *upstream.AdditionalData {
	data := &upstream.AdditionalData{}

	// If there is no ControlPlaneEndpoint defined in ClusterConfiguration but
	// there is a ControlPlaneEndpoint defined at Cluster level (e.g. the load balancer endpoint),
	// then use Cluster's ControlPlaneEndpoint as a control plane endpoint for the Kubernetes cluster.
	if clusterConfiguration.ControlPlaneEndpoint == "" && cluster.Spec.ControlPlaneEndpoint.IsValid() {
		clusterConfiguration.ControlPlaneEndpoint = cluster.Spec.ControlPlaneEndpoint.String()
	}

	// Use Cluster.Name
	data.ClusterName = new(cluster.Name)

	// Use ClusterNetwork settings, if defined
	if cluster.Spec.ClusterNetwork.ServiceDomain != "" {
		data.DNSDomain = new(cluster.Spec.ClusterNetwork.ServiceDomain)
	}
	if len(cluster.Spec.ClusterNetwork.Services.CIDRBlocks) > 0 {
		data.ServiceSubnet = new(cluster.Spec.ClusterNetwork.Services.String())
	}
	if len(cluster.Spec.ClusterNetwork.Pods.CIDRBlocks) > 0 {
		data.PodSubnet = new(cluster.Spec.ClusterNetwork.Pods.String())
	}

	// Use Version from machine, if defined
	if machine.Spec.Version != "" {
		data.KubernetesVersion = new(machine.Spec.Version)
	}

	// Use ControlPlaneComponentHealthCheckSeconds from init configuration
	// Note. initConfiguration.Timeouts.ControlPlaneComponentHealthCheckSeconds in v1beta3 kubeadm's API
	// was part of ClusterConfiguration, so we have to bring it back as additional data.
	if initConfiguration.Timeouts.ControlPlaneComponentHealthCheckSeconds != nil {
		data.ControlPlaneComponentHealthCheckSeconds = initConfiguration.Timeouts.ControlPlaneComponentHealthCheckSeconds
	}

	return data
}

// storeBootstrapData creates a new secret with the data passed in as input,
// sets the reference in the configuration status and ready to true.
func (r *Reconciler) storeBootstrapData(ctx context.Context, scope *Scope, data []byte) error {
	log := ctrl.LoggerFrom(ctx)

	format := scope.Config.Spec.Format
	if format == "" {
		format = bootstrapv1.CloudConfig
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      scope.Config.Name,
			Namespace: scope.Config.Namespace,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: scope.Cluster.Name,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: bootstrapv1.GroupVersion.String(),
					Kind:       "KubeadmConfig",
					Name:       scope.Config.Name,
					UID:        scope.Config.UID,
					Controller: new(true),
				},
			},
		},
		Data: map[string][]byte{
			"value":  data,
			"format": []byte(format),
		},
		Type: clusterv1.ClusterSecretType,
	}

	// as secret creation and scope.Config status patch are not atomic operations
	// it is possible that secret creation happens but the config.Status patches are not applied
	if err := r.Client.Create(ctx, secret); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return pkgerrors.Wrapf(err, "failed to create bootstrap data secret for KubeadmConfig %s/%s", scope.Config.Namespace, scope.Config.Name)
		}
		log.Info("Bootstrap data secret for KubeadmConfig already exists, updating", "Secret", klog.KObj(secret))
		if err := r.Client.Update(ctx, secret); err != nil {
			return pkgerrors.Wrapf(err, "failed to update bootstrap data secret for KubeadmConfig %s/%s", scope.Config.Namespace, scope.Config.Name)
		}
	}
	scope.Config.Status.DataSecretName = secret.Name
	scope.Config.Status.Initialization.DataSecretCreated = new(true)
	v1beta1conditions.MarkTrue(scope.Config, bootstrapv1.DataSecretAvailableV1Beta1Condition)
	conditions.Set(scope.Config, metav1.Condition{
		Type:   bootstrapv1.KubeadmConfigDataSecretAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: bootstrapv1.KubeadmConfigDataSecretAvailableReason,
	})
	return nil
}

// ensureBootstrapSecretOwnersRef ensures the bootstrap secret has the KubeadmConfig as a controller OwnerReference.
func (r *Reconciler) ensureBootstrapSecretOwnersRef(ctx context.Context, scope *Scope) error {
	secret := &corev1.Secret{}
	err := r.SecretCachingClient.Get(ctx, client.ObjectKey{Namespace: scope.Config.Namespace, Name: scope.Config.Name}, secret)
	if err != nil {
		// If the secret has not been created yet return early.
		if apierrors.IsNotFound(err) {
			return nil
		}
		return pkgerrors.Wrapf(err, "failed to add KubeadmConfig %s as ownerReference to bootstrap Secret %s", scope.Config.GetName(), secret.GetName())
	}

	configRef := metav1.OwnerReference{
		APIVersion: bootstrapv1.GroupVersion.String(),
		Kind:       "KubeadmConfig",
		UID:        scope.Config.UID,
		Name:       scope.Config.Name,
		Controller: new(true),
	}

	// No op if ownership is already set and up to date.
	if util.HasExactOwnerRef(secret.OwnerReferences, configRef) {
		return nil
	}

	// If there are unexpected controller OwnerReferences, report an error.
	original := secret.DeepCopy()
	if c := metav1.GetControllerOf(secret); c != nil && c.Kind != configRef.Kind {
		return pkgerrors.Errorf("could not add KubeadmConfig %s as ownerReference to bootstrap Secret %s, it is already controlled by %s %s", scope.Config.GetName(), secret.GetName(), c.Kind, c.Name)
	}

	secret.SetOwnerReferences(util.EnsureOwnerRef(secret.GetOwnerReferences(), configRef))
	if err := r.Client.Patch(ctx, secret, client.MergeFrom(original)); err != nil {
		return pkgerrors.Wrapf(err, "could not add KubeadmConfig %s as ownerReference to bootstrap Secret %s", scope.Config.GetName(), secret.GetName())
	}
	return nil
}
