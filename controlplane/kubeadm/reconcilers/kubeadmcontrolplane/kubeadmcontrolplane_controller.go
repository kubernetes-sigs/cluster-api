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

package kubeadmcontrolplane

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/blang/semver/v4"
	pkgerrors "github.com/pkg/errors"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	controlplanev1 "sigs.k8s.io/cluster-api/api/controlplane/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/controlplane/kubeadm/pkg"
	"sigs.k8s.io/cluster-api/controlplane/kubeadm/pkg/etcd"
	coreadmission "sigs.k8s.io/cluster-api/core/webhooks/admission"
	"sigs.k8s.io/cluster-api/internal/util/inplace"
	"sigs.k8s.io/cluster-api/internal/util/ssa"
	"sigs.k8s.io/cluster-api/pkg/dynamiccache"
	"sigs.k8s.io/cluster-api/pkg/features"
	runtimeclient "sigs.k8s.io/cluster-api/pkg/runtimesdk/client"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/cache"
	"sigs.k8s.io/cluster-api/util/collections"
	"sigs.k8s.io/cluster-api/util/conditions"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	capicontrollerutil "sigs.k8s.io/cluster-api/util/controller"
	"sigs.k8s.io/cluster-api/util/finalizers"
	logutil "sigs.k8s.io/cluster-api/util/log"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/cluster-api/util/predicates"
	"sigs.k8s.io/cluster-api/util/secret"
	"sigs.k8s.io/cluster-api/util/version"
)

const (
	kcpManagerName          = "capi-kubeadmcontrolplane"
	kcpMetadataManagerName  = "capi-kubeadmcontrolplane-metadata"
	kubeadmControlPlaneKind = "KubeadmControlPlane"

	// etcdMemberStartupGracePeriod is the maximum time KCP waits for an etcd
	// member to get its name after the kubelet registers a new Node.
	etcdMemberStartupGracePeriod = 20 * time.Second

	// logRateLimitInterval is the interval at which log lines repeated on every reconcile while waiting for something are logged.
	logRateLimitInterval = time.Minute

	// connectionNotEstablishedYetReason, healthProbesFailingReason and connectionDownReason are the reasons why KCP
	// is waiting for the connection to the workload cluster; they are used as values of waitingForConnectionKey.
	connectionNotEstablishedYetReason = "ConnectionNotEstablishedYet"
	healthProbesFailingReason         = "HealthProbesFailing"
	connectionDownReason              = "ConnectionDown"
)

var machineGR = schema.GroupResource{
	Group:    clusterv1.GroupVersion.Group,
	Resource: "machines",
}

// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io;bootstrap.cluster.x-k8s.io;controlplane.cluster.x-k8s.io,resources=*,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;clusters/status,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines;machines/status,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machinepools,verbs=get;list;watch
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch

// Reconciler reconciles a KubeadmControlPlane object.
type Reconciler struct {
	Client                          client.Client
	APIReader                       client.Reader
	SecretCachingClient             client.Client
	machineClientWithDeleteResponse capicontrollerutil.ClientWithDeleteResponse
	RuntimeClient                   runtimeclient.Client
	controller                      capicontrollerutil.Controller
	recorder                        record.EventRecorder
	ClusterCache                    clustercache.ClusterCache
	DynamicCache                    dynamiccache.DynamicCache
	canUpdateMachineCache           cache.Cache[CanUpdateMachineCacheEntry]
	logRateLimiter                  *logutil.Limiter

	EtcdDialTimeout time.Duration
	EtcdCallTimeout time.Duration
	EtcdLogger      *zap.Logger

	// WatchFilterValue is the label value used to filter events prior to reconciliation.
	WatchFilterValue string

	RemoteConnectionGracePeriod time.Duration
	RemoteConditionsGracePeriod time.Duration

	managementCluster pkg.ManagementCluster
	ssaCache          ssa.Cache

	// Only used for testing.
	overrideScaleUpControlPlaneFunc    func(ctx context.Context, controlPlane *pkg.ControlPlane) (ctrl.Result, error)
	overrideScaleDownControlPlaneFunc  func(ctx context.Context, controlPlane *pkg.ControlPlane, machineToDelete *clusterv1.Machine) (ctrl.Result, error)
	overridePreflightChecksFunc        func(ctx context.Context, controlPlane *pkg.ControlPlane, excludeFor ...*clusterv1.Machine) preflightChecksResult
	overrideCanUpdateMachineFunc       func(ctx context.Context, machine *clusterv1.Machine, machineUpToDateResult pkg.UpToDateResult) (canUpdateMachineResult, error)
	overrideCanExtensionsUpdateMachine func(ctx context.Context, machine *clusterv1.Machine, machineUpToDateResult pkg.UpToDateResult, extensionHandlers []string) (canUpdateMachineResult, error)
	overrideTriggerInPlaceUpdate       func(ctx context.Context, controlPlane *pkg.ControlPlane, machine *clusterv1.Machine, machineUpToDateResult pkg.UpToDateResult, affectsAvailability bool) error
	overrideNowFunc                    func() time.Time
	// Note: This field is only used for unit tests that use fake client because the fake client does not properly set resourceVersion
	//       on BootstrapConfig/InfraMachine after ssa.Patch and then ssa.RemoveManagedFieldsForLabelsAndAnnotations would fail.
	disableRemoveManagedFieldsForLabelsAndAnnotations bool
}

// now returns the current time. It can be overridden for unit tests via overrideNowFunc.
func (r *Reconciler) now() time.Time {
	if r.overrideNowFunc != nil {
		return r.overrideNowFunc()
	}
	return time.Now()
}

// SetupWithManager sets up the reconciler with the Manager.
func (r *Reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, options controller.Options) error {
	if r.Client == nil || r.SecretCachingClient == nil || r.ClusterCache == nil ||
		r.EtcdDialTimeout == time.Duration(0) || r.EtcdCallTimeout == time.Duration(0) ||
		r.RemoteConnectionGracePeriod == time.Duration(0) || r.RemoteConditionsGracePeriod < 2*time.Minute {
		// A minimum of 2m is enforced to ensure the ClusterCache always drops the connection before the grace period is reached.
		// In the worst case the ClusterCache will take FailureThreshold x (Interval + Timeout) = 5x(10s+5s) = 75s to drop a
		// connection. There might be some additional delays in health checking under high load. So we use 2m as a minimum
		// to have some buffer.
		return pkgerrors.New("Client, SecretCachingClient and ClusterCache must not be nil and " +
			"EtcdDialTimeout and EtcdCallTimeout must not be 0 and " +
			"RemoteConnectionGracePeriod must not be 0 and " +
			"RemoteConditionsGracePeriod must not be < 2m")
	}
	if features.Gates.Enabled(features.InPlaceUpdates) && r.RuntimeClient == nil {
		return pkgerrors.New("RuntimeClient must not be nil when InPlaceUpdates feature gate is enabled")
	}

	predicateLog := ctrl.LoggerFrom(ctx).WithValues("controller", "kubeadmcontrolplane")
	clusterToKubeadmControlPlane := util.ClusterToControlPlaneMapFunc(controlplanev1.GroupVersion.WithKind(kubeadmControlPlaneKind).GroupKind())
	c, err := capicontrollerutil.NewControllerManagedBy(mgr, predicateLog).
		For(&controlplanev1.KubeadmControlPlane{}).
		Owns(&clusterv1.Machine{}).
		WithOptions(options).
		WithEventFilter(predicates.ResourceHasFilterLabel(mgr.GetScheme(), predicateLog, r.WatchFilterValue)).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(clusterToKubeadmControlPlane),
			predicates.ResourceHasFilterLabel(mgr.GetScheme(), predicateLog, r.WatchFilterValue),
			predicates.Any(mgr.GetScheme(), predicateLog,
				predicates.ClusterPausedTransitionsOrInfrastructureProvisioned(mgr.GetScheme(), predicateLog),
				predicates.ClusterTopologyVersionChanged(mgr.GetScheme(), predicateLog),
			),
		).
		WatchesRawSource(r.ClusterCache.GetClusterSource("kubeadmcontrolplane", clusterToKubeadmControlPlane,
			clustercache.WatchForProbeFailure(r.RemoteConnectionGracePeriod),
			clustercache.WatchForProbeFailure(r.RemoteConditionsGracePeriod),
		)).
		Build(ctx, r)
	if err != nil {
		return pkgerrors.Wrap(err, "failed setting up with a controller manager")
	}

	r.machineClientWithDeleteResponse, err = capicontrollerutil.NewClientWithDeleteResponse(&clusterv1.Machine{}, machineGR,
		mgr.GetScheme(), mgr.GetConfig(), mgr.GetHTTPClient())
	if err != nil {
		return pkgerrors.Wrap(err, "failed setting up with a controller manager")
	}
	r.logRateLimiter = logutil.New(ctx)
	r.canUpdateMachineCache = cache.New[CanUpdateMachineCacheEntry](ctx, 30*time.Minute)
	r.controller = c
	r.recorder = mgr.GetEventRecorderFor("kubeadmcontrolplane-controller")
	r.ssaCache = ssa.NewCache("kubeadmcontrolplane")

	if r.managementCluster == nil {
		r.managementCluster = &pkg.Management{
			Client:              r.Client,
			SecretCachingClient: r.SecretCachingClient,
			ClusterCache:        r.ClusterCache,
			EtcdDialTimeout:     r.EtcdDialTimeout,
			EtcdCallTimeout:     r.EtcdCallTimeout,
			EtcdLogger:          r.EtcdLogger,
			ClientCertCache:     cache.New[pkg.ClientCertEntry](ctx, 24*time.Hour),
		}
	}

	return nil
}

// Reconcile reconciles the passed in object.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, reterr error) {
	reconcileStartTime := metav1.Now()
	log := ctrl.LoggerFrom(ctx)

	// Fetch the KubeadmControlPlane instance.
	kcp := &controlplanev1.KubeadmControlPlane{}
	if err := r.Client.Get(ctx, req.NamespacedName, kcp); err != nil {
		if apierrors.IsNotFound(err) {
			r.controller.ClearConsistencyStore(req.NamespacedName, "")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Fetch the Cluster.
	cluster, err := util.GetOwnerCluster(ctx, r.Client, kcp.ObjectMeta)
	if err != nil {
		// It should be an issue to be investigated if the controller get the NotFound status.
		// So, it should return the error.
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to retrieve owner Cluster")
	}
	if cluster == nil {
		log.Info("Cluster Controller has not yet set OwnerRef")
		return ctrl.Result{}, nil
	}

	log = log.WithValues("Cluster", klog.KObj(cluster))
	ctx = ctrl.LoggerInto(ctx, log)

	// Add finalizer first if not set to avoid the race condition between init and delete.
	if finalizerAdded, err := finalizers.EnsureFinalizer(ctx, r.Client, kcp, controlplanev1.KubeadmControlPlaneFinalizer); err != nil || finalizerAdded {
		return ctrl.Result{}, err
	}

	// Initialize the patch helper.
	patchHelper, err := patch.NewHelper(kcp, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	if isPaused, requeue, err := paused.EnsurePausedCondition(ctx, r.Client, cluster, kcp); err != nil || isPaused || requeue {
		return ctrl.Result{}, err
	}

	// Initialize the control plane scope; this includes also checking for orphan machines and
	// adopt them if necessary.
	controlPlane, adoptableMachineFound, err := r.initControlPlaneScope(ctx, reconcileStartTime, cluster, kcp)
	if err != nil {
		return ctrl.Result{}, err
	}
	if adoptableMachineFound {
		// if there are no errors but at least one CP machine has been adopted, then requeue and
		// wait for the update event for the ownership to be set.
		return ctrl.Result{}, nil
	}

	defer func() {
		// Always attempt to update status.
		if err := r.updateStatus(ctx, controlPlane); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, pkgerrors.WithMessage(err, "failed to update KubeadmControlPlane status")})
		}

		if err := r.updateV1Beta1Status(ctx, controlPlane); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, pkgerrors.WithMessage(err, "failed to update KubeadmControlPlane deprecated v1beta1 status")})
		}

		// Always attempt to Patch the KubeadmControlPlane object and status after each reconciliation.
		patchOpts := []patch.Option{}
		if reterr == nil {
			patchOpts = append(patchOpts, patch.WithStatusObservedGeneration{})
		}
		if err := patchKubeadmControlPlane(ctx, patchHelper, kcp, patchOpts...); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, pkgerrors.Wrap(err, "failed to patch KubeadmControlPlane")})
		}

		// Only requeue if there is no error, Requeue or RequeueAfter and the object does not have a deletion timestamp.
		// Note: Also do not requeue if waiting for the connection to the workload cluster, because the controller will get
		// an event as soon as the connection is created; otherwise e.g. ControlPlaneComponentsHealthy, which keeps the last
		// known status while the connection is down, would lead to requeue every 20s for the entire duration of the outage.
		if reterr == nil && res.IsZero() && kcp.DeletionTimestamp.IsZero() && !controlPlane.PreflightCheckResults.WaitingForConnection {
			// Make KCP requeue in case node status is not ready, so we can check for node status without waiting for a full
			// resync (by default 10 minutes).
			// The alternative solution would be to watch the control plane nodes in the Cluster - similar to how the
			// MachineSet and MachineHealthCheck controllers watch the nodes under their control.
			if !ptr.Deref(kcp.Status.Initialization.ControlPlaneInitialized, false) {
				res = ctrl.Result{RequeueAfter: 20 * time.Second}
			}

			// Make KCP requeue if ControlPlaneComponentsHealthyCondition is false so we can check for control plane component
			// status without waiting for a full resync (by default 10 minutes).
			// Otherwise this condition can lead to a delay in provisioning MachineDeployments when MachineSet preflight checks are enabled.
			// The alternative solution to this requeue would be watching the relevant pods inside each workload cluster which would be very expensive.
			if conditions.IsFalse(kcp, controlplanev1.KubeadmControlPlaneControlPlaneComponentsHealthyCondition) {
				res = ctrl.Result{RequeueAfter: 20 * time.Second}
			}
		}
	}()

	if !kcp.DeletionTimestamp.IsZero() {
		// Handle deletion reconciliation loop.
		return r.reconcileDelete(ctx, controlPlane)
	}

	// Handle normal reconciliation loop.
	return r.reconcile(ctx, controlPlane)
}

