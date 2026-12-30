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

	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/internal/util/taints"
	"sigs.k8s.io/cluster-api/pkg/features"
	validationutil "sigs.k8s.io/cluster-api/util/validation"
)

// validateClusterTopology validates the managed topology of a Cluster, on create (oldCluster is nil) and on update.
// (TOPO-1 to TOPO-7 in this file, CLASS-1 to CLASS-7, VER-1 to VER-17, MHC-1 to MHC-6, AUTOSCALER-1 to AUTOSCALER-2 in other files).
func (webhook *Cluster) validateClusterTopology(ctx context.Context, oldCluster, newCluster *clusterv1.Cluster) (admission.Warnings, field.ErrorList) {
	fldPath := field.NewPath("spec", "topology")

	if !features.Gates.Enabled(features.ClusterTopology) {
		return nil, field.ErrorList{field.Forbidden(fldPath,
			"can only be set if the ClusterTopology feature gate is enabled")}
	}

	// Note: The ClusterClass is nil if it doesn't exist. In this case the rules that need it are skipped, because on
	// create the Cluster and its ClusterClass can be created at the same time.
	clusterClass, allWarnings, allErrs := webhook.getClusterClass(ctx, newCluster, fldPath)
	if len(allErrs) > 0 {
		// Note: The topology is not validated if the ClusterClass reference is not set or the ClusterClass can't be read.
		return allWarnings, allErrs
	}

	versionWarnings, versionErrs := webhook.validateClusterTopologyVersions(ctx, oldCluster, newCluster, clusterClass, fldPath)
	allWarnings = append(allWarnings, versionWarnings...)
	allErrs = append(allErrs, versionErrs...)

	healthCheckWarnings, healthCheckErrs := validateClusterTopologyHealthChecks(webhook.MHCProgramCache, newCluster, clusterClass, fldPath)
	allWarnings = append(allWarnings, healthCheckWarnings...)
	allErrs = append(allErrs, healthCheckErrs...)

	allErrs = append(allErrs, webhook.validateClusterTopologyClassRef(ctx, oldCluster, newCluster, clusterClass, fldPath)...)
	allErrs = append(allErrs, validateClusterTopologyAutoscaler(newCluster, clusterClass, fldPath)...)
	allErrs = append(allErrs, validateMachinePoolsFeatureGate(newCluster.Spec.Topology.Workers.MachinePools, fldPath.Child("workers", "machinePools"))...)
	allErrs = append(allErrs, validateClusterTopologyMetadata(newCluster.Spec.Topology, fldPath)...)
	allErrs = append(allErrs, validateClusterTopologyWorkersRollout(newCluster.Spec.Topology, fldPath)...)
	allErrs = append(allErrs, validateClusterTopologyWorkersMachineNaming(newCluster.Spec.Topology, fldPath)...)
	allErrs = append(allErrs, validateClusterTopologyTaints(newCluster.Spec.Topology, fldPath)...)

	return allWarnings, allErrs
}

// validateClusterTopologyMetadata validates the metadata of the control plane, MachineDeployments and MachinePools (TOPO-3).
func validateClusterTopologyMetadata(topology clusterv1.Topology, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList //nolint:prealloc // Not all paths append
	allErrs = append(allErrs, validationutil.ValidateObjectMeta(topology.ControlPlane.Metadata, fldPath.Child("controlPlane", "metadata"))...)
	for _, md := range topology.Workers.MachineDeployments {
		allErrs = append(allErrs, validationutil.ValidateObjectMeta(md.Metadata,
			fldPath.Child("workers", "machineDeployments").Key(md.Name).Child("metadata"),
		)...)
	}
	for _, mp := range topology.Workers.MachinePools {
		allErrs = append(allErrs, validationutil.ValidateObjectMeta(mp.Metadata,
			fldPath.Child("workers", "machinePools").Key(mp.Name).Child("metadata"),
		)...)
	}
	return allErrs
}

// validateClusterTopologyWorkersRollout validates the rollout of the MachineDeployments (TOPO-4).
func validateClusterTopologyWorkersRollout(topology clusterv1.Topology, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList //nolint:prealloc // Not all paths append

	for _, md := range topology.Workers.MachineDeployments {
		fldPath := fldPath.Child("workers", "machineDeployments").Key(md.Name).Child("rollout")
		allErrs = append(allErrs, validateRolloutStrategy(fldPath.Child("strategy"), md.Rollout.Strategy.RollingUpdate.MaxUnavailable, md.Rollout.Strategy.RollingUpdate.MaxSurge)...)
	}

	return allErrs
}

// validateClusterTopologyWorkersMachineNaming validates the machine naming of the MachineDeployments (TOPO-7).
func validateClusterTopologyWorkersMachineNaming(topology clusterv1.Topology, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList //nolint:prealloc // Not all paths append

	for _, md := range topology.Workers.MachineDeployments {
		fldPath := fldPath.Child("workers", "machineDeployments").Key(md.Name).Child("machineNaming")
		allErrs = append(allErrs, validateMDMachineNaming(md.MachineNaming, fldPath)...)
	}

	return allErrs
}

// validateClusterTopologyTaints validates the taints of the control plane, MachineDeployments and MachinePools
// (TOPO-5, TOPO-6).
func validateClusterTopologyTaints(topology clusterv1.Topology, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList //nolint:prealloc // Not all paths append

	allErrs = append(allErrs, taints.ValidateMachineTaints(topology.ControlPlane.Taints, fldPath.Child("controlPlane", "taints"))...)

	for _, md := range topology.Workers.MachineDeployments {
		fldPath := fldPath.Child("workers", "machineDeployments").Key(md.Name).Child("taints")
		allErrs = append(allErrs, taints.ValidateMachineTaints(md.Taints, fldPath)...)
		allErrs = append(allErrs, validateMachineTaintsForWorkers(md.Taints, nil, fldPath)...)
	}

	for _, mp := range topology.Workers.MachinePools {
		fldPath := fldPath.Child("workers", "machinePools").Key(mp.Name).Child("taints")
		allErrs = append(allErrs, validateMachinePoolTaints(mp.Taints, fldPath)...)
	}

	return allErrs
}
