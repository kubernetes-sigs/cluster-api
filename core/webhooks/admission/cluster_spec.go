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
	"net"

	"k8s.io/apimachinery/pkg/api/validate/content"
	"k8s.io/apimachinery/pkg/util/validation/field"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// validateClusterSpec validates the Cluster spec, except the content of the managed topology (SPEC-1 to SPEC-6).
func validateClusterSpec(oldCluster, newCluster *clusterv1.Cluster) field.ErrorList {
	var allErrs field.ErrorList

	// The Cluster name is used as a label value. This check ensures that names which are not valid label values are rejected.
	for _, err := range content.IsLabelValue(newCluster.Name) {
		allErrs = append(allErrs, field.Invalid(field.NewPath("metadata", "name"), newCluster.Name,
			fmt.Sprintf("must be a valid label value %s", err)))
	}

	specPath := field.NewPath("spec")
	if !newCluster.Spec.ControlPlaneRef.IsDefined() && !newCluster.Spec.InfrastructureRef.IsDefined() && !newCluster.Spec.Topology.IsDefined() {
		allErrs = append(allErrs, field.Required(specPath,
			"one of spec.controlPlaneRef, spec.infrastructureRef or spec.topology must be set"))
	}
	if oldCluster != nil && oldCluster.Spec.InfrastructureRef.IsDefined() && !newCluster.Spec.InfrastructureRef.IsDefined() {
		allErrs = append(allErrs, field.Forbidden(specPath.Child("infrastructureRef"),
			"cannot be removed"))
	}
	if oldCluster != nil && oldCluster.Spec.ControlPlaneRef.IsDefined() && !newCluster.Spec.ControlPlaneRef.IsDefined() {
		allErrs = append(allErrs, field.Forbidden(specPath.Child("controlPlaneRef"),
			"cannot be removed"))
	}

	allErrs = append(allErrs, validateCIDRBlocks(specPath.Child("clusterNetwork", "pods", "cidrBlocks"), newCluster.Spec.ClusterNetwork.Pods.CIDRBlocks)...)
	allErrs = append(allErrs, validateCIDRBlocks(specPath.Child("clusterNetwork", "services", "cidrBlocks"), newCluster.Spec.ClusterNetwork.Services.CIDRBlocks)...)

	// Note: A Cluster cannot move from a managed topology to an unmanaged one.
	if oldCluster != nil && oldCluster.Spec.Topology.IsDefined() && !newCluster.Spec.Topology.IsDefined() {
		allErrs = append(allErrs, field.Forbidden(specPath.Child("topology"),
			"cannot be removed"))
	}

	return allErrs
}

// validateCIDRBlocks ensures the passed CIDR is valid (SPEC-5).
func validateCIDRBlocks(fldPath *field.Path, cidrs []string) field.ErrorList {
	var allErrs field.ErrorList
	for i, cidr := range cidrs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			allErrs = append(allErrs, field.Invalid(fldPath.Index(i), cidr,
				err.Error()))
		}
	}
	return allErrs
}