// initControlPlaneScope initializes the control plane scope; this includes also checking for orphan machines and
// adopt them if necessary.
// The func also returns a boolean indicating if adoptableMachine have been found and processed, but this doesn't imply those machines
// have been actually adopted).
func (r *Reconciler) initControlPlaneScope(ctx context.Context, reconcileStartTime metav1.Time, cluster *clusterv1.Cluster, kcp *controlplanev1.KubeadmControlPlane) (*pkg.ControlPlane, bool, error) {
	log := ctrl.LoggerFrom(ctx)

	// Return early if the cluster is not yet in a state where control plane machines exists
	if !ptr.Deref(cluster.Status.Initialization.InfrastructureProvisioned, false) || !cluster.Spec.ControlPlaneEndpoint.IsValid() {
		controlPlane, err := pkg.NewControlPlane(ctx, reconcileStartTime, r.managementCluster, r.DynamicCache, r.Client, cluster, kcp, collections.Machines{})
		if err != nil {
			log.Error(err, "Failed to initialize control plane scope")
			return nil, false, err
		}
		return controlPlane, false, nil
	}

	// Read control plane machines
	controlPlaneMachines, err := r.managementCluster.GetControlPlaneMachinesForCluster(ctx, cluster)
	if err != nil {
		log.Error(err, "Failed to retrieve control plane machines for cluster")
		return nil, false, err
	}

	// If we are not deleting the CP, adopt stand alone CP machines if any
	adoptableMachines := controlPlaneMachines.Filter(collections.AdoptableControlPlaneMachines(cluster.Name))
	if kcp.DeletionTimestamp.IsZero() && len(adoptableMachines) > 0 {
		return nil, true, r.adoptMachines(ctx, kcp, adoptableMachines, cluster)
	}

	ownedMachines := controlPlaneMachines.Filter(collections.OwnedMachines(kcp, controlplanev1.GroupVersion.WithKind("KubeadmControlPlane").GroupKind()))
	if kcp.DeletionTimestamp.IsZero() && len(ownedMachines) != len(controlPlaneMachines) {
		err := pkgerrors.New("not all control plane machines are owned by this KubeadmControlPlane, refusing to operate in mixed management mode")
		log.Error(err, "KCP cannot reconcile")
		return nil, false, err
	}

	controlPlane, err := pkg.NewControlPlane(ctx, reconcileStartTime, r.managementCluster, r.DynamicCache, r.Client, cluster, kcp, ownedMachines)
	if err != nil {
		log.Error(err, "Failed to initialize control plane scope")
		return nil, false, err
	}
	return controlPlane, false, nil
}

func patchKubeadmControlPlane(ctx context.Context, patchHelper *patch.Helper, kcp *controlplanev1.KubeadmControlPlane, options ...patch.Option) error {
	// Always update the readyCondition by summarizing the state of other conditions.
	v1beta1conditions.SetSummary(kcp,
		v1beta1conditions.WithConditions(
			controlplanev1.MachinesCreatedV1Beta1Condition,
			controlplanev1.MachinesSpecUpToDateV1Beta1Condition,
			controlplanev1.ResizedV1Beta1Condition,
			controlplanev1.MachinesReadyV1Beta1Condition,
			controlplanev1.AvailableV1Beta1Condition,
			controlplanev1.CertificatesAvailableV1Beta1Condition,
		),
	)

	// Patch the object, ignoring conflicts on the conditions owned by this controller.
	// Also, if requested, we are adding additional options like e.g. Patch ObservedGeneration when issuing the
	// patch at the end of the reconcile loop.
	options = append(options,
		patch.WithOwnedV1Beta1Conditions{Conditions: []clusterv1.ConditionType{
			controlplanev1.MachinesCreatedV1Beta1Condition,
			clusterv1.ReadyV1Beta1Condition,
			controlplanev1.MachinesSpecUpToDateV1Beta1Condition,
			controlplanev1.ResizedV1Beta1Condition,
			controlplanev1.MachinesReadyV1Beta1Condition,
			controlplanev1.AvailableV1Beta1Condition,
			controlplanev1.CertificatesAvailableV1Beta1Condition,
		}},
		patch.WithOwnedConditions{Conditions: []string{
			clusterv1.PausedCondition,
			controlplanev1.KubeadmControlPlaneAvailableCondition,
			controlplanev1.KubeadmControlPlaneInitializedCondition,
			controlplanev1.KubeadmControlPlaneCertificatesAvailableCondition,
			controlplanev1.KubeadmControlPlaneEtcdClusterHealthyCondition,
			controlplanev1.KubeadmControlPlaneControlPlaneComponentsHealthyCondition,
			controlplanev1.KubeadmControlPlaneMachinesReadyCondition,
			controlplanev1.KubeadmControlPlaneMachinesUpToDateCondition,
			controlplanev1.KubeadmControlPlaneRollingOutCondition,
			controlplanev1.KubeadmControlPlaneScalingUpCondition,
			controlplanev1.KubeadmControlPlaneScalingDownCondition,
			controlplanev1.KubeadmControlPlaneRemediatingCondition,
			controlplanev1.KubeadmControlPlaneDeletingCondition,
		}},
	)

	return patchHelper.Patch(ctx, kcp, options...)
}

// reconcile handles KubeadmControlPlane reconciliation.
func (r *Reconciler) reconcile(ctx context.Context, controlPlane *pkg.ControlPlane) (res ctrl.Result, reterr error) {
	log := ctrl.LoggerFrom(ctx)

	// Note: Intentionally logging when KCP reconcile an object because it proved helpful during troubleshooting
	// when KCP experienced some deadlock in the past due to the number of remote connections.
	log.Info("Reconcile KubeadmControlPlane")

	// Make sure to reconcile the external infrastructure reference.
	if err := r.reconcileExternalReference(ctx, controlPlane); err != nil {
		return ctrl.Result{}, err
	}

	// Wait for the cluster infrastructure to be ready before creating machines
	if !ptr.Deref(controlPlane.Cluster.Status.Initialization.InfrastructureProvisioned, false) {
		// Note: in future we might want to move this inside reconcileControlPlaneAndMachinesConditions.
		conditions.Set(controlPlane.KCP, metav1.Condition{
			Type:    controlplanev1.KubeadmControlPlaneEtcdClusterHealthyCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  controlplanev1.KubeadmControlPlaneEtcdClusterInspectionFailedReason,
			Message: "Waiting for Cluster status.initialization.infrastructureProvisioned to be true",
		})

		conditions.Set(controlPlane.KCP, metav1.Condition{
			Type:    controlplanev1.KubeadmControlPlaneControlPlaneComponentsHealthyCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  controlplanev1.KubeadmControlPlaneControlPlaneComponentsInspectionFailedReason,
			Message: "Waiting for Cluster status.initialization.infrastructureProvisioned to be true",
		})

		log.Info("Cluster infrastructure is not ready yet")
		return ctrl.Result{}, nil
	}

	// Reconcile cluster certificates.
	if err := r.reconcileClusterCertificates(ctx, controlPlane); err != nil {
		return ctrl.Result{}, err
	}

	// If ControlPlaneEndpoint is not set, return early
	if !controlPlane.Cluster.Spec.ControlPlaneEndpoint.IsValid() {
		// Note: in future we might want to move this inside reconcileControlPlaneAndMachinesConditions.
		conditions.Set(controlPlane.KCP, metav1.Condition{
			Type:    controlplanev1.KubeadmControlPlaneEtcdClusterHealthyCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  controlplanev1.KubeadmControlPlaneEtcdClusterInspectionFailedReason,
			Message: "Waiting for Cluster spec.controlPlaneEndpoint to be set",
		})

		conditions.Set(controlPlane.KCP, metav1.Condition{
			Type:    controlplanev1.KubeadmControlPlaneControlPlaneComponentsHealthyCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  controlplanev1.KubeadmControlPlaneControlPlaneComponentsInspectionFailedReason,
			Message: "Waiting for Cluster spec.controlPlaneEndpoint to be set",
		})

		log.Info("Cluster does not yet have a ControlPlaneEndpoint defined")
		return ctrl.Result{}, nil
	}

	// Generate Cluster Kubeconfig if needed
	if result, err := r.reconcileKubeconfig(ctx, controlPlane); err != nil || !result.IsZero() {
		if err != nil {
			log.Error(err, "Failed to reconcile Kubeconfig")
		}
		return result, err
	}

	stopReconcile, err := r.syncMachines(ctx, controlPlane)
	if err != nil {
		// Note: If any of the calls got a NotFound error, it means that at least one Machine got deleted.
		// Let's return here so that the next Reconcile will get the updated list of Machines.
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil // Note: Requeue is not needed, changes to Machines trigger another reconcile.
		}
		return ctrl.Result{}, pkgerrors.Wrap(err, "failed to sync Machines")
	}
	if stopReconcile {
		// Explicitly requeue as we are not watching for changes to BootstrapConfig and InfraMachine objects.
		return ctrl.Result{RequeueAfter: 1 * time.Second}, nil // RequeueAfter should be at least 1s, because controller rate limiter is using 1s.
	}

	// Aggregate the operational state of all the machines; while aggregating we are adding the
	// source ref (reason@machine/name) so the problem can be easily tracked down to its source machine.
	v1beta1conditions.SetAggregate(controlPlane.KCP, controlplanev1.MachinesReadyV1Beta1Condition, controlPlane.Machines.ConditionGetters(), v1beta1conditions.AddSourceRef())

	// Updates conditions reporting the status of static pods and the status of the etcd cluster.
	// NOTE: Conditions reporting KCP operation progress like e.g. Resized or SpecUpToDate are inlined with the rest of the execution.
	waitingForConnectionReason, err := r.reconcileControlPlaneAndMachinesConditions(ctx, controlPlane)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Short circuit if the connection to the workload cluster is not available, because all the following operations
	// either require the connection (etcd members, pre-terminate hook, kube-proxy, CoreDNS, certificate expiries) or
	// rely on the status of etcd and of the control plane components, which can't be read (remediation, rollout, scale up/down,
	// in-place updates).
	// Note: Conditions on KCP and Machines keep the last known status, following the remote connection grace periods.
	if waitingForConnectionReason != "" {
		controlPlane.PreflightCheckResults.WaitingForConnection = true
		// Note: Deleting Machines are waiting for KCP to remove their etcd member and the pre-terminate hook, which requires the connection.
		// Note: Intentionally there is no timeout after which the etcd member is not removed, because KCP can't check
		// that the etcd cluster keeps quorum without the connection. KCP deletion is not affected, because reconcileDelete
		// removes the pre-terminate hook without removing etcd members.
		deletingMachineNames := controlPlane.DeletingMachines().Names()
		slices.Sort(deletingMachineNames)
		// Note: The reason and the deleting Machines are values of the key, so a change (e.g. when the remote conditions grace period
		// expires or a Machine starts deleting) is logged immediately.
		r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, waitingForConnectionKey(controlPlane.KCP, waitingForConnectionReason, deletingMachineNames),
			"Waiting for connection to the workload cluster", "reason", waitingForConnectionReason, "deletingMachines", strings.Join(deletingMachineNames, ","))

		// Note: Differently from other controllers, KCP waits for the connection as soon as health probes are failing, i.e.
		// also while the ClusterCache still has the connection (it drops it only after a few consecutive failures),
		// because calls to etcd would block until they time out and their errors can't be told apart from real problems.
		// When the connection is dropped, it is not required to requeue, because the controller will get an event as soon as
		// the connection is created again. Instead, if health probes recover before the connection is dropped there is no event,
		// so it is required to requeue.
		if r.ClusterCache.Connected(ctx, client.ObjectKeyFromObject(controlPlane.Cluster)) {
			return ctrl.Result{RequeueAfter: healthProbesFailingRequeueAfter}, nil
		}
		return ctrl.Result{}, nil
	}
	r.logRateLimiter.Forget(waitingForConnectionKey(controlPlane.KCP, "", nil))

	// Ensures the number of etcd members is in sync with the number of machines/nodes.
	if result, err := r.reconcileEtcdMembers(ctx, controlPlane); err != nil || !result.IsZero() {
		return result, err
	}

	// Handle machines in deletion phase; when drain and wait for volume detach completed, forward etcd leadership
	// and remove the etcd member, then unblock deletion.
	if result, err := r.reconcilePreTerminateHook(ctx, controlPlane); err != nil || !result.IsZero() {
		return result, err
	}

	// Complete triggering in-place update if necessary, for reentrancy if triggerInPlaceUpdate failed
	// when triggering the in-place update initially.
	if machines := controlPlane.MachinesToCompleteTriggerInPlaceUpdate(); len(machines) > 0 {
		_, machinesUpToDateResults := controlPlane.NotUpToDateMachines()
		for _, m := range machines {
			// Note: It does not matter what we use for affectsAvailability here as it is only used to set
			// the UpdateInProgressAnnotation annotation, but here this annotation is already set.
			if err := r.triggerInPlaceUpdate(ctx, controlPlane, m, machinesUpToDateResults[m.Name], true); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil // Note: Changes to Machines trigger another reconcile.
	}

	// Reconcile unhealthy machines by triggering deletion and requeue if it is considered safe to remediate,
	// otherwise continue with the other KCP operations.
	if result, err := r.reconcileUnhealthyMachines(ctx, controlPlane); err != nil || !result.IsZero() {
		return result, err
	}

	// Wait for in-place update to complete.
	// Note: If a Machine becomes unhealthy during in-place update reconcileUnhealthyMachines above remediates it.
	// Note: We have to wait here even if there are no more Machines that need rollout (in-place update in
	// progress is not counted as needs rollout).
	machinesToCompleteInPlaceUpdate := controlPlane.MachinesToCompleteInPlaceUpdate()

	for _, machine := range controlPlane.Machines {
		// Note: Forget is called for all the Machines without an in-place update in progress, so a following in-place update of the
		// same Machine is logged again at Info instead of being considered a repetition of the previous one.
		if !machinesToCompleteInPlaceUpdate.Has(machine) {
			r.logRateLimiter.Forget(waitingForInPlaceUpdateKey(controlPlane.KCP, machine))
		}
	}

	if machinesToCompleteInPlaceUpdate.Len() > 0 {
		for _, machine := range machinesToCompleteInPlaceUpdate {
			r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, waitingForInPlaceUpdateKey(controlPlane.KCP, machine), fmt.Sprintf("Waiting for in-place update of Machine %s to complete", machine.Name), "Machine", klog.KObj(machine))
		}
		return ctrl.Result{}, nil // Note: Changes to Machines trigger another reconcile.
	}

	// Control plane machines rollout due to configuration changes (e.g. upgrades) takes precedence over other operations.
	machinesNeedingRollout, machinesUpToDateResults := controlPlane.MachinesNeedingRollout()
	switch {
	case len(machinesNeedingRollout) > 0:
		machinesNeedingRolloutNames, allMessages := rolloutNamesAndMessages(machinesNeedingRollout, machinesUpToDateResults)

		// Note: The names of the Machines are values of the key, so a change of the list (e.g. after a Machine is rolled out) is logged immediately.
		r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, machinesNeedRolloutKey(controlPlane.KCP, machinesNeedingRolloutNames), fmt.Sprintf("Machines need rollout: %s", strings.Join(machinesNeedingRolloutNames, ",")), "reason", strings.Join(allMessages, "; "))
		v1beta1conditions.MarkFalse(controlPlane.KCP, controlplanev1.MachinesSpecUpToDateV1Beta1Condition, controlplanev1.RollingUpdateInProgressV1Beta1Reason, clusterv1.ConditionSeverityWarning, "Rolling %d replicas with outdated spec (%d replicas up to date)", len(machinesNeedingRollout), len(controlPlane.Machines)-len(machinesNeedingRollout))
		return r.updateControlPlane(ctx, controlPlane, machinesNeedingRollout, machinesUpToDateResults)
	default:
		r.logRateLimiter.Forget(machinesNeedRolloutKey(controlPlane.KCP, nil))
		// make sure last upgrade operation is marked as completed.
		// NOTE: we are checking the condition already exists in order to avoid to set this condition at the first
		// reconciliation/before a rolling upgrade actually starts.
		if v1beta1conditions.Has(controlPlane.KCP, controlplanev1.MachinesSpecUpToDateV1Beta1Condition) {
			v1beta1conditions.MarkTrue(controlPlane.KCP, controlplanev1.MachinesSpecUpToDateV1Beta1Condition)
		}
	}

	// If we've made it this far, we can assume that all ownedMachines are up to date
	numMachines := len(controlPlane.Machines)
	desiredReplicas := int(*controlPlane.KCP.Spec.Replicas)

	switch {
	// We are creating the first replica
	case numMachines < desiredReplicas && numMachines == 0:
		// Create new Machine w/ init
		log.V(4).Info(fmt.Sprintf("KubeadmControlPlane %s is initializing by creating 1 Machine", controlPlane.KCP.Name), "desiredReplicas", desiredReplicas, "replicas", numMachines)
		v1beta1conditions.MarkFalse(controlPlane.KCP, controlplanev1.AvailableV1Beta1Condition, controlplanev1.WaitingForKubeadmInitV1Beta1Reason, clusterv1.ConditionSeverityInfo, "")
		return r.initializeControlPlane(ctx, controlPlane)
	// We are scaling up
	case numMachines < desiredReplicas && numMachines > 0:
		// Create a new Machine w/ join
		log.V(4).Info(fmt.Sprintf("KubeadmControlPlane %s is scaling up to %d replicas by creating 1 Machine", controlPlane.KCP.Name, desiredReplicas), "desiredReplicas", desiredReplicas, "replicas", numMachines)
		return r.scaleUpControlPlane(ctx, controlPlane, true)
	// We are scaling down
	case numMachines > desiredReplicas:
		log.V(4).Info(fmt.Sprintf("KubeadmControlPlane %s is scaling down to %d replicas by deleting 1 Machine", controlPlane.KCP.Name, desiredReplicas), "desiredReplicas", desiredReplicas, "replicas", numMachines)
		// The last parameter (i.e. machines needing to be rolled out) should always be empty here.
		// Pick the Machine that we should scale down.
		machineToDelete, err := selectMachineForInPlaceUpdateOrScaleDown(ctx, controlPlane, collections.Machines{})
		if err != nil {
			return ctrl.Result{}, pkgerrors.Wrap(err, "failed to select machine for scale down")
		}
		return r.scaleDownControlPlane(ctx, controlPlane, machineToDelete, true)
	}

	// Get the workload cluster client.
	// Note: There could be no connection yet, e.g. while a control plane with a single replica is being provisioned: the
	// only Machine exists, so this point is reached before the API server is reachable. The following operations require
	// the connection, and they run when the controller gets the event for the connection being created.
	workloadCluster, connected, err := r.getWorkloadClusterIfConnected(ctx, controlPlane)
	if err != nil || !connected {
		return ctrl.Result{}, err
	}

	// Update kube-proxy daemonset.
	if err := workloadCluster.UpdateKubeProxyImageInfo(ctx, controlPlane.KCP); err != nil {
		log.Error(err, "Failed to update kube-proxy daemonset")
		return ctrl.Result{}, err
	}

	// Update CoreDNS deployment.
	if err := workloadCluster.UpdateCoreDNS(ctx, controlPlane.KCP); err != nil {
		return ctrl.Result{}, pkgerrors.Wrap(err, "failed to update CoreDNS deployment")
	}

	// Reconcile certificate expiry for Machines that don't have the expiry annotation on KubeadmConfig yet.
	// Note: This requires that all control plane machines are working. We moved this to the end of the reconcile
	// as nothing in the same reconcile depends on it and to ensure it doesn't block anything else,
	// especially MHC remediation and rollout of changes to recover the control plane.
	if err := r.reconcileCertificateExpiries(ctx, controlPlane); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func rolloutNamesAndMessages(machinesNeedingRollout collections.Machines, machinesUpToDateResults map[string]pkg.UpToDateResult) ([]string, []string) {
	// Note: Machines with the same reason are logged together to avoid repeating the same (potentially long) reason once per Machine.
	machineNamesByReason := map[string][]string{}
	machinesNeedingRolloutNames := make([]string, 0, machinesNeedingRollout.Len())
	for _, m := range machinesNeedingRollout {
		machinesNeedingRolloutNames = append(machinesNeedingRolloutNames, m.Name)
		reason := strings.Join(machinesUpToDateResults[m.Name].LogMessages, ", ")
		machineNamesByReason[reason] = append(machineNamesByReason[reason], m.Name)
	}
	slices.Sort(machinesNeedingRolloutNames)
	allMessages := make([]string, 0, len(machineNamesByReason))
	for reason, names := range machineNamesByReason {
		slices.Sort(names)
		allMessages = append(allMessages, fmt.Sprintf("Machines %s need rollout: %s", strings.Join(names, ","), reason))
	}
	slices.Sort(allMessages)
	return machinesNeedingRolloutNames, allMessages
}

