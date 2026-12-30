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

// Package preflight provides utils to evaluate MachineSet preflight checks.
package preflight

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/blang/semver/v4"
	pkgerrors "github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/internal/contract"
	"sigs.k8s.io/cluster-api/pkg/features"
)

// RequeueAfter is the interval after which preflight checks are re-evaluated when they are not passing.
const RequeueAfter = 15 * time.Second

// RunChecks runs the given MachineSet preflight checks and returns the messages of the failing checks, if any.
func RunChecks(ctx context.Context, c client.Client, cluster *clusterv1.Cluster, ms *clusterv1.MachineSet, preflightChecks sets.Set[clusterv1.MachineSetPreflightCheck], action string) ([]string, error) {
	// If the MachineSetPreflightChecks feature gate is disabled return early.
	if !features.Gates.Enabled(features.MachineSetPreflightChecks) {
		return nil, nil
	}

	skipped, err := skippedPreflightChecks(ctx, c, ms)
	if err != nil {
		return nil, err
	}

	// If all the preflight checks are skipped then return early.
	if len(preflightChecks) == 0 || skipped.Has(clusterv1.MachineSetPreflightCheckAll) {
		return nil, nil
	}

	// If the cluster does not have a control plane reference then there is nothing to do. Return early.
	if !cluster.Spec.ControlPlaneRef.IsDefined() {
		return nil, nil
	}

	// Get the control plane object.
	controlPlane, err := external.GetObjectFromContractVersionedRef(ctx, c, cluster.Spec.ControlPlaneRef, cluster.Namespace)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to perform %q: failed to perform preflight checks: failed to get ControlPlane %s", action, klog.KRef(cluster.Namespace, cluster.Spec.ControlPlaneRef.Name))
	}
	cpKlogRef := klog.KRef(controlPlane.GetNamespace(), controlPlane.GetName())

	// If the Control Plane version is not set then we are dealing with a control plane that does not support version
	// or a control plane where the version is not set. In both cases we cannot perform any preflight checks as
	// we do not have enough information. Return early.
	cpVersion, err := contract.ControlPlane().Version().Get(controlPlane)
	if err != nil {
		if pkgerrors.Is(err, contract.ErrFieldNotFound) {
			return nil, nil
		}
		return nil, pkgerrors.Wrapf(err, "failed to perform %q: failed to perform preflight checks: failed to get the version of ControlPlane %s", action, cpKlogRef)
	}
	cpSemver, err := semver.ParseTolerant(*cpVersion)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to perform %q: failed to perform preflight checks: failed to parse version %q of ControlPlane %s", action, *cpVersion, cpKlogRef)
	}

	errList := []error{}
	preflightCheckErrs := []string{}
	// Run the control-plane-stable preflight check.
	if shouldRun(preflightChecks, skipped, clusterv1.MachineSetPreflightCheckControlPlaneIsStable) {
		preflightCheckErr, err := controlPlaneStablePreflightCheck(controlPlane, cluster, *cpVersion)
		if err != nil {
			errList = append(errList, err)
		}
		if preflightCheckErr != "" {
			preflightCheckErrs = append(preflightCheckErrs, preflightCheckErr)
		}
	}

	// Check the version skew policies only if version is defined in the MachineSet.
	if ms.Spec.Template.Spec.Version != "" {
		msVersion := ms.Spec.Template.Spec.Version
		msSemver, err := semver.ParseTolerant(msVersion)
		if err != nil {
			return nil, pkgerrors.Wrapf(err, "failed to perform %q: failed to perform preflight checks: failed to parse version %q of MachineSet %s", action, msVersion, klog.KObj(ms))
		}

		// Run the kubernetes-version skew preflight check.
		if shouldRun(preflightChecks, skipped, clusterv1.MachineSetPreflightCheckKubernetesVersionSkew) {
			if preflightCheckErr := kubernetesVersionPreflightCheck(cpSemver, msSemver); preflightCheckErr != "" {
				preflightCheckErrs = append(preflightCheckErrs, preflightCheckErr)
			}
		}

		// Run the kubeadm-version skew preflight check.
		if shouldRun(preflightChecks, skipped, clusterv1.MachineSetPreflightCheckKubeadmVersionSkew) {
			if preflightCheckErr := kubeadmVersionPreflightCheck(cpSemver, msSemver, ms); preflightCheckErr != "" {
				preflightCheckErrs = append(preflightCheckErrs, preflightCheckErr)
			}
		}

		// Run the control plane version skew preflight check.
		if shouldRun(preflightChecks, skipped, clusterv1.MachineSetPreflightCheckControlPlaneVersionSkew) {
			if preflightCheckErr := controlPlaneVersionPreflightCheck(cluster, *cpVersion, msVersion); preflightCheckErr != "" {
				preflightCheckErrs = append(preflightCheckErrs, preflightCheckErr)
			}
		}
	}

	if len(errList) > 0 {
		return nil, pkgerrors.Wrapf(kerrors.NewAggregate(errList), "failed to perform %q: failed to perform preflight checks", action)
	}
	if len(preflightCheckErrs) > 0 {
		return preflightCheckErrs, nil
	}
	return nil, nil
}

