/*
Copyright The Kubernetes Authors.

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

package admission

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/internal/topology/check"
	"sigs.k8s.io/cluster-api/util/conditions"
)

// validateClusterTopologyClassRef validates the use of the ClusterClass (CLASS-1 to CLASS-7).
// Note: On create, and when the ClusterClass doesn't exist, only the rules that don't need the ClusterClass run. On
// update the ClusterClass must exist, while on create it is not required because the Cluster and its ClusterClass can
// be created at the same time.
// Note: The old ClusterClass is read here and not resolved as an input of validateClusterTopology, because no other
// rule needs it.
func (webhook *Cluster) validateClusterTopologyClassRef(ctx context.Context, oldCluster, newCluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	if clusterClass != nil {
		allErrs = slices.Concat(
			check.MachineDeploymentTopologiesAreValidAndDefinedInClusterClass(newCluster, clusterClass),
			check.MachinePoolTopologiesAreValidAndDefinedInClusterClass(newCluster, clusterClass),
		)
	}

	switch {
	// If this is a create operation, return (rules comparing with the oldCluster class should not be run).
	case oldCluster == nil:
		return allErrs
	// Cluster class must exist on update, otherwise it is not possible to check if the changes are safe.
	case clusterClass == nil:
		return append(allErrs, field.InternalError(fldPath.Child("classRef"), fmt.Errorf("ClusterClass %s not found", newCluster.GetClassKey())))
	// If this is an update operation, and classRef has been set, return an error unless the `ClusterTopologyUnsafeUpdateClassNameAnnotation` is set.
	case !oldCluster.Spec.Topology.IsDefined() || oldCluster.GetClassKey().Name == "":
		if _, ok := newCluster.Annotations[clusterv1.ClusterTopologyUnsafeUpdateClassNameAnnotation]; ok {
			return allErrs
		}
		return append(allErrs, field.Forbidden(fldPath.Child("classRef"),
			"classRef cannot be set on an existing Cluster"))
	// Cluster class is the same as before, return.
	case oldCluster.GetClassKey() == newCluster.GetClassKey():
		return allErrs
	}

	// Cluster class is changed.
	// Read the oldClusterClass to perform compatibility checks.
	// Note: The old ClusterClass doesn't need to be reconciled, so that a Cluster can be rebased away from a broken ClusterClass.
	oldClusterClass := &clusterv1.ClusterClass{}
	if err := webhook.Client.Get(ctx, oldCluster.GetClassKey(), oldClusterClass); err != nil {
		return append(allErrs, field.Forbidden(fldPath.Child("classRef"),
			fmt.Sprintf("valid ClusterClass with name %q could not be retrieved, change from class %[1]q to class %q cannot be validated. Error: %s", oldCluster.GetClassKey(), newCluster.GetClassKey(), err.Error())))
	}

	return append(allErrs, check.ClusterClassesAreCompatible(oldClusterClass, clusterClass)...)
}

// getClusterClass returns the ClusterClass of the Cluster, or nil if it doesn't exist (CLASS-1, CLASS-2).
// It returns a warning if the ClusterClass doesn't exist or is not reconciled, and an error if the ClusterClass
// reference is not set or the ClusterClass can't be read.
func (webhook *Cluster) getClusterClass(ctx context.Context, cluster *clusterv1.Cluster, fldPath *field.Path) (*clusterv1.ClusterClass, admission.Warnings, field.ErrorList) {
	if cluster.GetClassKey().Name == "" {
		return nil, nil, field.ErrorList{field.Required(fldPath.Child("classRef", "name"), "classRef.name cannot be empty")}
	}

	clusterClass, clusterClassNotReconciled, clusterClassNotFound, err := webhook.pollClusterClassForCluster(ctx, cluster)
	switch {
	case err != nil:
		// Can't read the ClusterClass.
		return nil, nil, field.ErrorList{field.InternalError(fldPath.Child("classRef"), err)}
	case clusterClassNotFound:
		return nil, admission.Warnings{fmt.Sprintf(
			"Cluster refers to ClusterClass %s, but this ClusterClass does not exist. "+
				"Cluster topology has not been fully validated. "+
				"The ClusterClass must be created to reconcile the Cluster", cluster.GetClassKey())}, nil
	case clusterClassNotReconciled:
		return clusterClass, admission.Warnings{fmt.Sprintf(
			"Cluster refers to ClusterClass %s, but this ClusterClass hasn't been successfully reconciled. "+
				"Cluster topology has not been fully validated. "+
				"Please take a look at the ClusterClass status", cluster.GetClassKey())}, nil
	}
	return clusterClass, nil, nil
}

// pollClusterClassForCluster will retry getting the ClusterClass referenced in the Cluster for two seconds.
func (webhook *Cluster) pollClusterClassForCluster(ctx context.Context, cluster *clusterv1.Cluster) (_ *clusterv1.ClusterClass, clusterClassNotReconciled, clusterClassNotFound bool, _ error) {
	var errClusterClassNotReconciled = errors.New("ClusterClass is not successfully reconciled")

	clusterClass := &clusterv1.ClusterClass{}
	var clusterClassPollErr error
	_ = wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		if clusterClassPollErr = webhook.Client.Get(ctx, cluster.GetClassKey(), clusterClass); clusterClassPollErr != nil {
			return false, nil //nolint:nilerr
		}

		if !clusterClassIsReconciled(clusterClass) {
			clusterClassPollErr = errClusterClassNotReconciled
			return false, nil
		}

		clusterClassPollErr = nil
		return true, nil
	})
	if clusterClassPollErr != nil {
		if apierrors.IsNotFound(clusterClassPollErr) {
			return nil, false, true, nil
		}
		if errors.Is(clusterClassPollErr, errClusterClassNotReconciled) {
			// Return ClusterClass if we were able to get it and it's just not reconciled.
			return clusterClass, true, false, nil
		}
		return nil, false, false, clusterClassPollErr
	}
	return clusterClass, false, false, nil
}

// clusterClassIsReconciled returns true if the ClusterClass has been reconciled: its generation is observed and its
// variables are ready.
func clusterClassIsReconciled(clusterClass *clusterv1.ClusterClass) bool {
	// If the clusterClass metadata generation does not match the status observed generation, the ClusterClass has not been successfully reconciled.
	if clusterClass.Generation != clusterClass.Status.ObservedGeneration {
		return false
	}
	// If the clusterClass does not have ClusterClassVariablesReconciled==True, the ClusterClass has not been successfully reconciled.
	// TODO(clusterclass-variables-ready): Use !IsTrue here and in the topology controller, which has the same check.
	if !conditions.Has(clusterClass, clusterv1.ClusterClassVariablesReadyCondition) ||
		conditions.IsFalse(clusterClass, clusterv1.ClusterClassVariablesReadyCondition) {
		return false
	}
	return true
}