// waitingForConnectionKey returns the key of the log lines about waiting for the connection to the workload cluster.
// Note: Forget drops all the values of the key, so it can be called with an empty reason and without deleting Machines.
func waitingForConnectionKey(kcp *controlplanev1.KubeadmControlPlane, reason string, deletingMachineNames []string) logutil.Key {
	return logutil.NewKey("WaitingForConnection", logutil.WithObjects(kcp), logutil.WithValues(append([]string{reason}, deletingMachineNames...)...))
}

func waitingForWorkloadClusterKey(kcp *controlplanev1.KubeadmControlPlane) logutil.Key {
	// Note: This must not use the scope of waitingForConnectionKey, which is forgotten on every reconcile that does not
	// wait for the connection, e.g. while the control plane is not initialized yet.
	return logutil.NewKey("WaitingForWorkloadCluster", logutil.WithObjects(kcp))
}

func waitingForInPlaceUpdateKey(kcp *controlplanev1.KubeadmControlPlane, m *clusterv1.Machine) logutil.Key {
	return logutil.NewKey("WaitingForInPlaceUpdate", logutil.WithObjects(kcp, m))
}

func machinesNeedRolloutKey(kcp *controlplanev1.KubeadmControlPlane, machinesNeedingRolloutNames []string) logutil.Key {
	return logutil.NewKey("MachinesNeedRollout", logutil.WithObjects(kcp), logutil.WithValues(machinesNeedingRolloutNames...))
}

// reconcileClusterCertificates ensures that all the cluster certificates exists and
// enforces all the expected owner ref on them.
func (r *Reconciler) reconcileClusterCertificates(ctx context.Context, controlPlane *pkg.ControlPlane) error {
	// Generate Cluster Certificates if needed
	// Note: KubeadmControlPlaneInitialized is used as a signal that certificates has been already used by a
	// control plane machine; after this moment, if certificates are missing this is considered an issue
	// and KCP should stop generating new certificates (certificate authorities re-generation is not supported).
	clusterConfiguration := controlPlane.KCP.Spec.KubeadmConfigSpec.ClusterConfiguration.DeepCopy()
	certificates := secret.NewCertificatesForInitialControlPlane(clusterConfiguration)
	controllerRef := metav1.NewControllerRef(controlPlane.KCP, controlplanev1.GroupVersion.WithKind(kubeadmControlPlaneKind))
	if !conditions.IsTrue(controlPlane.KCP, controlplanev1.KubeadmControlPlaneInitializedCondition) {
		if err := certificates.LookupOrGenerateCached(ctx, r.SecretCachingClient, r.Client, util.ObjectKey(controlPlane.Cluster), *controllerRef); err != nil {
			v1beta1conditions.MarkFalse(controlPlane.KCP, controlplanev1.CertificatesAvailableV1Beta1Condition, controlplanev1.CertificatesGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())

			conditions.Set(controlPlane.KCP, metav1.Condition{
				Type:    controlplanev1.KubeadmControlPlaneCertificatesAvailableCondition,
				Status:  metav1.ConditionUnknown,
				Reason:  controlplanev1.KubeadmControlPlaneCertificatesInternalErrorReason,
				Message: "Please check controller logs for errors",
			})
			return pkgerrors.Wrap(err, "error in look up or create cluster certificates")
		}
	} else {
		if err := certificates.LookupCached(ctx, r.SecretCachingClient, r.Client, util.ObjectKey(controlPlane.Cluster)); err != nil {
			v1beta1conditions.MarkFalse(controlPlane.KCP, controlplanev1.CertificatesAvailableV1Beta1Condition, controlplanev1.CertificatesGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())

			conditions.Set(controlPlane.KCP, metav1.Condition{
				Type:    controlplanev1.KubeadmControlPlaneCertificatesAvailableCondition,
				Status:  metav1.ConditionUnknown,
				Reason:  controlplanev1.KubeadmControlPlaneCertificatesInternalErrorReason,
				Message: "Please check controller logs for errors",
			})
			return pkgerrors.Wrap(err, "error in look up cluster certificates")
		}

		missingCertificates := []string{}
		for _, c := range certificates {
			if c.Secret == nil {
				missingCertificates = append(missingCertificates, string(c.Purpose))
			}
		}
		if len(missingCertificates) > 0 {
			msg := fmt.Sprintf("Cluster certificates for %s are not available, please check cluster certificate secrets", strings.Join(missingCertificates, ", "))
			if len(missingCertificates) == 1 {
				msg = fmt.Sprintf("Cluster certificate for %s is not available, please check cluster certificate secrets", missingCertificates[0])
			}

			// Note: we should not introduce new reasons for deprecated v1beta1 conditions, so using CertificatesGenerationFailedV1Beta1Reason + message.
			v1beta1conditions.MarkFalse(controlPlane.KCP, controlplanev1.CertificatesAvailableV1Beta1Condition, controlplanev1.CertificatesGenerationFailedV1Beta1Reason, clusterv1.ConditionSeverityError, "%s", msg)

			conditions.Set(controlPlane.KCP, metav1.Condition{
				Type:    controlplanev1.KubeadmControlPlaneCertificatesAvailableCondition,
				Status:  metav1.ConditionFalse,
				Reason:  controlplanev1.KubeadmControlPlaneCertificatesNotAvailableReason,
				Message: msg,
			})
			return nil
		}
	}

	if err := r.ensureCertificatesOwnerRef(ctx, certificates, *controllerRef); err != nil {
		conditions.Set(controlPlane.KCP, metav1.Condition{
			Type:    controlplanev1.KubeadmControlPlaneCertificatesAvailableCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  controlplanev1.KubeadmControlPlaneCertificatesInternalErrorReason,
			Message: "Please check controller logs for errors",
		})

		return pkgerrors.Wrap(err, "error in ensuring cluster certificates ownership")
	}

	v1beta1conditions.MarkTrue(controlPlane.KCP, controlplanev1.CertificatesAvailableV1Beta1Condition)

	conditions.Set(controlPlane.KCP, metav1.Condition{
		Type:   controlplanev1.KubeadmControlPlaneCertificatesAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: controlplanev1.KubeadmControlPlaneCertificatesAvailableReason,
	})
	return nil
}