func shouldRun(preflightChecks, skippedPreflightChecks sets.Set[clusterv1.MachineSetPreflightCheck], preflightCheck clusterv1.MachineSetPreflightCheck) bool {
	return (preflightChecks.Has(clusterv1.MachineSetPreflightCheckAll) || preflightChecks.Has(preflightCheck)) &&
		(!skippedPreflightChecks.Has(clusterv1.MachineSetPreflightCheckAll) && !skippedPreflightChecks.Has(preflightCheck))
}

func controlPlaneStablePreflightCheck(controlPlane *unstructured.Unstructured, cluster *clusterv1.Cluster, controlPlaneVersion string) (string, error) {
	cpKlogRef := klog.KRef(controlPlane.GetNamespace(), controlPlane.GetName())

	if features.Gates.Enabled(features.ClusterTopology) && cluster.Spec.Topology.IsDefined() {
		// Block when we expect an upgrade to be propagated to the control plane for topology clusters.
		// NOTE: in case the cluster is performing an upgrade, allow creation of machines for the current step.
		hasSameVersionOfCurrentUpgradeStep := false
		if version, ok := cluster.GetAnnotations()[clusterv1.ClusterTopologyUpgradeStepAnnotation]; ok && version != "" {
			hasSameVersionOfCurrentUpgradeStep = version == controlPlaneVersion
		}

		if cluster.Spec.Topology.Version != controlPlaneVersion && !hasSameVersionOfCurrentUpgradeStep {
			v := cluster.Spec.Topology.Version
			if version, ok := cluster.GetAnnotations()[clusterv1.ClusterTopologyUpgradeStepAnnotation]; ok && version != "" {
				v = version
			}
			return fmt.Sprintf("%s %s has a pending version upgrade to %s (%q preflight check failed)", controlPlane.GetKind(), controlPlane.GetName(), v, clusterv1.MachineSetPreflightCheckControlPlaneIsStable), nil
		}
	}

	// Check that the control plane is not provisioning.
	isProvisioning, err := contract.ControlPlane().IsProvisioning(controlPlane)
	if err != nil {
		return "", pkgerrors.Wrapf(err, "failed to perform %q preflight check: failed to check if %s %s is provisioning", clusterv1.MachineSetPreflightCheckControlPlaneIsStable, controlPlane.GetKind(), cpKlogRef)
	}
	if isProvisioning {
		return fmt.Sprintf("%s %s is provisioning (%q preflight check failed)", controlPlane.GetKind(), controlPlane.GetName(), clusterv1.MachineSetPreflightCheckControlPlaneIsStable), nil
	}

	// Check that the control plane is not upgrading.
	isUpgrading, err := contract.ControlPlane().IsUpgrading(controlPlane)
	if err != nil {
		return "", pkgerrors.Wrapf(err, "failed to perform %q preflight check: failed to check if the %s %s is upgrading", clusterv1.MachineSetPreflightCheckControlPlaneIsStable, controlPlane.GetKind(), cpKlogRef)
	}
	if isUpgrading {
		return fmt.Sprintf("%s %s is upgrading (%q preflight check failed)", controlPlane.GetKind(), controlPlane.GetName(), clusterv1.MachineSetPreflightCheckControlPlaneIsStable), nil
	}

	return "", nil
}

func kubernetesVersionPreflightCheck(cpSemver, msSemver semver.Version) string {
	// Check the Kubernetes version skew policy.
	// => MS minor version cannot be greater than the Control Plane minor version.
	// => MS minor version cannot be outside of the supported skew.
	// Kubernetes skew policy: https://kubernetes.io/releases/version-skew-policy/#kubelet
	if msSemver.Minor > cpSemver.Minor {
		return fmt.Sprintf("MachineSet version (%s) and ControlPlane version (%s) do not conform to the kubernetes version skew policy as MachineSet version is higher than ControlPlane version (%q preflight check failed)", msSemver.String(), cpSemver.String(), clusterv1.MachineSetPreflightCheckKubernetesVersionSkew)
	}
	minorSkew := uint64(3)
	if msSemver.Minor < cpSemver.Minor-minorSkew {
		return fmt.Sprintf("MachineSet version (%s) and ControlPlane version (%s) do not conform to the kubernetes version skew policy as MachineSet version is more than %d minor versions older than the ControlPlane version (%q preflight check failed)", msSemver.String(), cpSemver.String(), minorSkew, clusterv1.MachineSetPreflightCheckKubernetesVersionSkew)
	}

	return ""
}

