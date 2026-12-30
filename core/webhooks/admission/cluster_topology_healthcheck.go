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
	"fmt"

	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/core/reconcilers/machinehealthcheck/cel"
	"sigs.k8s.io/cluster-api/util/cache"
)

// validateClusterTopologyHealthChecks validates the health checks of the control plane and of the MachineDeployments
// (MHC-1 to MHC-6).
// Note: The rules that need the ClusterClass are skipped if the ClusterClass doesn't exist.
func validateClusterTopologyHealthChecks(mhcProgramCache cache.Cache[cel.ProgramEntry], cluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass, topologyPath *field.Path) (admission.Warnings, field.ErrorList) {
	var allWarnings admission.Warnings
	var allErrs field.ErrorList

	fldPath := topologyPath.Child("controlPlane", "healthCheck")

	// Validate ControlPlane MachineHealthCheck if defined.
	if cluster.Spec.Topology.ControlPlane.HealthCheck.IsDefined() {
		// Ensure ControlPlane does not define a MachineHealthCheck if the ClusterClass does not define MachineInfrastructure.
		if clusterClass != nil && !clusterClass.Spec.ControlPlane.MachineInfrastructure.IsDefined() {
			allErrs = append(allErrs, field.Forbidden(fldPath,
				"can be only set if spec.controlPlane.machineInfrastructure is set in ClusterClass",
			))
		}
		allErrs = append(allErrs, validateMachineHealthCheckNodeStartupTimeoutSeconds(fldPath, cluster.Spec.Topology.ControlPlane.HealthCheck.Checks.NodeStartupTimeoutSeconds)...)
		allErrs = append(allErrs, validateMachineHealthCheckUnhealthyExpressions(mhcProgramCache, fldPath,
			cluster.Spec.Topology.ControlPlane.HealthCheck.Checks.UnhealthyExpressions)...)
		allErrs = append(allErrs, validateMachineHealthCheckUnhealthyLessThanOrEqualTo(fldPath, cluster.Spec.Topology.ControlPlane.HealthCheck.Remediation.TriggerIf.UnhealthyLessThanOrEqualTo)...)
		if cluster.Spec.Topology.ControlPlane.HealthCheck.Enabled != nil && !*cluster.Spec.Topology.ControlPlane.HealthCheck.Enabled {
			allWarnings = append(allWarnings, fmt.Sprintf("%s: checks and remediation are ignored while enabled is false", fldPath))
		}
	}

	// If MachineHealthCheck is explicitly enabled then make sure that a MachineHealthCheck definition is
	// available either in the Cluster topology or in the ClusterClass.
	// (One of these definitions will be used in the controller to create the MachineHealthCheck)

	// Check if the machineHealthCheck is explicitly enabled in the ControlPlaneTopology.
	if cluster.Spec.Topology.ControlPlane.HealthCheck.Enabled != nil && *cluster.Spec.Topology.ControlPlane.HealthCheck.Enabled {
		// Ensure the MHC is defined in at least one of the ControlPlaneTopology of the Cluster or the ControlPlaneClass of the ClusterClass.
		if !cluster.Spec.Topology.ControlPlane.HealthCheck.IsDefined() && clusterClass != nil && !clusterClass.Spec.ControlPlane.HealthCheck.IsDefined() {
			allErrs = append(allErrs, field.Forbidden(fldPath.Child("enabled"),
				fmt.Sprintf("cannot be set to %t as healthCheck definition is not available in the Cluster topology or the ClusterClass", *cluster.Spec.Topology.ControlPlane.HealthCheck.Enabled),
			))
		}
	}

	for i := range cluster.Spec.Topology.Workers.MachineDeployments {
		md := cluster.Spec.Topology.Workers.MachineDeployments[i]
		fldPath := topologyPath.Child("workers", "machineDeployments").Key(md.Name).Child("healthCheck")

		// Validate the MachineDeployment MachineHealthCheck if defined.
		if md.HealthCheck.IsDefined() {
			allErrs = append(allErrs, validateMachineHealthCheckNodeStartupTimeoutSeconds(fldPath, md.HealthCheck.Checks.NodeStartupTimeoutSeconds)...)
			allErrs = append(allErrs, validateMachineHealthCheckUnhealthyExpressions(mhcProgramCache, fldPath,
				md.HealthCheck.Checks.UnhealthyExpressions)...)
			allErrs = append(allErrs, validateMachineHealthCheckUnhealthyLessThanOrEqualTo(fldPath, md.HealthCheck.Remediation.TriggerIf.UnhealthyLessThanOrEqualTo)...)
			allErrs = append(allErrs, validateRemediationMaxInFlight(fldPath.Child("remediation"), md.HealthCheck.Remediation.MaxInFlight)...)
			if md.HealthCheck.Enabled != nil && !*md.HealthCheck.Enabled {
				allWarnings = append(allWarnings, fmt.Sprintf("%s: checks and remediation are ignored while enabled is false", fldPath))
			}
		}

		// If MachineHealthCheck is explicitly enabled then make sure that a MachineHealthCheck definition is
		// available either in the Cluster topology or in the ClusterClass.
		// (One of these definitions will be used in the controller to create the MachineHealthCheck)
		if clusterClass != nil {
			mdClass := machineDeploymentClassOfName(clusterClass, md.Class)
			if mdClass != nil { // Note: we skip handling the nil case here as it is already handled in previous validations.
				// Check if the machineHealthCheck is explicitly enabled in the machineDeploymentTopology.
				if md.HealthCheck.Enabled != nil && *md.HealthCheck.Enabled {
					// Ensure the MHC is defined in at least one of the MachineDeploymentTopology of the Cluster or the MachineDeploymentClass of the ClusterClass.
					if !md.HealthCheck.IsDefined() && !mdClass.HealthCheck.IsDefined() {
						allErrs = append(allErrs, field.Forbidden(fldPath.Child("enabled"),
							fmt.Sprintf("cannot be set to %t as healthCheck definition is not available in the Cluster topology or the ClusterClass", *md.HealthCheck.Enabled),
						))
					}
				}
			}
		}
	}

	return allWarnings, allErrs
}

// machineDeploymentClassOfName find a MachineDeploymentClass of the given name in the provided ClusterClass.
// Returns nil if it can not find one.
func machineDeploymentClassOfName(clusterClass *clusterv1.ClusterClass, name string) *clusterv1.MachineDeploymentClass {
	for _, mdClass := range clusterClass.Spec.Workers.MachineDeployments {
		if mdClass.Class == name {
			return &mdClass
		}
	}
	return nil
}