// reconcileDelete handles KubeadmControlPlane deletion.
// The implementation does not take non-control plane workloads into consideration. This may or may not change in the future.
// Please see https://github.com/kubernetes-sigs/cluster-api/issues/2064.
func (r *Reconciler) reconcileDelete(ctx context.Context, controlPlane *pkg.ControlPlane) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, reconcileDeletionKey(controlPlane.KCP), "Reconcile KubeadmControlPlane deletion")

	// If no control plane machines remain, remove the finalizer
	if len(controlPlane.Machines) == 0 {
		r.logRateLimiter.Forget(reconcileDeletionKey(controlPlane.KCP))
		r.logRateLimiter.Forget(waitingForMachinesDeletionKey(controlPlane.KCP))
		controlPlane.DeletingReason = controlplanev1.KubeadmControlPlaneDeletingDeletionCompletedReason
		controlPlane.DeletingMessage = "Deletion completed"

		// Note: The KubeadmControlPlane is gone once the patch removing the finalizers succeeds; if the patch fails the next reconcile logs this line again.
		if controllerutil.ContainsFinalizer(controlPlane.KCP, controlplanev1.KubeadmControlPlaneFinalizer) {
			log.Info(fmt.Sprintf("KubeadmControlPlane %s deleted", controlPlane.KCP.Name), "duration", time.Since(controlPlane.KCP.DeletionTimestamp.Time).Truncate(time.Second/10))
		}
		r.controller.ClearConsistencyStore(client.ObjectKeyFromObject(controlPlane.KCP), controlPlane.KCP.UID)
		controllerutil.RemoveFinalizer(controlPlane.KCP, controlplanev1.KubeadmControlPlaneFinalizer)
		return ctrl.Result{}, nil
	}

	// Updates conditions reporting the status of static pods and the status of the etcd cluster.
	// NOTE: Ignoring failures given that we are deleting
	// Note: The waitingForConnectionReason is ignored, because the following operations only touch the management cluster.
	if _, err := r.reconcileControlPlaneAndMachinesConditions(ctx, controlPlane); err != nil {
		log.Error(err, "Failed to reconcile conditions")
	}

	// Aggregate the operational state of all the machines; while aggregating we are adding the
	// source ref (reason@machine/name) so the problem can be easily tracked down to its source machine.
	// However, during delete we are hiding the counter (1 of x) because it does not make sense given that
	// all the machines are deleted in parallel.
	v1beta1conditions.SetAggregate(controlPlane.KCP, controlplanev1.MachinesReadyV1Beta1Condition, controlPlane.Machines.ConditionGetters(), v1beta1conditions.AddSourceRef())

	// Gets all machines, not just control plane machines.
	allMachines, err := r.managementCluster.GetMachinesForCluster(ctx, controlPlane.Cluster)
	if err != nil {
		controlPlane.DeletingReason = controlplanev1.KubeadmControlPlaneDeletingInternalErrorReason
		controlPlane.DeletingMessage = "Please check controller logs for errors" //nolint:goconst // Not making this a constant for now
		return ctrl.Result{}, err
	}

	allMachinePools := &clusterv1.MachinePoolList{}
	// Get all machine pools.
	if features.Gates.Enabled(features.MachinePool) {
		allMachinePools, err = r.managementCluster.GetMachinePoolsForCluster(ctx, controlPlane.Cluster)
		if err != nil {
			controlPlane.DeletingReason = controlplanev1.KubeadmControlPlaneDeletingInternalErrorReason
			controlPlane.DeletingMessage = "Please check controller logs for errors"
			return ctrl.Result{}, err
		}
	}
	// Verify that only control plane machines remain
	if len(allMachines) != len(controlPlane.Machines) || len(allMachinePools.Items) != 0 {
		log.Info("Waiting for worker nodes to be deleted first")
		v1beta1conditions.MarkFalse(controlPlane.KCP, controlplanev1.ResizedV1Beta1Condition, clusterv1.DeletingV1Beta1Reason, clusterv1.ConditionSeverityInfo, "Waiting for worker nodes to be deleted first")

		controlPlane.DeletingReason = controlplanev1.KubeadmControlPlaneDeletingWaitingForWorkersDeletionReason
		names := objectsPendingDeleteNames(allMachines, allMachinePools, controlPlane.Cluster)
		for i := range names {
			names[i] = "* " + names[i]
		}
		controlPlane.DeletingMessage = fmt.Sprintf("Waiting for deletion of the following objects:\n%s", strings.Join(names, "\n"))
		return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
	}

	// Delete control plane machines in parallel
	machines := controlPlane.Machines
	var errs []error
	for _, machineToDelete := range machines {
		log := log.WithValues("Machine", klog.KObj(machineToDelete))
		ctx := ctrl.LoggerInto(ctx, log)

		// During KCP deletion we don't care about forwarding etcd leadership or removing etcd members.
		// So we are removing the pre-terminate hook.
		// This is important because when deleting KCP we will delete all members of etcd and it's not possible
		// to forward etcd leadership without any member left after we went through the Machine deletion.
		// Also in this case the reconcileDelete code of the Machine controller won't execute Node drain
		// and wait for volume detach.
		if err := r.removePreTerminateHookAnnotationFromMachine(ctx, machineToDelete); err != nil {
			errs = append(errs, err)
			continue
		}

		if !machineToDelete.DeletionTimestamp.IsZero() {
			// Nothing to do, Machine already has deletionTimestamp set.
			// Note: Contrary to syncMachines, we intentionally don't propagate nodeDrainTimeoutSeconds,
			// nodeVolumeDetachTimeoutSeconds and nodeDeletionTimeoutSeconds to deleting Machines here. As soon as
			// the control plane is deleting, the Machine controller skips Node drain, wait for volume detach and
			// Node deletion for all Machines of the Cluster, so these fields have no effect anymore.
			continue
		}

		// Note: It's not critical that the next Reconcile observes the deletion, so we don't wait for the cache.
		if err := r.Client.Delete(ctx, machineToDelete); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, pkgerrors.Wrapf(err, "failed to delete control plane Machine %s", klog.KObj(machineToDelete)))
		}
		// Note: We intentionally log after Delete because we want this log line to show up only after DeletionTimestamp has been set.
		// Also, setting DeletionTimestamp doesn't mean the Machine is actually deleted (deletion takes some time).
		log.WithValues(controlPlane.StatusToLogKeyAndValues(nil, machineToDelete)...).
			Info(fmt.Sprintf("Deleting Machine %s (KubeadmControlPlane deleted)", machineToDelete.Name), "reason", "KubeadmControlPlaneDeleted")
	}
	if len(errs) > 0 {
		err := kerrors.NewAggregate(errs)
		r.recorder.Eventf(controlPlane.KCP, corev1.EventTypeWarning, "FailedDelete",
			"Failed to delete control plane Machines for cluster %s control plane: %v", klog.KObj(controlPlane.Cluster), err)

		controlPlane.DeletingReason = controlplanev1.KubeadmControlPlaneDeletingInternalErrorReason
		controlPlane.DeletingMessage = "Please check controller logs for errors"
		return ctrl.Result{}, err
	}

	r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, waitingForMachinesDeletionKey(controlPlane.KCP), "Waiting for control plane Machines to not exist anymore")

	v1beta1conditions.MarkFalse(controlPlane.KCP, controlplanev1.ResizedV1Beta1Condition, clusterv1.DeletingV1Beta1Reason, clusterv1.ConditionSeverityInfo, "")

	message := ""
	if len(machines) > 0 {
		if len(machines) == 1 {
			message = fmt.Sprintf("Deleting %d Machine", len(machines))
		} else {
			message = fmt.Sprintf("Deleting %d Machines", len(machines))
		}
		staleMessage := aggregateStaleMachines(machines)
		if staleMessage != "" {
			message += fmt.Sprintf(":\n* %s", staleMessage)
		}
	}
	controlPlane.DeletingReason = controlplanev1.KubeadmControlPlaneDeletingWaitingForMachineDeletionReason
	controlPlane.DeletingMessage = message
	return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
}

func reconcileDeletionKey(kcp *controlplanev1.KubeadmControlPlane) logutil.Key {
	return logutil.NewKey("ReconcileDeletion", logutil.WithObjects(kcp))
}

func waitingForMachinesDeletionKey(kcp *controlplanev1.KubeadmControlPlane) logutil.Key {
	return logutil.NewKey("WaitingForMachinesDeletion", logutil.WithObjects(kcp))
}

// objectsPendingDeleteNames return the names of worker Machines and MachinePools pending delete.
func objectsPendingDeleteNames(allMachines collections.Machines, allMachinePools *clusterv1.MachinePoolList, cluster *clusterv1.Cluster) []string {
	controlPlaneMachines := allMachines.Filter(collections.ControlPlaneMachines(cluster.Name))
	workerMachines := allMachines.Difference(controlPlaneMachines)

	descendants := make([]string, 0)
	if features.Gates.Enabled(features.MachinePool) {
		machinePoolNames := make([]string, len(allMachinePools.Items))
		for i, machinePool := range allMachinePools.Items {
			machinePoolNames[i] = machinePool.Name
		}
		if len(machinePoolNames) > 0 {
			sort.Strings(machinePoolNames)
			descendants = append(descendants, "MachinePools: "+logutil.StringListToString(machinePoolNames))
		}
	}

	workerMachineNames := make([]string, len(workerMachines))
	for i, workerMachine := range workerMachines.UnsortedList() {
		workerMachineNames[i] = workerMachine.Name
	}
	if len(workerMachineNames) > 0 {
		sort.Strings(workerMachineNames)
		descendants = append(descendants, "Machines: "+logutil.StringListToString(workerMachineNames))
	}
	return descendants
}

func (r *Reconciler) removePreTerminateHookAnnotationFromMachine(ctx context.Context, machine *clusterv1.Machine) error {
	if _, exists := machine.Annotations[controlplanev1.PreTerminateHookCleanupAnnotation]; !exists {
		// Nothing to do, the annotation is not set (anymore) on the Machine
		return nil
	}

	log := ctrl.LoggerFrom(ctx)
	log.Info("Removing pre-terminate hook from control plane Machine")

	machineOriginal := machine.DeepCopy()
	delete(machine.Annotations, controlplanev1.PreTerminateHookCleanupAnnotation)
	if err := r.Client.Patch(ctx, machine, client.MergeFrom(machineOriginal)); err != nil {
		return pkgerrors.Wrapf(err, "failed to remove pre-terminate hook from control plane Machine %s", klog.KObj(machine))
	}
	return nil
}

