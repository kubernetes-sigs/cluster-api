/*
Copyright 2020 The Kubernetes Authors.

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

package clusterresourceset

import (
	"context"
	"fmt"
	"time"

	pkgerrors "github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/source"

	addonsv1 "sigs.k8s.io/cluster-api/api/addons/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	resourcepredicates "sigs.k8s.io/cluster-api/core/reconcilers/clusterresourceset/predicates"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	capicontrollerutil "sigs.k8s.io/cluster-api/util/controller"
	"sigs.k8s.io/cluster-api/util/finalizers"
	logutil "sigs.k8s.io/cluster-api/util/log"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/cluster-api/util/predicates"
)

// ErrSecretTypeNotSupported signals that a Secret is not supported.
var ErrSecretTypeNotSupported = pkgerrors.New("unsupported secret type")

// logRateLimitInterval is the interval at which log lines repeated on every reconcile while waiting for something are logged.
const logRateLimitInterval = time.Minute

// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;patch;update;delete
// +kubebuilder:rbac:groups=addons.cluster.x-k8s.io,resources=*,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=addons.cluster.x-k8s.io,resources=clusterresourcesets/status;clusterresourcesets/finalizers,verbs=get;update;patch

// Reconciler reconciles a ClusterResourceSet object.
type Reconciler struct {
	Client       client.Client
	ClusterCache clustercache.ClusterCache

	// WatchFilterValue is the label value used to filter events prior to reconciliation.
	WatchFilterValue string

	logRateLimiter *logutil.Limiter
}

// SetupWithManager sets up the reconciler with the Manager.
func (r *Reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, options controller.Options, partialSecretCache ctrlcache.Cache) error {
	if r.Client == nil || r.ClusterCache == nil {
		return pkgerrors.New("Client and ClusterCache must not be nil")
	}

	predicateLog := ctrl.LoggerFrom(ctx).WithValues("controller", "clusterresourceset")
	err := capicontrollerutil.NewControllerManagedBy(mgr, predicateLog).
		For(&addonsv1.ClusterResourceSet{}).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(r.clusterToClusterResourceSet),
		).
		WatchesRawSource(r.ClusterCache.GetClusterSource("clusterresourceset", r.clusterToClusterResourceSet)).
		WatchesMetadata(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(
				resourceToClusterResourceSetFunc[client.Object](r.Client),
			),
			resourcepredicates.TypedResourceCreateOrUpdate[client.Object](predicateLog),
		).
		WatchesRawSource(source.Kind(
			partialSecretCache,
			&metav1.PartialObjectMetadata{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Secret",
					APIVersion: "v1",
				},
			},
			handler.TypedEnqueueRequestsFromMapFunc(
				resourceToClusterResourceSetFunc[*metav1.PartialObjectMetadata](r.Client),
			),
			predicates.TypedAll(mgr.GetScheme(), predicateLog,
				predicates.TypedResourceIsChanged[*metav1.PartialObjectMetadata](mgr.GetScheme(), predicateLog),
				resourcepredicates.TypedResourceCreateOrUpdate[*metav1.PartialObjectMetadata](predicateLog),
			),
		)).
		WithOptions(options).
		WithEventFilter(predicates.ResourceHasFilterLabel(mgr.GetScheme(), predicateLog, r.WatchFilterValue)).
		Complete(ctx, r)
	if err != nil {
		return pkgerrors.Wrap(err, "failed setting up with a controller manager")
	}

	r.logRateLimiter = logutil.New(ctx)
	return nil
}

// Reconcile reconciles the passed in object.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	log := ctrl.LoggerFrom(ctx)

	// Fetch the ClusterResourceSet instance.
	clusterResourceSet := &addonsv1.ClusterResourceSet{}
	if err := r.Client.Get(ctx, req.NamespacedName, clusterResourceSet); err != nil {
		if apierrors.IsNotFound(err) {
			// Object not found, return.  Created objects are automatically garbage collected.
			// For additional cleanup logic use finalizers.
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		return ctrl.Result{}, err
	}

	// Add finalizer first if not set to avoid the race condition between init and delete.
	if finalizerAdded, err := finalizers.EnsureFinalizer(ctx, r.Client, clusterResourceSet, addonsv1.ClusterResourceSetFinalizer); err != nil || finalizerAdded {
		return ctrl.Result{}, err
	}

	// Initialize the patch helper.
	patchHelper, err := patch.NewHelper(clusterResourceSet, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	if isPaused, requeue, err := paused.EnsurePausedCondition(ctx, r.Client, nil, clusterResourceSet); err != nil || isPaused || requeue {
		return ctrl.Result{}, err
	}

	defer func() {
		// Always attempt to patch the object and status after each reconciliation.
		// Patch ObservedGeneration only if the reconciliation completed successfully.
		patchOpts := []patch.Option{
			patch.WithOwnedV1Beta1Conditions{Conditions: []clusterv1.ConditionType{
				addonsv1.ResourcesAppliedV1Beta1Condition,
			}},
			patch.WithOwnedConditions{Conditions: []string{
				clusterv1.PausedCondition,
				addonsv1.ClusterResourceSetResourcesAppliedCondition,
			}},
		}
		if reterr == nil {
			patchOpts = append(patchOpts, patch.WithStatusObservedGeneration{})
		}
		if err := patchHelper.Patch(ctx, clusterResourceSet, patchOpts...); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()

	clusters, err := r.getClustersByClusterResourceSetSelector(ctx, clusterResourceSet)
	if err != nil {
		log.Error(err, "Failed fetching clusters that matches ClusterResourceSet labels", "ClusterResourceSet", klog.KObj(clusterResourceSet))
		v1beta1conditions.MarkFalse(clusterResourceSet, addonsv1.ResourcesAppliedV1Beta1Condition, addonsv1.ClusterMatchFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
		conditions.Set(clusterResourceSet, metav1.Condition{
			Type:    addonsv1.ClusterResourceSetResourcesAppliedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  addonsv1.ClusterResourceSetResourcesAppliedInternalErrorReason,
			Message: "Please check controller logs for errors",
		})
		return ctrl.Result{}, err
	}

	// Handle deletion reconciliation loop.
	if !clusterResourceSet.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.reconcileDelete(ctx, clusters, clusterResourceSet)
	}

	errs := []error{}
	clustersWaitingForConnection := []*clusterv1.Cluster{}
	for _, cluster := range clusters {
		waitingForConnection, err := r.ApplyClusterResourceSet(ctx, cluster, clusterResourceSet)
		if err != nil {
			errs = append(errs, err)
		}
		if waitingForConnection {
			clustersWaitingForConnection = append(clustersWaitingForConnection, cluster)
		}
	}

	// Note: The ResourcesApplied conditions are set after all the clusters have been processed, because they surface
	// whether resources are applied to all matching clusters.
	// Note: Errors take precedence, ApplyClusterResourceSet already set the conditions for them.
	if len(errs) == 0 && len(clusters) > 0 {
		if len(clustersWaitingForConnection) > 0 {
			v1beta1conditions.MarkFalse(clusterResourceSet, addonsv1.ResourcesAppliedV1Beta1Condition, addonsv1.RemoteClusterClientFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", waitingForConnectionMessage(clustersWaitingForConnection))
			conditions.Set(clusterResourceSet, metav1.Condition{
				Type:    addonsv1.ClusterResourceSetResourcesAppliedCondition,
				Status:  metav1.ConditionFalse,
				Reason:  addonsv1.ClusterResourceSetResourcesNotAppliedReason,
				Message: waitingForConnectionMessage(clustersWaitingForConnection),
			})
		} else {
			v1beta1conditions.MarkTrue(clusterResourceSet, addonsv1.ResourcesAppliedV1Beta1Condition)
			conditions.Set(clusterResourceSet, metav1.Condition{
				Type:   addonsv1.ClusterResourceSetResourcesAppliedCondition,
				Status: metav1.ConditionTrue,
				Reason: addonsv1.ClusterResourceSetResourcesAppliedReason,
			})
		}
	}

	// Return an aggregated error if errors occurred.
	if len(errs) > 0 {
		// When there are more than one ClusterResourceSet targeting the same cluster,
		// there might be conflict when reconciling those ClusterResourceSet in parallel because they all try to
		// patch the same ClusterResourceSetBinding Object.
		// In case of patching conflicts we don't want to go on exponential backoff, otherwise it might take an
		// arbitrary long time to get to stable state due to the backoff delay quickly growing.
		// Instead, we are requeueing with an interval to make the system a little bit more predictable (and stabilize tests).
		// NOTE: Conflicts happens mostly when ClusterResourceSetBinding is initialized / an entry is added for each
		// cluster resource set targeting the same cluster.
		for _, err := range errs {
			if aggregate, ok := err.(kerrors.Aggregate); ok {
				if len(aggregate.Errors()) == 1 && apierrors.IsConflict(aggregate.Errors()[0]) {
					log.Info("Conflict in patching a ClusterResourceSetBinding that is updated by more than one ClusterResourceSet, requeueing")
					return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
				}
			}
		}
		return ctrl.Result{}, kerrors.NewAggregate(errs)
	}

	return ctrl.Result{}, nil
}

// waitingForConnectionMessage returns the message of the ResourcesApplied condition for the clusters waiting for
// connection, listing at most 3 of them.
func waitingForConnectionMessage(clusters []*clusterv1.Cluster) string {
	kind := "Cluster"
	if len(clusters) > 1 {
		kind = "Clusters"
	}
	return fmt.Sprintf("Waiting for connection to %s %s to apply resources", kind, logutil.ListToString(clusters, func(c *clusterv1.Cluster) string { return c.Name }, 3))
}

// reconcileDelete removes the deleted ClusterResourceSet from all the ClusterResourceSetBindings it is added to.
func (r *Reconciler) reconcileDelete(ctx context.Context, clusters []*clusterv1.Cluster, crs *addonsv1.ClusterResourceSet) error {
	for _, cluster := range clusters {
		log := ctrl.LoggerFrom(ctx, "Cluster", klog.KObj(cluster))

		clusterResourceSetBinding := &addonsv1.ClusterResourceSetBinding{}
		clusterResourceSetBindingKey := client.ObjectKey{
			Namespace: cluster.Namespace,
			Name:      cluster.Name,
		}
		if err := r.Client.Get(ctx, clusterResourceSetBindingKey, clusterResourceSetBinding); err != nil {
			if !apierrors.IsNotFound(err) {
				return pkgerrors.Wrapf(err, "failed to get ClusterResourceSetBinding during ClusterResourceSet deletion")
			}
			controllerutil.RemoveFinalizer(crs, addonsv1.ClusterResourceSetFinalizer)
			return nil
		}

		original := clusterResourceSetBinding.DeepCopy()
		clusterResourceSetBinding.RemoveBinding(crs)
		clusterResourceSetBinding.OwnerReferences = util.RemoveOwnerRef(clusterResourceSetBinding.GetOwnerReferences(), metav1.OwnerReference{
			APIVersion: addonsv1.GroupVersion.String(),
			Kind:       "ClusterResourceSet",
			Name:       crs.Name,
		})

		// If CRS list is empty in the binding, delete the binding else
		// attempt to Patch the ClusterResourceSetBinding object after delete reconciliation if there is at least 1 binding left.
		if len(clusterResourceSetBinding.Spec.Bindings) == 0 {
			if err := r.Client.Delete(ctx, clusterResourceSetBinding); err != nil {
				log.Error(err, "Failed to delete empty ClusterResourceSetBinding")
			}
		} else if err := r.Client.Patch(ctx, clusterResourceSetBinding, client.MergeFrom(original)); err != nil {
			return err
		}
	}

	controllerutil.RemoveFinalizer(crs, addonsv1.ClusterResourceSetFinalizer)
	return nil
}

// getClustersByClusterResourceSetSelector fetches Clusters matched by the ClusterResourceSet's label selector that are in the same namespace as the ClusterResourceSet object.
func (r *Reconciler) getClustersByClusterResourceSetSelector(ctx context.Context, clusterResourceSet *addonsv1.ClusterResourceSet) ([]*clusterv1.Cluster, error) {
	log := ctrl.LoggerFrom(ctx)

	clusterList := &clusterv1.ClusterList{}
	selector, err := metav1.LabelSelectorAsSelector(&clusterResourceSet.Spec.ClusterSelector)
	if err != nil {
		return nil, pkgerrors.Wrap(err, "unable to convert selector")
	}

	// If a ClusterResourceSet has a nil or empty selector, it should match nothing, not everything.
	if selector.Empty() {
		log.Info("Empty ClusterResourceSet selector: No clusters are selected.")
		return nil, nil
	}

	if err := r.Client.List(ctx, clusterList, client.InNamespace(clusterResourceSet.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, pkgerrors.Wrap(err, "failed to list clusters")
	}

	clusters := []*clusterv1.Cluster{}
	for i := range clusterList.Items {
		c := &clusterList.Items[i]
		if c.DeletionTimestamp.IsZero() {
			clusters = append(clusters, c)
		}
	}
	return clusters, nil
}

// ApplyClusterResourceSet applies resources in a ClusterResourceSet to a Cluster. Once applied, a record will be added to the
// cluster's ClusterResourceSetBinding.
// In ApplyOnce strategy, resources are applied only once to a particular cluster. ClusterResourceSetBinding is used to check if a resource is applied before.
// It applies resources best effort and continue on scenarios like: unsupported resource types, failure during creation, missing resources.
// In Reconcile strategy, resources are re-applied to a particular cluster when their definition changes. The hash in ClusterResourceSetBinding is used to check
// if a resource has changed or not.
// If the connection to the cluster is down and a resource that needs to be applied was never applied to the cluster,
// it returns waitingForConnection true.
// TODO: If a resource already exists in the cluster but not applied by ClusterResourceSet, the resource will be updated ?
func (r *Reconciler) ApplyClusterResourceSet(ctx context.Context, cluster *clusterv1.Cluster, clusterResourceSet *addonsv1.ClusterResourceSet) (waitingForConnection bool, rerr error) {
	log := ctrl.LoggerFrom(ctx, "Cluster", klog.KObj(cluster))
	ctx = ctrl.LoggerInto(ctx, log)

	// Iterate all resources and ensure an ownerReference to the clusterResourceSet is on the resource.
	// NOTE: we have to do this before getting a remote client, otherwise owner reference won't be created until it is
	// possible to connect to the remote cluster.
	errList := []error{}
	objList := make([]*unstructured.Unstructured, len(clusterResourceSet.Spec.Resources))
	for i, resource := range clusterResourceSet.Spec.Resources {
		unstructuredObj, err := r.getResource(ctx, resource, cluster.GetNamespace())
		if err != nil {
			if pkgerrors.Is(err, ErrSecretTypeNotSupported) {
				v1beta1conditions.MarkFalse(clusterResourceSet, addonsv1.ResourcesAppliedV1Beta1Condition, addonsv1.WrongSecretTypeV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
				conditions.Set(clusterResourceSet, metav1.Condition{
					Type:    addonsv1.ClusterResourceSetResourcesAppliedCondition,
					Status:  metav1.ConditionFalse,
					Reason:  addonsv1.ClusterResourceSetResourcesAppliedWrongSecretTypeReason,
					Message: fmt.Sprintf("Secret type of resource %s is not supported", resource.Name),
				})
			} else {
				v1beta1conditions.MarkFalse(clusterResourceSet, addonsv1.ResourcesAppliedV1Beta1Condition, addonsv1.RetrievingResourceFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
				conditions.Set(clusterResourceSet, metav1.Condition{
					Type:    addonsv1.ClusterResourceSetResourcesAppliedCondition,
					Status:  metav1.ConditionFalse,
					Reason:  addonsv1.ClusterResourceSetResourcesAppliedInternalErrorReason,
					Message: "Please check controller logs for errors",
				})

				// Continue without adding the error to the aggregate if we can't find the resource.
				if apierrors.IsNotFound(err) {
					continue
				}
			}
			errList = append(errList, err)
			continue
		}

		// Ensure an ownerReference to the clusterResourceSet is on the resource.
		if err := r.ensureResourceOwnerRef(ctx, clusterResourceSet, unstructuredObj); err != nil {
			log.Error(err, "Failed to add ClusterResourceSet as resource owner reference",
				"Resource type", unstructuredObj.GetKind(), "Resource name", unstructuredObj.GetName())
			errList = append(errList, err)
		}
		objList[i] = unstructuredObj
	}
	if len(errList) > 0 {
		return false, kerrors.NewAggregate(errList)
	}

	// Get ClusterResourceSetBinding object for the cluster.
	clusterResourceSetBinding, err := r.getOrCreateClusterResourceSetBinding(ctx, cluster, clusterResourceSet)
	if err != nil {
		return false, err
	}

	patch := client.MergeFromWithOptions(clusterResourceSetBinding.DeepCopy(), client.MergeFromWithOptimisticLock{})

	defer func() {
		// Always attempt to Patch the ClusterResourceSetBinding object after each reconciliation.
		// Note only the ClusterResourceSetBinding spec will be patched as it does not have a status field, and so
		// using the patch helper is unnecessary.
		if err := r.Client.Patch(ctx, clusterResourceSetBinding, patch); err != nil {
			rerr = kerrors.NewAggregate([]error{rerr, pkgerrors.Wrapf(err, "failed to patch ClusterResourceSetBinding %s", klog.KObj(clusterResourceSetBinding))})
		}
	}()

	// Ensure that the owner references are set on the ClusterResourceSetBinding.
	clusterResourceSetBinding.SetOwnerReferences(util.EnsureOwnerRef(clusterResourceSetBinding.GetOwnerReferences(), metav1.OwnerReference{
		APIVersion: addonsv1.GroupVersion.String(),
		Kind:       "ClusterResourceSet",
		Name:       clusterResourceSet.Name,
		UID:        clusterResourceSet.UID,
	}))

	resourceSetBinding := clusterResourceSetBinding.GetOrCreateBinding(clusterResourceSet)

	// Compute what has to be applied before getting a remote client, so it is possible to decide
	// what to do when the connection to the cluster is down.
	resourceScopes := make([]resourceReconcileScope, len(clusterResourceSet.Spec.Resources))
	for i, resource := range clusterResourceSet.Spec.Resources {
		unstructuredObj := objList[i]
		if unstructuredObj == nil {
			// Continue without adding the error to the aggregate if we can't find the resource.
			continue
		}

		resourceScope, err := reconcileScopeForResource(clusterResourceSet, resource, resourceSetBinding, unstructuredObj)
		if err != nil {
			resourceSetBinding.SetBinding(addonsv1.ResourceBinding{
				ResourceRef:     resource,
				Hash:            "",
				Applied:         new(false),
				LastAppliedTime: metav1.Time{Time: time.Now().UTC()},
			})

			errList = append(errList, err)
			continue
		}
		resourceScopes[i] = resourceScope
	}

	// Short circuit if the connection to the cluster is down, because resources cannot be applied.
	// Note: It is not required to requeue, because the controller will get an event as soon as the connection is created.
	if len(errList) == 0 && !r.ClusterCache.Connected(ctx, util.ObjectKey(cluster)) {
		resourcesToReconcile := false
		for i, resourceScope := range resourceScopes {
			if resourceScope == nil || !resourceScope.needsApply() {
				continue
			}
			// The ResourcesApplied condition surfaces whether resources are applied to all matching clusters, so it reports
			// clusters waiting for connection only if a resource was never applied to them.
			if !resourceSetBinding.IsApplied(clusterResourceSet.Spec.Resources[i]) {
				return true, nil
			}
			resourcesToReconcile = true
		}

		// Note: Resources that were already applied at least once, but must be applied again because they changed
		// (Reconcile strategy), are only logged, because they are still applied to the cluster.
		if resourcesToReconcile {
			r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, waitingForConnectionKey(clusterResourceSet, cluster), "Waiting for connection to reconcile ClusterResourceSet resources")
		}
		return false, nil
	}
	r.logRateLimiter.Forget(waitingForConnectionKey(clusterResourceSet, cluster))

	remoteClient, err := r.ClusterCache.GetClient(ctx, util.ObjectKey(cluster))
	if err != nil {
		v1beta1conditions.MarkFalse(clusterResourceSet, addonsv1.ResourcesAppliedV1Beta1Condition, addonsv1.RemoteClusterClientFailedV1Beta1Reason, clusterv1.ConditionSeverityError, "%s", err.Error())
		conditions.Set(clusterResourceSet, metav1.Condition{
			Type:    addonsv1.ClusterResourceSetResourcesAppliedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  clusterv1.InternalErrorReason,
			Message: "Please check controller logs for errors",
		})
		return false, err
	}

	// Iterate all resources and apply them to the cluster and update the resource status in the ClusterResourceSetBinding object.
	for i, resource := range clusterResourceSet.Spec.Resources {
		resourceScope := resourceScopes[i]
		if resourceScope == nil {
			// Continue, errors for resources that could not be retrieved or parsed are already handled.
			continue
		}

		if !resourceScope.needsApply() {
			continue
		}

		// Set status in ClusterResourceSetBinding in case of early continue due to a failure.
		// Set only when resource is retrieved successfully.
		resourceSetBinding.SetBinding(addonsv1.ResourceBinding{
			ResourceRef:     resource,
			Hash:            "",
			Applied:         new(false),
			LastAppliedTime: metav1.Time{Time: time.Now().UTC()},
		})

		// Apply all values in the key-value pair of the resource to the cluster.
		// As there can be multiple key-value pairs in a resource, each value may have multiple objects in it.
		isSuccessful := true
		if err := resourceScope.apply(ctx, remoteClient); err != nil {
			isSuccessful = false
			log.Error(err, "Failed to apply ClusterResourceSet resource", resource.Kind, klog.KRef(clusterResourceSet.Namespace, resource.Name))
			v1beta1conditions.MarkFalse(clusterResourceSet, addonsv1.ResourcesAppliedV1Beta1Condition, addonsv1.ApplyFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "%s", err.Error())
			conditions.Set(clusterResourceSet, metav1.Condition{
				Type:    addonsv1.ClusterResourceSetResourcesAppliedCondition,
				Status:  metav1.ConditionFalse,
				Reason:  addonsv1.ClusterResourceSetResourcesNotAppliedReason,
				Message: "Failed to apply ClusterResourceSet resources to Cluster",
			})
			errList = append(errList, err)
		}

		resourceSetBinding.SetBinding(addonsv1.ResourceBinding{
			ResourceRef:     resource,
			Hash:            resourceScope.hash(),
			Applied:         new(isSuccessful),
			LastAppliedTime: metav1.Time{Time: time.Now().UTC()},
		})
	}
	if len(errList) > 0 {
		return false, kerrors.NewAggregate(errList)
	}

	return false, nil
}

func waitingForConnectionKey(clusterResourceSet *addonsv1.ClusterResourceSet, cluster *clusterv1.Cluster) logutil.Key {
	return logutil.NewKey("WaitingForConnection", logutil.WithObjects(clusterResourceSet, cluster))
}

// getResource retrieves the requested resource and convert it to unstructured type.
// Unsupported resource kinds are not denied by validation webhook, hence no need to check here.
// Only supports Secrets/Configmaps as resource types and allow using resources in the same namespace with the cluster.
func (r *Reconciler) getResource(ctx context.Context, resourceRef addonsv1.ResourceRef, namespace string) (*unstructured.Unstructured, error) {
	resourceName := types.NamespacedName{Name: resourceRef.Name, Namespace: namespace}

	var resourceInterface any
	switch resourceRef.Kind {
	case string(addonsv1.ConfigMapClusterResourceSetResourceKind):
		resourceConfigMap, err := getConfigMap(ctx, r.Client, resourceName)
		if err != nil {
			return nil, err
		}

		resourceInterface = resourceConfigMap.DeepCopyObject()
	case string(addonsv1.SecretClusterResourceSetResourceKind):
		resourceSecret, err := getSecret(ctx, r.Client, resourceName)
		if err != nil {
			return nil, err
		}

		if resourceSecret.Type != addonsv1.ClusterResourceSetSecretType {
			return nil, ErrSecretTypeNotSupported
		}
		resourceInterface = resourceSecret.DeepCopyObject()
	}

	raw := &unstructured.Unstructured{}
	err := r.Client.Scheme().Convert(resourceInterface, raw, nil)
	if err != nil {
		return nil, err
	}

	return raw, nil
}

// ensureResourceOwnerRef adds the ClusterResourceSet as a OwnerReference to the resource.
func (r *Reconciler) ensureResourceOwnerRef(ctx context.Context, clusterResourceSet *addonsv1.ClusterResourceSet, resource *unstructured.Unstructured) error {
	newRef := metav1.OwnerReference{
		APIVersion: addonsv1.GroupVersion.String(),
		Kind:       clusterResourceSet.GroupVersionKind().Kind,
		Name:       clusterResourceSet.GetName(),
		UID:        clusterResourceSet.GetUID(),
	}
	if util.HasExactOwnerRef(resource.GetOwnerReferences(), newRef) {
		return nil
	}

	original := resource.DeepCopy()
	resource.SetOwnerReferences(util.EnsureOwnerRef(resource.GetOwnerReferences(), newRef))
	return r.Client.Patch(ctx, resource, client.MergeFrom(original))
}

// clusterToClusterResourceSet is mapper function that maps clusters to ClusterResourceSet.
func (r *Reconciler) clusterToClusterResourceSet(ctx context.Context, o client.Object) []ctrl.Request {
	result := []ctrl.Request{}

	cluster, ok := o.(*clusterv1.Cluster)
	if !ok {
		panic(fmt.Sprintf("Expected a Cluster but got a %T", o))
	}

	resourceList := &addonsv1.ClusterResourceSetList{}
	if err := r.Client.List(ctx, resourceList, client.InNamespace(cluster.Namespace)); err != nil {
		return nil
	}

	labels := labels.Set(cluster.GetLabels())
	for i := range resourceList.Items {
		rs := &resourceList.Items[i]

		selector, err := metav1.LabelSelectorAsSelector(&rs.Spec.ClusterSelector)
		if err != nil {
			return nil
		}

		// If a ClusterResourceSet has a nil or empty selector, it should match nothing, not everything.
		if selector.Empty() {
			return nil
		}

		if !selector.Matches(labels) {
			continue
		}

		name := client.ObjectKey{Namespace: rs.Namespace, Name: rs.Name}
		result = append(result, ctrl.Request{NamespacedName: name})
	}
	return result
}

// resourceToClusterResourceSetFunc returns a typed mapper function that maps resources to ClusterResourceSet.
func resourceToClusterResourceSetFunc[T client.Object](ctrlClient client.Client) handler.TypedMapFunc[T, ctrl.Request] {
	return func(ctx context.Context, o T) []ctrl.Request {
		result := []ctrl.Request{}

		// Add all ClusterResourceSet owners.
		for _, owner := range o.GetOwnerReferences() {
			if owner.Kind == "ClusterResourceSet" {
				name := client.ObjectKey{Namespace: o.GetNamespace(), Name: owner.Name}
				result = append(result, ctrl.Request{NamespacedName: name})
			}
		}

		// If there is any ClusterResourceSet owner, that means the resource is reconciled before,
		// and existing owners are the only matching ClusterResourceSets to this resource, so no need to return all ClusterResourceSets.
		if len(result) > 0 {
			return result
		}

		// Only core group is accepted as resources group
		if o.GetObjectKind().GroupVersionKind().Group != "" {
			return result
		}

		crsList := &addonsv1.ClusterResourceSetList{}
		if err := ctrlClient.List(ctx, crsList, client.InNamespace(o.GetNamespace())); err != nil {
			return nil
		}
		objKind, err := apiutil.GVKForObject(o, ctrlClient.Scheme())
		if err != nil {
			return nil
		}
		for _, crs := range crsList.Items {
			for _, resource := range crs.Spec.Resources {
				if resource.Kind == objKind.Kind && resource.Name == o.GetName() {
					name := client.ObjectKey{Namespace: o.GetNamespace(), Name: crs.Name}
					result = append(result, ctrl.Request{NamespacedName: name})
					break
				}
			}
		}

		return result
	}
}