func kubeadmVersionPreflightCheck(cpSemver, msSemver semver.Version, ms *clusterv1.MachineSet) string {
	// If the bootstrap.configRef is nil return early.
	if !ms.Spec.Template.Spec.Bootstrap.ConfigRef.IsDefined() {
		return ""
	}

	// If using kubeadm bootstrap provider, check the kubeadm version skew policy.
	// => MS version should match (major+minor) the Control Plane version.
	// kubeadm skew policy: https://kubernetes.io/docs/setup/production-environment/tools/kubeadm/create-cluster-kubeadm/#kubeadm-s-skew-against-kubeadm
	bootstrapConfigRef := ms.Spec.Template.Spec.Bootstrap.ConfigRef
	kubeadmBootstrapProviderUsed := bootstrapConfigRef.Kind == "KubeadmConfigTemplate" &&
		bootstrapConfigRef.APIGroup == bootstrapv1.GroupVersion.Group
	if kubeadmBootstrapProviderUsed {
		if cpSemver.Minor != msSemver.Minor {
			return fmt.Sprintf("MachineSet version (%s) and ControlPlane version (%s) do not conform to kubeadm version skew policy as kubeadm only supports joining with the same major+minor version as the control plane (%q preflight check failed)", msSemver.String(), cpSemver.String(), clusterv1.MachineSetPreflightCheckKubeadmVersionSkew)
		}
	}
	return ""
}

func controlPlaneVersionPreflightCheck(cluster *clusterv1.Cluster, cpVersion, msVersion string) string {
	if features.Gates.Enabled(features.ClusterTopology) && cluster.Spec.Topology.IsDefined() {
		if cpVersion != msVersion {
			return fmt.Sprintf("MachineSet version (%s) is not yet the same as the ControlPlane version (%s), waiting for version to be propagated to the MachineSet (%q preflight check failed)", msVersion, cpVersion, clusterv1.MachineSetPreflightCheckControlPlaneVersionSkew)
		}
	}

	return ""
}

func skippedPreflightChecks(ctx context.Context, c client.Client, ms *clusterv1.MachineSet) (sets.Set[clusterv1.MachineSetPreflightCheck], error) {
	skipped := sets.Set[clusterv1.MachineSetPreflightCheck]{}
	if ms == nil {
		return skipped, nil
	}

	// Try to read skip annotation from MachineSet.
	skip := ms.Annotations[clusterv1.MachineSetSkipPreflightChecksAnnotation]

	// Fallback to try to read skip annotation from BootstrapConfigTemplate.
	if skip == "" && ms.Spec.Template.Spec.Bootstrap.ConfigRef.IsDefined() {
		_, bootstrapRefGVK, err := contract.GetGVKFromGK(ctx, c, ms.Spec.Template.Spec.Bootstrap.ConfigRef.GroupKind())
		if err != nil {
			return nil, pkgerrors.Wrapf(err, "failed to read %s annotation", clusterv1.MachineSetSkipPreflightChecksAnnotation)
		}
		templateRef := &corev1.ObjectReference{
			APIVersion: bootstrapRefGVK.GroupVersion().String(),
			Kind:       bootstrapRefGVK.Kind,
			Namespace:  ms.Namespace,
			Name:       ms.Spec.Template.Spec.Bootstrap.ConfigRef.Name,
		}
		template, err := external.Get(ctx, c, templateRef)
		if err != nil {
			return nil, pkgerrors.Wrapf(err, "failed to read %s annotation", clusterv1.MachineSetSkipPreflightChecksAnnotation)
		}
		skip = template.GetAnnotations()[clusterv1.MachineSetSkipPreflightChecksAnnotation]
	}

	// Return early if skip annotation is not set
	if skip == "" {
		return skipped, nil
	}

	skippedList := strings.Split(skip, ",")
	for i := range skippedList {
		skipped.Insert(clusterv1.MachineSetPreflightCheck(strings.TrimSpace(skippedList[i])))
	}
	return skipped, nil
}