// syncMachines updates Machines, InfrastructureMachines and KubeadmConfigs to propagate in-place mutable fields from KCP.
func (r *Reconciler) syncMachines(ctx context.Context, controlPlane *pkg.ControlPlane) (bool, error) {
	patchHelpers := map[string]*patch.Helper{}
	var anyManagedFieldIssueMitigated bool
	for machineName := range controlPlane.Machines {
		m := controlPlane.Machines[machineName]
		// If the Machine is already being deleted, we only need to sync
		// the subset of fields that impact tearing down the Machine.
		if !m.DeletionTimestamp.IsZero() {
			patchHelper, err := patch.NewHelper(m, r.Client)
			if err != nil {
				return false, err
			}

			// Set all other in-place mutable fields that impact the ability to tear down existing machines.
			m.Spec.Deletion.NodeDrainTimeoutSeconds = controlPlane.KCP.Spec.MachineTemplate.Spec.Deletion.NodeDrainTimeoutSeconds
			m.Spec.Deletion.NodeDeletionTimeoutSeconds = controlPlane.KCP.Spec.MachineTemplate.Spec.Deletion.NodeDeletionTimeoutSeconds
			coreadmission.DefaultMachineNodeDeletionTimeoutSeconds(m) // Default to avoid unnecessary patch calls if field is not set on KCP.
			m.Spec.Deletion.NodeVolumeDetachTimeoutSeconds = controlPlane.KCP.Spec.MachineTemplate.Spec.Deletion.NodeVolumeDetachTimeoutSeconds

			// Note: We intentionally don't set "minReadySeconds" on Machines because we consider it enough to have machine availability driven by readiness of control plane components.
			if err := patchHelper.Patch(ctx, m); err != nil {
				return false, err
			}

			controlPlane.Machines[machineName] = m
			patchHelper, err = patch.NewHelper(m, r.Client)
			if err != nil {
				return false, err
			}
			patchHelpers[machineName] = patchHelper
			continue
		}

		managedFieldIssueMitigated, err := ssa.MitigateManagedFieldsIssue(ctx, r.Client, m, kcpManagerName)
		if err != nil {
			return false, err
		}
		anyManagedFieldIssueMitigated = anyManagedFieldIssueMitigated || managedFieldIssueMitigated
		if !anyManagedFieldIssueMitigated {
			// Update Machine to propagate in-place mutable fields from KCP.
			updatedMachine, err := r.updateMachine(ctx, m, controlPlane.KCP, controlPlane.Cluster)
			if err != nil {
				return false, pkgerrors.Wrapf(err, "failed to update Machine: %s", klog.KObj(m))
			}
			// Note: Ensure ControlPlane has the latest version of the Machine. This is required because
			//       e.g. the in-place update code that is called later has to use the latest version of the Machine.
			controlPlane.Machines[machineName] = updatedMachine
			if _, ok := controlPlane.MachinesNotUpToDate[machineName]; ok {
				controlPlane.MachinesNotUpToDate[machineName] = updatedMachine
			}
			// Since the machine is updated, re-create the patch helper so that any subsequent
			// Patch calls use the correct base machine object to calculate the diffs.
			// Example: reconcileControlPlaneAndMachinesConditions patches the machine objects in a subsequent call
			// and, it should use the updated machine to calculate the diff.
			// Note: If the patchHelpers are not re-computed based on the new updated machines, subsequent
			// Patch calls will fail because the patch will be calculated based on an outdated machine and will error
			// because of outdated resourceVersion.
			// TODO: This should be cleaned-up to have a more streamline way of constructing and using patchHelpers.
			patchHelper, err := patch.NewHelper(updatedMachine, r.Client)
			if err != nil {
				return false, err
			}
			patchHelpers[machineName] = patchHelper
		}

		infraMachine, infraMachineFound := controlPlane.InfraResources[machineName]
		// Only update the InfraMachine if it is already found, otherwise just skip it.
		// This could happen e.g. if the cache is not up-to-date yet.
		if infraMachineFound {
			managedFieldIssueMitigated, err = ssa.MitigateManagedFieldsIssue(ctx, r.Client, infraMachine, kcpMetadataManagerName)
			if err != nil {
				return false, err
			}
			anyManagedFieldIssueMitigated = anyManagedFieldIssueMitigated || managedFieldIssueMitigated
			if !anyManagedFieldIssueMitigated {
				// Drop managedFields for manager:Update and capi-kubeadmcontrolplane:Apply for all objects created with CAPI <= v1.11.
				// Starting with CAPI v1.12 we have a new managedField structure where capi-kubeadmcontrolplane-metadata will own
				// labels and annotations and capi-kubeadmcontrolplane everything else.
				// Note: We have to call ssa.MigrateManagedFields for every Machine created with CAPI <= v1.11 once.
				//       Given that this was introduced in CAPI v1.12 and our n-3 upgrade policy this can
				//       be removed with CAPI v1.15.
				if err := ssa.MigrateManagedFields(ctx, r.Client, infraMachine, kcpManagerName, kcpMetadataManagerName); err != nil {
					return false, pkgerrors.Wrapf(err, "failed to clean up managedFields of InfrastructureMachine %s", klog.KObj(infraMachine))
				}
				// Update in-place mutating fields on InfrastructureMachine.
				if err := r.updateLabelsAndAnnotations(ctx, infraMachine, infraMachine.GroupVersionKind(), controlPlane.KCP, controlPlane.Cluster); err != nil {
					return false, pkgerrors.Wrapf(err, "failed to update InfrastructureMachine %s", klog.KObj(infraMachine))
				}
			}
		}

		kubeadmConfig, kubeadmConfigFound := controlPlane.KubeadmConfigs[machineName]
		// Only update the KubeadmConfig if it is already found, otherwise just skip it.
		// This could happen e.g. if the cache is not up-to-date yet.
		if kubeadmConfigFound {
			managedFieldIssueMitigated, err = ssa.MitigateManagedFieldsIssue(ctx, r.Client, kubeadmConfig, kcpMetadataManagerName)
			if err != nil {
				return false, err
			}
			anyManagedFieldIssueMitigated = anyManagedFieldIssueMitigated || managedFieldIssueMitigated
			if !anyManagedFieldIssueMitigated {
				// Drop managedFields for manager:Update and capi-kubeadmcontrolplane:Apply for all objects created with CAPI <= v1.11.
				// Starting with CAPI v1.12 we have a new managedField structure where capi-kubeadmcontrolplane-metadata will own
				// labels and annotations and capi-kubeadmcontrolplane everything else.
				// Note: We have to call ssa.MigrateManagedFields for every Machine created with CAPI <= v1.11 once.
				//       Given that this was introduced in CAPI v1.12 and our n-3 upgrade policy this can
				//       be removed with CAPI v1.15.
				if err := ssa.MigrateManagedFields(ctx, r.Client, kubeadmConfig, kcpManagerName, kcpMetadataManagerName); err != nil {
					return false, pkgerrors.Wrapf(err, "failed to clean up managedFields of KubeadmConfig %s", klog.KObj(kubeadmConfig))
				}
				// Update in-place mutating fields on BootstrapConfig.
				if err := r.updateLabelsAndAnnotations(ctx, kubeadmConfig, bootstrapv1.GroupVersion.WithKind("KubeadmConfig"), controlPlane.KCP, controlPlane.Cluster); err != nil {
					return false, pkgerrors.Wrapf(err, "failed to update KubeadmConfig %s", klog.KObj(kubeadmConfig))
				}
			}
		}
	}
	// Update the patch helpers.
	controlPlane.SetPatchHelpers(patchHelpers)
	return anyManagedFieldIssueMitigated, nil
}

// reconcileControlPlaneAndMachinesConditions is responsible of reconciling conditions reporting the status of static pods and
// the status of the etcd cluster both on the KubeadmControlPlane and on machines.
// It also reconciles the UpToDate condition on Machines, so we can update them with a single patch operation.
// It returns a non-empty waitingForConnectionReason if the connection to the workload cluster is not available.
func (r *Reconciler) reconcileControlPlaneAndMachinesConditions(ctx context.Context, controlPlane *pkg.ControlPlane) (waitingForConnectionReason string, reterr error) {
	defer func() {
		// Patch machines with the updated conditions.
		reterr = kerrors.NewAggregate([]error{reterr, controlPlane.PatchMachines(ctx)})
	}()

	// Always reconcile machine's UpToDate condition
	reconcileMachineUpToDateCondition(ctx, controlPlane)

	// If the cluster is not yet initialized, there is no way to connect to the workload cluster and fetch information
	// for updating conditions. Return early.
	// We additionally check for the ControlPlaneInitialized condition. The ControlPlaneInitialized condition is set at the same time
	// as .status.initialization.controlPlaneInitialized and is never changed to false again. Below we'll need the transition time of the
	// ControlPlaneInitialized condition to check if the remote conditions grace period is already reached.
	// Note: The Machine controller uses the ControlPlaneInitialized condition on the Cluster instead for
	// the same check. We don't use the ControlPlaneInitialized condition from the Cluster here because KCP
	// Reconcile does (currently) not get triggered from condition changes to the Cluster object.
	controlPlaneInitialized := conditions.Get(controlPlane.KCP, controlplanev1.KubeadmControlPlaneInitializedCondition)
	if !ptr.Deref(controlPlane.KCP.Status.Initialization.ControlPlaneInitialized, false) ||
		controlPlaneInitialized == nil || controlPlaneInitialized.Status != metav1.ConditionTrue {
		// Overwrite conditions to InspectionFailed.
		setConditionsToUnknown(setConditionsToUnknownInput{
			ControlPlane:                        controlPlane,
			Overwrite:                           true,
			EtcdClusterHealthyReason:            controlplanev1.KubeadmControlPlaneEtcdClusterInspectionFailedReason,
			ControlPlaneComponentsHealthyReason: controlplanev1.KubeadmControlPlaneControlPlaneComponentsInspectionFailedReason,
			NodeReason:                          controlplanev1.KubeadmControlPlaneMachineNodeKubeadmLabelsAndTaintsInspectionFailedReason,
			StaticPodReason:                     controlplanev1.KubeadmControlPlaneMachinePodInspectionFailedReason,
			EtcdMemberHealthyReason:             controlplanev1.KubeadmControlPlaneMachineEtcdMemberInspectionFailedReason,
			Message:                             "Waiting for Cluster control plane to be initialized",
		})
		return "", nil
	}

	healthCheckingState := r.ClusterCache.GetHealthCheckingState(ctx, client.ObjectKeyFromObject(controlPlane.Cluster))

	// ClusterCache did not try to connect often enough yet, either during controller startup or when a new Cluster is created.
	if healthCheckingState.LastProbeSuccessTime.IsZero() && healthCheckingState.ConsecutiveFailures < 5 {
		// If conditions are not set, set them to ConnectionDown.
		// Note: This will allow to keep reporting last known status in case there are temporary connection errors.
		setConditionsToUnknown(setConditionsToUnknownInput{
			ControlPlane:                        controlPlane,
			Overwrite:                           false, // Don't overwrite.
			EtcdClusterHealthyReason:            controlplanev1.KubeadmControlPlaneEtcdClusterConnectionDownReason,
			ControlPlaneComponentsHealthyReason: controlplanev1.KubeadmControlPlaneControlPlaneComponentsConnectionDownReason,
			NodeReason:                          controlplanev1.KubeadmControlPlaneMachineNodeKubeadmLabelsAndTaintsConnectionDownReason,
			StaticPodReason:                     controlplanev1.KubeadmControlPlaneMachinePodConnectionDownReason,
			EtcdMemberHealthyReason:             controlplanev1.KubeadmControlPlaneMachineEtcdMemberConnectionDownReason,
			Message:                             "Remote connection not established yet",
		})
		return connectionNotEstablishedYetReason, nil
	}

	// If remote connection down and remoteConditionsGracePeriod expired, report it.
	// Remote conditions grace period is counted from the latter of last probe success and control plane initialized.
	if time.Since(maxTime(healthCheckingState.LastProbeSuccessTime, controlPlaneInitialized.LastTransitionTime.Time)) > r.RemoteConditionsGracePeriod {
		// Overwrite conditions to ConnectionDown.
		setConditionsToUnknown(setConditionsToUnknownInput{
			ControlPlane:                        controlPlane,
			Overwrite:                           true,
			EtcdClusterHealthyReason:            controlplanev1.KubeadmControlPlaneEtcdClusterConnectionDownReason,
			ControlPlaneComponentsHealthyReason: controlplanev1.KubeadmControlPlaneControlPlaneComponentsConnectionDownReason,
			NodeReason:                          controlplanev1.KubeadmControlPlaneMachineNodeKubeadmLabelsAndTaintsConnectionDownReason,
			StaticPodReason:                     controlplanev1.KubeadmControlPlaneMachinePodConnectionDownReason,
			EtcdMemberHealthyReason:             controlplanev1.KubeadmControlPlaneMachineEtcdMemberConnectionDownReason,
			Message:                             connectionDownPrefix + lastProbeSuccessMessage(healthCheckingState.LastProbeSuccessTime),
		})
		return connectionDownReason, nil
	}

	// If health probes are failing, but remoteConditionsGracePeriod is not yet expired, do not try to read the status of
	// etcd and of the control plane Pods, because the connection to the workload cluster is not reliable:
	// - calls to etcd and to the API server would block until they time out, delaying the next reconcile, including
	//   the one surfacing the connection issue on the Available condition.
	// - errors like timeouts cannot be told apart from real problems, and they would replace the last known status.
	// Instead, preserve existing conditions, same as when the ClusterCache already dropped the connection.
	// Note: ClusterCache drops the connection only after a few consecutive failures (FailureThreshold).
	if healthCheckingState.ConsecutiveFailures > 0 {
		// If conditions are not set, set them to ConnectionDown.
		setConditionsToUnknown(setConditionsToUnknownInput{
			ControlPlane:                        controlPlane,
			Overwrite:                           false, // Don't overwrite.
			EtcdClusterHealthyReason:            controlplanev1.KubeadmControlPlaneEtcdClusterConnectionDownReason,
			ControlPlaneComponentsHealthyReason: controlplanev1.KubeadmControlPlaneControlPlaneComponentsConnectionDownReason,
			NodeReason:                          controlplanev1.KubeadmControlPlaneMachineNodeKubeadmLabelsAndTaintsConnectionDownReason,
			StaticPodReason:                     controlplanev1.KubeadmControlPlaneMachinePodConnectionDownReason,
			EtcdMemberHealthyReason:             controlplanev1.KubeadmControlPlaneMachineEtcdMemberConnectionDownReason,
			Message:                             connectionIssueDetectedPrefix + lastProbeSuccessMessage(healthCheckingState.LastProbeSuccessTime),
		})
		return healthProbesFailingReason, nil
	}

	workloadCluster, err := controlPlane.GetWorkloadCluster(ctx)
	if err != nil {
		if pkgerrors.Is(err, clustercache.ErrClusterNotConnected) {
			// If remote connection down and remoteConditionsGracePeriod is not yet expired, preserve existing conditions.

			// If conditions are not set, set them to ConnectionDown.
			// Note: This will allow to keep reporting last known status in case there are temporary connection errors.
			// However, if connection errors persist more than r.RemoteConditionsGracePeriod, conditions will be overridden.
			// Note: Usually EtcdClusterHealthy and ControlPlaneComponentsHealthy have already been set before we reach this code,
			// which means that usually we don't set any conditions here (because we use Overwrite: false).
			setConditionsToUnknown(setConditionsToUnknownInput{
				ControlPlane:                        controlPlane,
				Overwrite:                           false, // Don't overwrite.
				EtcdClusterHealthyReason:            controlplanev1.KubeadmControlPlaneEtcdClusterConnectionDownReason,
				ControlPlaneComponentsHealthyReason: controlplanev1.KubeadmControlPlaneControlPlaneComponentsConnectionDownReason,
				NodeReason:                          controlplanev1.KubeadmControlPlaneMachineNodeKubeadmLabelsAndTaintsConnectionDownReason,
				StaticPodReason:                     controlplanev1.KubeadmControlPlaneMachinePodConnectionDownReason,
				EtcdMemberHealthyReason:             controlplanev1.KubeadmControlPlaneMachineEtcdMemberConnectionDownReason,
				Message:                             connectionIssueDetectedPrefix + lastProbeSuccessMessage(healthCheckingState.LastProbeSuccessTime),
			})
			return connectionDownReason, nil
		}

		// Overwrite conditions to InspectionFailed.
		setConditionsToUnknown(setConditionsToUnknownInput{
			ControlPlane:                        controlPlane,
			Overwrite:                           true,
			EtcdClusterHealthyReason:            controlplanev1.KubeadmControlPlaneEtcdClusterInspectionFailedReason,
			ControlPlaneComponentsHealthyReason: controlplanev1.KubeadmControlPlaneControlPlaneComponentsInspectionFailedReason,
			NodeReason:                          controlplanev1.KubeadmControlPlaneMachineNodeKubeadmLabelsAndTaintsInspectionFailedReason,
			StaticPodReason:                     controlplanev1.KubeadmControlPlaneMachinePodInspectionFailedReason,
			EtcdMemberHealthyReason:             controlplanev1.KubeadmControlPlaneMachineEtcdMemberInspectionFailedReason,
			Message:                             "Please check controller logs for errors",
		})
		return "", pkgerrors.Wrap(err, "cannot get client for the workload cluster")
	}

	// Update conditions status
	workloadCluster.UpdateStaticPodConditions(ctx, controlPlane)
	workloadCluster.UpdateEtcdConditions(ctx, controlPlane)

	// KCP will be patched at the end of Reconcile to reflect updated conditions, so we can return now.
	return "", nil
}

func reconcileMachineUpToDateCondition(_ context.Context, controlPlane *pkg.ControlPlane) {
	machinesNotUptoDate, machinesUpToDateResults := controlPlane.NotUpToDateMachines()
	machinesNotUptoDateNames := sets.New(machinesNotUptoDate.Names()...)

	for _, machine := range controlPlane.Machines {
		if machinesNotUptoDateNames.Has(machine.Name) {
			// Note: the code computing the message for KCP's RolloutOut condition is making assumptions on the format/content of this message.
			message := ""
			if machineUpToDateResult, ok := machinesUpToDateResults[machine.Name]; ok && len(machineUpToDateResult.ConditionMessages) > 0 {
				reasons := make([]string, 0, len(machineUpToDateResult.ConditionMessages))
				for _, conditionMessage := range machineUpToDateResult.ConditionMessages {
					reasons = append(reasons, fmt.Sprintf("* %s", conditionMessage))
				}
				message = strings.Join(reasons, "\n")
			}

			conditions.Set(machine, metav1.Condition{
				Type:    clusterv1.MachineUpToDateCondition,
				Status:  metav1.ConditionFalse,
				Reason:  clusterv1.MachineNotUpToDateReason,
				Message: message,
			})
			continue
		}

		if inplace.IsUpdateInProgress(machine) {
			msg := "* In-place update in progress"
			if c := conditions.Get(machine, clusterv1.MachineUpdatingCondition); c != nil && c.Status == metav1.ConditionTrue && c.Message != "" {
				msg = fmt.Sprintf("* %s", c.Message)
			}
			conditions.Set(machine, metav1.Condition{
				Type:    clusterv1.MachineUpToDateCondition,
				Status:  metav1.ConditionFalse,
				Reason:  clusterv1.MachineUpToDateUpdatingReason,
				Message: msg,
			})
			continue
		}

		if machine.Status.Version != "" && machine.Status.Version != machine.Spec.Version {
			conditions.Set(machine, metav1.Condition{
				Type:   clusterv1.MachineUpToDateCondition,
				Status: metav1.ConditionFalse,
				Reason: clusterv1.MachineUpToDateUpdatingReason,
				Message: fmt.Sprintf("* Machine.status.version %s, %s required",
					machine.Status.Version, machine.Spec.Version),
			})
			continue
		}

		// If the last in-place update completed with updateStatus CompletedButDirty the Machine is still considered up-to-date
		// (so the rollout can continue with the next Machine), but we surface that the Machine is dirty in the message.
		if msg, dirty := inplace.DirtyUpToDateMessage(machine); dirty {
			conditions.Set(machine, metav1.Condition{
				Type:    clusterv1.MachineUpToDateCondition,
				Status:  metav1.ConditionTrue,
				Reason:  clusterv1.MachineUpToDateReason,
				Message: msg,
			})
			continue
		}

		conditions.Set(machine, metav1.Condition{
			Type:   clusterv1.MachineUpToDateCondition,
			Status: metav1.ConditionTrue,
			Reason: clusterv1.MachineUpToDateReason,
		})
	}
}

type setConditionsToUnknownInput struct {
	ControlPlane                        *pkg.ControlPlane
	Overwrite                           bool
	EtcdClusterHealthyReason            string
	ControlPlaneComponentsHealthyReason string
	NodeReason                          string
	StaticPodReason                     string
	EtcdMemberHealthyReason             string
	Message                             string
}

func setConditionsToUnknown(input setConditionsToUnknownInput) {
	// Note: We are not checking if conditions on the Machines are already set, we just check the KCP conditions instead.
	// This means if Overwrite is set to false, we only set the EtcdMemberHealthy condition if the EtcdClusterHealthy condition is not set.
	// The same applies to ControlPlaneComponentsHealthy and the control plane component conditions on the Machines.
	etcdClusterHealthySet := conditions.Has(input.ControlPlane.KCP, controlplanev1.KubeadmControlPlaneEtcdClusterHealthyCondition)
	controlPlaneComponentsHealthySet := conditions.Has(input.ControlPlane.KCP, controlplanev1.KubeadmControlPlaneControlPlaneComponentsHealthyCondition)

	if input.Overwrite || !etcdClusterHealthySet {
		conditions.Set(input.ControlPlane.KCP, metav1.Condition{
			Type:    controlplanev1.KubeadmControlPlaneEtcdClusterHealthyCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  input.EtcdClusterHealthyReason,
			Message: input.Message,
		})
		for _, machine := range input.ControlPlane.Machines {
			if input.ControlPlane.IsEtcdManaged() {
				conditions.Set(machine, metav1.Condition{
					Type:    controlplanev1.KubeadmControlPlaneMachineEtcdMemberHealthyCondition,
					Status:  metav1.ConditionUnknown,
					Reason:  input.EtcdMemberHealthyReason,
					Message: input.Message,
				})
			}
		}
	}

	if input.Overwrite || !controlPlaneComponentsHealthySet {
		conditions.Set(input.ControlPlane.KCP, metav1.Condition{
			Type:    controlplanev1.KubeadmControlPlaneControlPlaneComponentsHealthyCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  input.ControlPlaneComponentsHealthyReason,
			Message: input.Message,
		})

		allMachinePodV1beta2Conditions := []string{
			controlplanev1.KubeadmControlPlaneMachineAPIServerPodHealthyCondition,
			controlplanev1.KubeadmControlPlaneMachineControllerManagerPodHealthyCondition,
			controlplanev1.KubeadmControlPlaneMachineSchedulerPodHealthyCondition,
		}
		if input.ControlPlane.IsEtcdManaged() {
			allMachinePodV1beta2Conditions = append(allMachinePodV1beta2Conditions, controlplanev1.KubeadmControlPlaneMachineEtcdPodHealthyCondition)
		}
		for _, machine := range input.ControlPlane.Machines {
			conditions.Set(machine, metav1.Condition{
				Type:    controlplanev1.KubeadmControlPlaneMachineNodeKubeadmLabelsAndTaintsSetCondition,
				Status:  metav1.ConditionUnknown,
				Reason:  input.NodeReason,
				Message: input.Message,
			})
			for _, condition := range allMachinePodV1beta2Conditions {
				conditions.Set(machine, metav1.Condition{
					Type:    condition,
					Status:  metav1.ConditionUnknown,
					Reason:  input.StaticPodReason,
					Message: input.Message,
				})
			}
		}
	}
}

const (
	connectionIssueDetectedPrefix = "Connection issue detected"
	connectionDownPrefix          = "Connection down"
)

// lastProbeSuccessMessage returns the suffix of the connection messages with the time of the last successful probe of
// the connection to the workload cluster, if any.
func lastProbeSuccessMessage(lastProbeSuccessTime time.Time) string {
	if lastProbeSuccessTime.IsZero() {
		return ""
	}
	return fmt.Sprintf(", last successful probe at %s", lastProbeSuccessTime.Format(time.RFC3339))
}

func maxTime(t1, t2 time.Time) time.Time {
	if t1.After(t2) {
		return t1
	}
	return t2
}

// reconcileEtcdMembers ensures that the list of etcd members is consistent with the list of Machine/Node.
// If etcd members are not consistent with the list of Machine/Node "unknown" etcd members are removed and a new
// reconcile is triggered.
//
// NOTE: This operation is a safeguard in case for some reason the etcd member removal operation that is performed
// as part of the Machine deletion workflow doesn't work as expected (see reconcilePreTerminateHook).
// It is also a safeguard against "unmanaged" etcd members being added to the etcd cluster.
func (r *Reconciler) reconcileEtcdMembers(ctx context.Context, controlPlane *pkg.ControlPlane) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	// If etcd is not managed by KCP this is a no-op.
	if !controlPlane.IsEtcdManaged() {
		return ctrl.Result{}, nil
	}

	// If there is no KCP-owned control-plane machines, then control-plane has not been initialized yet.
	if controlPlane.Machines.Len() == 0 {
		return ctrl.Result{}, nil
	}

	// No op if for any reason the etcdMember list is not populated at this stage.
	if len(controlPlane.EtcdMembers) == 0 {
		return ctrl.Result{}, nil
	}

	// If for any reason KCP failed to get the list of nodes, it is not possible to connect to etcd to perform any operation.
	if controlPlane.NodeListError != nil {
		return ctrl.Result{}, pkgerrors.Wrap(controlPlane.NodeListError, "unable to reconcile etcd members")
	}

	// Potential inconsistencies between the list of members and the list of Machine/Node are
	// surfaced using the EtcdClusterHealthyCondition; if this condition is true, meaning no inconsistencies exists, return early.
	if conditions.IsTrue(controlPlane.KCP, controlplanev1.KubeadmControlPlaneEtcdClusterHealthyCondition) {
		r.logRateLimiter.Forget(waitingForProvisioningMachinesEtcdMembersKey(controlPlane.KCP))
		r.logRateLimiter.Forget(waitingForNewlyRegisteredNodesEtcdMembersKey(controlPlane.KCP))
		return ctrl.Result{}, nil
	}

	// Loop trough machines and collect the list of expected etcd members, which can be inferred because etcd members name is equal to the node name.
	// Also keep track if there are machines still pending for the node name being reported (provisioning machines).
	provisioningMachines := sets.New[string]()
	machinesWithNewlyRegisteredNodes := sets.New[string]()
	expectedMembers := sets.New[string]()
	for _, machine := range controlPlane.Machines {
		if !machine.Status.NodeRef.IsDefined() {
			provisioningMachines.Insert(machine.Name)
			continue
		}
		expectedMembers.Insert(machine.Status.NodeRef.Name)

		// A NodeRef is set as soon as the kubelet registers the Node. It does not imply
		// that the local etcd static Pod is started or that its learner has a name yet.
		// So keep track of machines with newly registered nodes.
		if machine.DeletionTimestamp.IsZero() {
			for _, node := range controlPlane.Nodes {
				if node.Name == machine.Status.NodeRef.Name && time.Since(node.CreationTimestamp.Time) < etcdMemberStartupGracePeriod {
					machinesWithNewlyRegisteredNodes.Insert(machine.Name)
					break
				}
			}
		}
	}

	// Loop trough etcd members and identify unexpected members.
	// Note: A member without a name yet is also considered an unexpected members at this stage.
	unexpectedMembers := sets.New[*etcd.Member]()
	for _, member := range controlPlane.EtcdMembers {
		if expectedMembers.Has(member.Name) {
			continue
		}
		unexpectedMembers.Insert(member)
	}

	// If there are no unexpected members, return.
	if len(unexpectedMembers) == 0 {
		r.logRateLimiter.Forget(waitingForProvisioningMachinesEtcdMembersKey(controlPlane.KCP))
		r.logRateLimiter.Forget(waitingForNewlyRegisteredNodesEtcdMembersKey(controlPlane.KCP))
		return ctrl.Result{}, nil
	}

	unexpectedMembersMsg := []string{}
	hasUnnamedUnexpectedMember := false
	for _, m := range unexpectedMembers.UnsortedList() {
		if m.Name == "" {
			hasUnnamedUnexpectedMember = true
			unexpectedMembersMsg = append(unexpectedMembersMsg, "(Name not yet assigned)")
			continue
		}
		unexpectedMembersMsg = append(unexpectedMembersMsg, m.Name)
	}
	sort.Strings(unexpectedMembersMsg)

	// If there are unexpected members, but there is a machine not yet reporting the node name,
	// there is chance that the unexpected member is the one hosted on the provisioning machine, so wait.
	if len(provisioningMachines) > 0 {
		r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, waitingForProvisioningMachinesEtcdMembersKey(controlPlane.KCP), fmt.Sprintf("Etcd members %s without corresponding Machines, potential match with provisioning machines %s", strings.Join(unexpectedMembersMsg, ", "), strings.Join(provisioningMachines.UnsortedList(), ", ")),
			"unexpectedEtcdMembers", unexpectedMembersMsg, "provisioningMachines", sets.List(provisioningMachines))
		return ctrl.Result{}, nil
	}
	// An unnamed member is normally a learner added by kubeadm before the local
	// etcd static Pod starts. Keep it while a Node was recently registered (grace period) so
	// we prevent that a NodeRef-before-etcd-name race leads the code below to remove the etcd member too aggressively.
	if hasUnnamedUnexpectedMember && len(machinesWithNewlyRegisteredNodes) > 0 {
		r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, waitingForNewlyRegisteredNodesEtcdMembersKey(controlPlane.KCP), fmt.Sprintf("Etcd members %s without corresponding Machines, potential match with machines with newly provisioned nodes %s", strings.Join(unexpectedMembersMsg, ", "), strings.Join(machinesWithNewlyRegisteredNodes.UnsortedList(), ", ")),
			"unexpectedEtcdMembers", unexpectedMembersMsg, "machinesWithNewlyRegisteredNodes", sets.List(machinesWithNewlyRegisteredNodes))
		return ctrl.Result{}, nil
	}

	// If there are unexpected members, KCP must remove them (it removes one, then re-queue).
	//
	// Before deleting any etcd member, KCP should assess the potential effects of this operation.
	//
	// Most specifically KCP should determine if this operation is going to leave the Kubernetes control plane components
	// and the etcd cluster in operational state or not.
	//
	// In this case, the Target cluster will have the same list of machines as the current clusters
	// but we are going to remove the etcd members without a corresponding Node/Machine (no etcd member are going to be added).

	workloadCluster, err := controlPlane.GetWorkloadCluster(ctx)
	if err != nil {
		return ctrl.Result{}, pkgerrors.Wrap(err, "cannot get remote client to workload cluster")
	}

	sortedUnexpectedMembers := unexpectedMembers.UnsortedList()
	sort.Sort(etcd.Members(sortedUnexpectedMembers))
	etcdMemberToBeDeleted := sortedUnexpectedMembers[0]
	etcdMemberToBeDeletedMsg := etcdMemberToBeDeleted.Name
	if etcdMemberToBeDeletedMsg == "" {
		etcdMemberToBeDeletedMsg = "(Name not yet assigned)"
	}
	log.Info(fmt.Sprintf("Etcd members %s without corresponding Machines, removing member %s", strings.Join(unexpectedMembersMsg, ", "), etcdMemberToBeDeleted.Name))

	// Note: if the etcd member to be deleted doesn't have a name yet, we know it is not started yet/still a learner,
	// and we also know it won't be promoted because there is no underlying machine where kubeadm is running.
	// Accordingly, skipping checking targetEtcdClusterHealthy (which will fail with learner nodes).
	if etcdMemberToBeDeleted.Name != "" {
		addEtcdMember := false
		if !r.targetEtcdClusterHealthy(ctx, controlPlane, addEtcdMember, etcdMemberToBeDeleted.Name) {
			return ctrl.Result{}, pkgerrors.Errorf("etcd member %s does not have a corresponding Machine, it must be removed from the cluster but this operation can lead to quorum loss. Please check the etcd status", etcdMemberToBeDeletedMsg)
		}
	}

	if err := workloadCluster.RemoveEtcdMember(ctx, etcdMemberToBeDeleted, controlPlane.Nodes); err != nil {
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to remove etcd member %s. Please check the etcd status", etcdMemberToBeDeletedMsg)
	}

	log.Info("Etcd member without a corresponding Machine removed from the cluster", "member", etcdMemberToBeDeletedMsg)

	// Force a new reconcile after removing an etcd member.
	return ctrl.Result{RequeueAfter: 1 * time.Second}, nil // RequeueAfter should be at least 1s, because controller rate limiter is using 1s.
}

func waitingForProvisioningMachinesEtcdMembersKey(kcp *controlplanev1.KubeadmControlPlane) logutil.Key {
	return logutil.NewKey("WaitingForProvisioningMachinesEtcdMembers", logutil.WithObjects(kcp))
}

func waitingForNewlyRegisteredNodesEtcdMembersKey(kcp *controlplanev1.KubeadmControlPlane) logutil.Key {
	return logutil.NewKey("WaitingForNewlyRegisteredNodesEtcdMembers", logutil.WithObjects(kcp))
}

func (r *Reconciler) reconcilePreTerminateHook(ctx context.Context, controlPlane *pkg.ControlPlane) (ctrl.Result, error) {
	if !controlPlane.HasDeletingMachine() {
		return ctrl.Result{}, nil
	}

	log := ctrl.LoggerFrom(ctx)

	// Return early, if there is already a deleting Machine without the pre-terminate hook.
	// We are going to wait until this Machine goes away before running the pre-terminate hook on other Machines.
	for _, deletingMachine := range controlPlane.DeletingMachines() {
		if _, exists := deletingMachine.Annotations[controlplanev1.PreTerminateHookCleanupAnnotation]; !exists {
			return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
		}
	}

	// Pick the Machine with the oldest deletionTimestamp to keep this function deterministic / reentrant
	// so we only remove the pre-terminate hook from one Machine at a time.
	deletingMachine := controlPlane.DeletingMachines().OldestDeletionTimestamp()
	log = log.WithValues("Machine", klog.KObj(deletingMachine))
	ctx = ctrl.LoggerInto(ctx, log)

	parsedVersion, err := semver.ParseTolerant(controlPlane.KCP.Spec.Version)
	if err != nil {
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to parse Kubernetes version %q", controlPlane.KCP.Spec.Version)
	}

	// Return early if there are other pre-terminate hooks for the Machine.
	// The KCP pre-terminate hook should be the one executed last, so that kubelet
	// is still working while other pre-terminate hooks are run.
	// Note: This is done only for Kubernetes >= v1.31 to reduce the blast radius of this check.
	if version.Compare(parsedVersion, semver.MustParse("1.31.0"), version.WithoutPreReleases()) >= 0 {
		if machineHasOtherPreTerminateHooks(deletingMachine) {
			return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
		}
	}

	// Return early because the Machine controller is not yet waiting for the pre-terminate hook.
	c := conditions.Get(deletingMachine, clusterv1.MachineDeletingCondition)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != clusterv1.MachineDeletingWaitingForPreTerminateHookReason {
		return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
	}

	// If removing the last control plane machine, no need of additional checks/operations.
	if controlPlane.Machines.Len() <= 1 {
		if err := r.removePreTerminateHookAnnotationFromMachine(ctx, deletingMachine); err != nil {
			return ctrl.Result{}, err
		}

		log.Info("Waiting for Machines to be deleted", "Machines", klog.KObjSlice(controlPlane.Machines.Filter(collections.HasDeletionTimestamp).UnsortedList()))
		return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
	}

	// Before removing the etcd member/removing the pre-terminate hook on KCP machines
	// KCP determines again if deleting this machine is going to leave the Kubernetes control plane components
	// and the etcd cluster in operational state or not.
	//
	// NOTE: This check acts as additional safeguard preventing deletion to complete.
	// Similar checks are also performed before triggering deletion when remediating unhealthy machines and
	// also before triggering deletion when scaling down the number of control plane replicas.
	// (in case of scale down KCP actually checks that everything must be in healthy state).
	//
	// Target list of machines will have current machines -1 machine (the deletingMachine).
	// As a consequence:
	// - KubernetesControlPlane on the deletingMachine is going to be deleted, no KubernetesControlPlane is going to be added.
	kubernetesControlPlaneToBeDeleted := deletingMachine.Name
	addKubernetesControlPlane := false

	// Check target Kubernetes control plane components.
	if !r.targetKubernetesControlPlaneComponentsHealthy(ctx, controlPlane, addKubernetesControlPlane, kubernetesControlPlaneToBeDeleted) {
		log.Info(fmt.Sprintf("Cannot delete control plane Machine %s when there are no control plane Machines with all Kubernetes control plane components in healthy state. Please check Kubernetes control plane component status", deletingMachine.Name))
		return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
	}

	// The following will execute and remove the pre-terminate hook from the Machine.
	if !controlPlane.IsEtcdManaged() {
		if err := r.removePreTerminateHookAnnotationFromMachine(ctx, deletingMachine); err != nil {
			return ctrl.Result{}, err
		}

		log.Info("Waiting for Machines to be deleted", "Machines", klog.KObjSlice(controlPlane.Machines.Filter(collections.HasDeletionTimestamp).UnsortedList()))
		return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
	}

	// Unable to proceed if for any reason KCP failed to get the list of nodes (it is not possible to connect to etcd).
	if controlPlane.NodeListError != nil {
		return ctrl.Result{}, pkgerrors.Wrap(controlPlane.NodeListError, "unable to remove pre-terminate hook")
	}

	// No op if for any reason the etcdMember list is not populated at this stage.
	if len(controlPlane.EtcdMembers) == 0 {
		return ctrl.Result{}, pkgerrors.New("unable to remove pre-terminate hook, etcd member list is empty")
	}

	// If etcd is managed by KCP, check target etcd cluster.
	// Target list of machines will have current machines -1 machine (the deletingMachine).
	// As a consequence:
	// - etcd member on the deletingMachine is going to be deleted, no etcd member are going to be added.
	etcdMemberNameToBeDeleted := r.tryGetEtcdMemberName(ctx, controlPlane, deletingMachine)
	addEtcdMember := false

	// If it was not possible to get the name of the etcd member hosted on the machine being deleted, try
	// to infer it by looking at the list of members and at the list of Machines.
	if etcdMemberNameToBeDeleted == "" {
		etcdMemberNameToBeDeleted = r.tryInferMemberToBeDeleted(controlPlane, deletingMachine)
	}

	// If it was not possible to get the name of the etcd member hosted on this machine or if the etcd member doesn't have
	// a name yet, no other checks can be performed. Continue with deletion.
	// Note: reconcileEtcdMembers acts a safeguard/cleanup procedure if an etcdMember is added/reported after this point
	// and for etcd member without a name.
	if etcdMemberNameToBeDeleted == "" {
		if err := r.removePreTerminateHookAnnotationFromMachine(ctx, deletingMachine); err != nil {
			return ctrl.Result{}, err
		}

		log.Info("Waiting for Machines to be deleted", "Machines", klog.KObjSlice(controlPlane.Machines.Filter(collections.HasDeletionTimestamp).UnsortedList()))
		return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
	}

	if !r.targetEtcdClusterHealthy(ctx, controlPlane, addEtcdMember, etcdMemberNameToBeDeleted) {
		log.Info(fmt.Sprintf("Cannot delete control plane Machine %s, the operation can lead to etcd quorum loss. Please check the etcd status", deletingMachine.Name))
		return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
	}

	workloadCluster, err := controlPlane.GetWorkloadCluster(ctx)
	if err != nil {
		return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to remove etcd member for deleting Machine %s: failed to create client to workload cluster", klog.KObj(deletingMachine))
	}

	// Note: In regular deletion cases (remediation, scale down) the leader should have been already moved.
	// We're doing this again here in case the Machine became leader again or the Machine deletion was
	// triggered in another way (e.g. a user running kubectl delete machine)
	if err := r.forwardEtcdLeadership(ctx, workloadCluster, controlPlane, deletingMachine); err != nil {
		return ctrl.Result{}, err
	}

	// Note: Removing the etcd member will lead to the etcd and the kube-apiserver Pod on the Machine shutting down.
	// If ControlPlaneKubeletLocalMode is used, the kubelet is communicating with the local apiserver and thus now
	// won't be able to see any updates to e.g. Pods anymore.
	var etcdMemberToBeDeleted *etcd.Member
	for _, member := range controlPlane.EtcdMembers {
		if member.Name == etcdMemberNameToBeDeleted {
			etcdMemberToBeDeleted = member
			break
		}
	}
	if etcdMemberToBeDeleted != nil {
		if err := workloadCluster.RemoveEtcdMember(ctx, etcdMemberToBeDeleted, controlPlane.Nodes); err != nil {
			return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to remove etcd member for deleting Machine %s", klog.KObj(deletingMachine))
		}
	}

	if err := r.removePreTerminateHookAnnotationFromMachine(ctx, deletingMachine); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("Waiting for Machines to be deleted", "Machines", klog.KObjSlice(controlPlane.Machines.Filter(collections.HasDeletionTimestamp).UnsortedList()))
	return ctrl.Result{RequeueAfter: deleteRequeueAfter}, nil
}

func (r *Reconciler) tryInferMemberToBeDeleted(controlPlane *pkg.ControlPlane, deletingMachine *clusterv1.Machine) string {
	expectedMembers := sets.New[string]()
	unexpectedProvisioningMachine := false
	for _, machine := range controlPlane.Machines {
		if !machine.Status.NodeRef.IsDefined() {
			// Note: the machine being deleted should be the only machine without a node.
			if machine.Name != deletingMachine.Name {
				unexpectedProvisioningMachine = true
			}
			continue
		}
		expectedMembers.Insert(machine.Status.NodeRef.Name)
	}
	unexpectedMembers := sets.New[*etcd.Member]()
	for _, member := range controlPlane.EtcdMembers {
		if expectedMembers.Has(member.Name) {
			continue
		}
		unexpectedMembers.Insert(member)
	}

	// If there is only a single unexpected etcd member, we can assume it is the member hosted
	// on the machine being deleted / still without a node name.
	// This assumption is considered the last option to safely remove the etcd member hosted on the
	// machine before the machine deletion; deleting the member cleanly prevents etcd
	// losing quorum in case we have only two etcd members, one of them hosted on the Machine being deleted.
	// Note: unexpectedProvisioningMachine is a safeguard preventing KCP from making a wrong assumption
	// if there is more than one machine without a node ref, but this should never happen because KCP
	// does only one operation at time.
	// Note: at this point the unexpectedMembers could also be a member without a name, which is usually also a learner.
	// In this case it is ok to remove PreTerminateHookAnnotation hook without removing the etcd member, reconcileEtcdMembers
	// will clean it up at the next reconcile.
	// TODO: it might happen that the member name is assigned after machine deletion; current implementation does
	//  not hadle this edge case; in order to do so (GAP).
	if len(unexpectedMembers) == 1 && !unexpectedProvisioningMachine {
		return unexpectedMembers.UnsortedList()[0].Name
	}

	// If there are no unexpected etcd members, then it is ok to remove the PreTerminateHookAnnotation
	// and continue with deletion.

	// If it was not possible to infer the match and there are still unexpected etcd members, this code
	// should not make unsafe assumptions and defer to reconcileEtcdMembers to clean up in a next reconcile.
	// Note: this approach is considered acceptable because this case should never happen given that
	// KCP does only one operation at time; in the future we might revisit this and call reconcileEtcdMembers
	// directly here to try to clean up all the exceeding members before deleting the machine.
	return ""
}

func (r *Reconciler) forwardEtcdLeadership(ctx context.Context, workloadCluster pkg.WorkloadCluster, controlPlane *pkg.ControlPlane, deletingMachine *clusterv1.Machine) error {
	log := ctrl.LoggerFrom(ctx)
	if controlPlane.EtcdLeader == nil {
		return pkgerrors.New("unable to move etcd leadership, failed to detect etcd leader")
	}

	// No-op if the deleting machine not yet provisioned (we cannot infer the etcd member name yet).
	if deletingMachine.Status.NodeRef.Name == "" {
		return nil
	}

	// No-op if the deleting machine is not the current etcd leader.
	// Note: This works on the assumption that member name is equal to the node name (kubeadm).
	if deletingMachine.Status.NodeRef.Name != controlPlane.EtcdLeader.Name {
		return nil
	}

	// Get candidate machines
	candidateMachines := getCandidatesForEtcdLeadership(controlPlane.Machines, deletingMachine)
	if len(candidateMachines) == 0 {
		return pkgerrors.New("unable to move etcd leadership, no candidate machines for etcd leadership found")
	}

	// Try to move leadership to one of the candidateMachines.
	for _, m := range candidateMachines {
		if err := workloadCluster.ForwardEtcdLeadership(ctx, deletingMachine.Status.NodeRef.Name, m.Status.NodeRef.Name); err != nil {
			log.Error(err, "Failed to move etcd leadership", "currentLeaderMachine", klog.KObj(deletingMachine), "candidateLeaderMachine", klog.KObj(m))
			continue
		}
		log.Info("Moved etcd leadership", "previousLeaderMachine", klog.KObj(deletingMachine), "newLeaderMachine", klog.KObj(m))
		return nil
	}
	return pkgerrors.New("failed to move etcd leadership")
}

func getCandidatesForEtcdLeadership(machines collections.Machines, deletingMachine *clusterv1.Machine) []*clusterv1.Machine {
	// Pick candidate machines to be used as a target to forward leadership to.
	candidateMachines := machines.Filter(collections.And(
		// Machines with a Node (core requirement to reach etcd)
		collections.HasNode(),
		// Machines not deleting (the corresponding etcd member might go away any moment)
		// Note: When this function is called, there should never be a machine with deletion timestamp set other than the deletingMachine
		// unless a manual deletion on a Machine has been performed.
		collections.Not(collections.HasDeletionTimestamp)),
		// The deletingMachine must be excluded from the list
		collections.Not(func(machine *clusterv1.Machine) bool {
			if machine == nil {
				return true
			}
			return machine.Name == deletingMachine.Name && machine.Namespace == deletingMachine.Namespace
		}),
	).UnsortedList()

	// Sort candidates so we can get the "most reliable" candidate first.
	sort.Slice(candidateMachines, func(i, j int) bool {
		// If one of the machine's etcd member is unhealthy, it should go last (forward leadership might fail).
		etcdHealthyI := conditions.IsTrue(candidateMachines[i], controlplanev1.KubeadmControlPlaneMachineEtcdMemberHealthyCondition)
		etcdHealthyJ := conditions.IsTrue(candidateMachines[j], controlplanev1.KubeadmControlPlaneMachineEtcdMemberHealthyCondition)
		if etcdHealthyI && !etcdHealthyJ {
			return true
		}
		if !etcdHealthyI && etcdHealthyJ {
			return false
		}

		// If both machine's etcd member are in the same state, if one of the machine's is marked unhealthy by MHC, it should go last (it will be remediated soon).
		mhcHealthyI := conditions.IsTrue(candidateMachines[i], clusterv1.MachineHealthCheckSucceededCondition)
		mhcHealthyJ := conditions.IsTrue(candidateMachines[j], clusterv1.MachineHealthCheckSucceededCondition)
		if mhcHealthyI && !mhcHealthyJ {
			return true
		}
		if !mhcHealthyI && mhcHealthyJ {
			return false
		}

		// If both machine's etcd member and unhealthy by MHC are in the same state, if one of the machine's is not up-to-date, it should go last (it will be rolled out soon).
		upToDateI := conditions.IsTrue(candidateMachines[i], clusterv1.MachineUpToDateCondition)
		upToDateJ := conditions.IsTrue(candidateMachines[j], clusterv1.MachineUpToDateCondition)
		if upToDateI && !upToDateJ {
			return true
		}
		if !upToDateI && upToDateJ {
			return false
		}

		// If both machine's etcd member, unhealthy by MHC and UpToDate conditions are in the same state, pick the newest machine first.
		return candidateMachines[j].CreationTimestamp.Before(&candidateMachines[i].CreationTimestamp)
	})
	return candidateMachines
}

func machineHasOtherPreTerminateHooks(machine *clusterv1.Machine) bool {
	for k := range machine.Annotations {
		if strings.HasPrefix(k, clusterv1.PreTerminateDeleteHookAnnotationPrefix) && k != controlplanev1.PreTerminateHookCleanupAnnotation {
			return true
		}
	}
	return false
}

func (r *Reconciler) reconcileCertificateExpiries(ctx context.Context, controlPlane *pkg.ControlPlane) error {
	log := ctrl.LoggerFrom(ctx)

	// Return if there are no KCP-owned control-plane machines.
	if controlPlane.Machines.Len() == 0 {
		return nil
	}

	// Return if KCP is not yet initialized (no API server to contact for checking certificate expiration).
	if !ptr.Deref(controlPlane.KCP.Status.Initialization.ControlPlaneInitialized, false) {
		return nil
	}

	// Ignore machines which are being deleted.
	machines := controlPlane.Machines.Filter(collections.Not(collections.HasDeletionTimestamp))

	workloadCluster, err := controlPlane.GetWorkloadCluster(ctx)
	if err != nil {
		return pkgerrors.Wrap(err, "failed to reconcile certificate expiries: cannot get remote client to workload cluster")
	}

	for _, m := range machines {
		log := log.WithValues("Machine", klog.KObj(m))

		kubeadmConfig, ok := controlPlane.GetKubeadmConfig(m.Name)
		if !ok {
			// Skip if the Machine doesn't have a KubeadmConfig.
			continue
		}

		annotations := kubeadmConfig.GetAnnotations()
		if _, ok := annotations[clusterv1.MachineCertificatesExpiryDateAnnotation]; ok {
			// Skip if annotation is already set.
			continue
		}

		if !m.Status.NodeRef.IsDefined() {
			// Skip if the Machine is still provisioning.
			continue
		}
		nodeName := m.Status.NodeRef.Name
		log = log.WithValues("Node", klog.KRef("", nodeName))

		log.V(4).Info("Reconciling certificate expiry")
		certificateExpiry, err := workloadCluster.GetAPIServerCertificateExpiry(ctx, kubeadmConfig, nodeName)
		if err != nil {
			return pkgerrors.Wrapf(err, "failed to reconcile certificate expiry for Machine %s", klog.KObj(m))
		}
		expiry := certificateExpiry.Format(time.RFC3339)

		log.V(2).Info(fmt.Sprintf("Setting certificate expiry date on KubeadmConfig %s", kubeadmConfig.Name), "KubeadmConfig", klog.KObj(kubeadmConfig), "expiryDate", expiry)
		original := kubeadmConfig.DeepCopy()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[clusterv1.MachineCertificatesExpiryDateAnnotation] = expiry
		kubeadmConfig.SetAnnotations(annotations)

		if err := r.Client.Patch(ctx, kubeadmConfig, client.MergeFrom(original)); err != nil {
			return pkgerrors.Wrapf(err, "failed to reconcile certificate expiry for Machine %s", klog.KObj(m))
		}
	}

	return nil
}

func (r *Reconciler) adoptMachines(ctx context.Context, kcp *controlplanev1.KubeadmControlPlane, machines collections.Machines, cluster *clusterv1.Cluster) error {
	log := ctrl.LoggerFrom(ctx)

	// We do an uncached full quorum read against the KCP to avoid re-adopting Machines the garbage collector just intentionally orphaned
	// See https://github.com/kubernetes/kubernetes/issues/42639
	uncached := controlplanev1.KubeadmControlPlane{}
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: kcp.Namespace, Name: kcp.Name}, &uncached)
	if err != nil {
		return pkgerrors.Wrapf(err, "failed to check whether %v/%v was deleted before adoption", kcp.GetNamespace(), kcp.GetName())
	}
	if !uncached.DeletionTimestamp.IsZero() {
		return pkgerrors.Errorf("%v/%v has just been deleted at %v", kcp.GetNamespace(), kcp.GetName(), kcp.GetDeletionTimestamp())
	}

	kcpVersion, err := semver.ParseTolerant(kcp.Spec.Version)
	if err != nil {
		return pkgerrors.Wrapf(err, "failed to parse kubernetes version %q", kcp.Spec.Version)
	}

	for _, m := range machines {
		ref := m.Spec.Bootstrap.ConfigRef

		// TODO instead of returning error here, we should instead Event and add a watch on potentially adoptable Machines
		if !ref.IsDefined() || ref.Kind != "KubeadmConfig" {
			return pkgerrors.Errorf("unable to adopt Machine %v/%v: expected a ConfigRef of kind KubeadmConfig but instead found %v", m.Namespace, m.Name, ref)
		}

		if m.Spec.Version == "" {
			// if the machine's version is not immediately apparent, assume the operator knows what they're doing
			continue
		}

		machineVersion, err := semver.ParseTolerant(m.Spec.Version)
		if err != nil {
			return pkgerrors.Wrapf(err, "failed to parse kubernetes version %q", m.Spec.Version)
		}

		if !util.IsSupportedVersionSkew(kcpVersion, machineVersion) {
			r.recorder.Eventf(kcp, corev1.EventTypeWarning, "AdoptionFailed", "Could not adopt Machine %s/%s: its version (%q) is outside supported +/- one minor version skew from KCP's (%q)", m.Namespace, m.Name, m.Spec.Version, kcp.Spec.Version)
			// avoid returning an error here so we don't cause the KCP controller to spin until the operator clarifies their intent
			return nil
		}
	}

	kcpRef := *metav1.NewControllerRef(kcp, controlplanev1.GroupVersion.WithKind(kubeadmControlPlaneKind))
	for _, m := range machines {
		ref := m.Spec.Bootstrap.ConfigRef
		cfg := &bootstrapv1.KubeadmConfig{}

		if err := r.Client.Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: kcp.Namespace}, cfg); err != nil {
			return err
		}

		if err := r.adoptOwnedSecrets(ctx, kcp, cfg, cluster.Name); err != nil {
			return err
		}

		// No op if OwnerReferences is set and up to date.
		if util.HasExactOwnerRef(m.OwnerReferences, kcpRef) {
			continue
		}

		original := m.DeepCopy()
		m.SetOwnerReferences(util.EnsureOwnerRef(m.GetOwnerReferences(), kcpRef))

		// Note that ValidateOwnerReferences() will reject this patch if another
		// OwnerReference exists with controller=true.
		if err := r.Client.Patch(ctx, m, client.MergeFrom(original)); err != nil {
			return err
		}

		log.Info(fmt.Sprintf("Machine %s adopted", m.Name), "Machine", klog.KObj(m), "reason", "Adoption")
	}
	return nil
}

func (r *Reconciler) adoptOwnedSecrets(ctx context.Context, kcp *controlplanev1.KubeadmControlPlane, currentOwner *bootstrapv1.KubeadmConfig, clusterName string) error {
	secrets := corev1.SecretList{}
	if err := r.Client.List(ctx, &secrets, client.InNamespace(kcp.Namespace), client.MatchingLabels{clusterv1.ClusterNameLabel: clusterName}); err != nil {
		return pkgerrors.Wrap(err, "error finding secrets for adoption")
	}

	kcpRef := *metav1.NewControllerRef(kcp, controlplanev1.GroupVersion.WithKind(kubeadmControlPlaneKind))
	for i := range secrets.Items {
		s := &secrets.Items[i]
		if !util.IsOwnedByObject(s, currentOwner, bootstrapv1.GroupVersion.WithKind("KubeadmConfig").GroupKind()) {
			continue
		}

		// avoid taking ownership of the bootstrap data secret
		if s.Name == currentOwner.Status.DataSecretName {
			continue
		}

		// No op if OwnerReferences is set and up to date.
		if util.HasExactOwnerRef(s.OwnerReferences, kcpRef) {
			continue
		}

		original := s.DeepCopy()
		s.SetOwnerReferences(util.ReplaceOwnerRef(s.GetOwnerReferences(), currentOwner, kcpRef))
		if err := r.Client.Patch(ctx, s, client.MergeFrom(original)); err != nil {
			return pkgerrors.Wrapf(err, "error changing secret %v ownership from KubeadmConfig/%v to KubeadmControlPlane/%v", s.Name, currentOwner.GetName(), kcp.Name)
		}
	}
	return nil
}

// ensureCertificatesOwnerRef ensures an ownerReference to the owner is added on the Secrets holding certificates.
func (r *Reconciler) ensureCertificatesOwnerRef(ctx context.Context, certificates secret.Certificates, owner metav1.OwnerReference) error {
	for _, c := range certificates {
		if c.Secret == nil {
			continue
		}

		original := c.Secret.DeepCopy()
		controller := metav1.GetControllerOf(c.Secret)
		// If the current controller is KCP, ensure the owner reference is up to date.
		// Note: This ensures secrets created prior to v1alpha4 are updated to have the correct owner reference apiVersion.
		if controller != nil && controller.Kind == kubeadmControlPlaneKind {
			c.Secret.SetOwnerReferences(util.EnsureOwnerRef(c.Secret.GetOwnerReferences(), owner))
		}

		// If the Type doesn't match the type used for secrets created by core components continue without altering the owner reference further.
		// Note: This ensures that control plane related secrets created by KubeadmConfig are eventually owned by KCP.
		// TODO: Remove this logic once standalone control plane machines are no longer allowed.
		if c.Secret.Type == clusterv1.ClusterSecretType {
			// Remove the current controller if one exists.
			if controller != nil {
				c.Secret.SetOwnerReferences(util.RemoveOwnerRef(c.Secret.GetOwnerReferences(), *controller))
			}
			c.Secret.SetOwnerReferences(util.EnsureOwnerRef(c.Secret.GetOwnerReferences(), owner))
		}

		if reflect.DeepEqual(original.GetOwnerReferences(), c.Secret.GetOwnerReferences()) {
			continue
		}

		if err := r.Client.Patch(ctx, c.Secret, client.MergeFrom(original)); err != nil {
			return pkgerrors.Wrapf(err, "failed to set ownerReference")
		}
	}
	return nil
}
