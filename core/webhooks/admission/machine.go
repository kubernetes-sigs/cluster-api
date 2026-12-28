/*
Copyright 2021 The Kubernetes Authors.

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
	"strings"

	"github.com/blang/semver/v4"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/core/webhooks/conversion"
	"sigs.k8s.io/cluster-api/internal/util/taints"
	"sigs.k8s.io/cluster-api/pkg/features"
	"sigs.k8s.io/cluster-api/util/labels"
)

const defaultNodeDeletionTimeoutSeconds = int32(10)

// SetupWebhookWithManager sets up the webhook with the Manager.
func (webhook *Machine) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &clusterv1.Machine{}).
		WithDefaulter(webhook).
		WithValidator(webhook).
		WithConverter(conversion.Machine).
		Complete()
}

// +kubebuilder:webhook:verbs=create;update,path=/validate-cluster-x-k8s-io-v1beta2-machine,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=cluster.x-k8s.io,resources=machines,versions=v1beta2,name=validation.machine.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1
// +kubebuilder:webhook:verbs=create;update,path=/mutate-cluster-x-k8s-io-v1beta2-machine,mutating=true,failurePolicy=fail,matchPolicy=Equivalent,groups=cluster.x-k8s.io,resources=machines,versions=v1beta2,name=default.machine.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// Machine implements a validation and defaulting webhook for Machine.
type Machine struct{}

var _ admission.Validator[*clusterv1.Machine] = &Machine{}
var _ admission.Defaulter[*clusterv1.Machine] = &Machine{}

// Default implements webhook.Defaulter so a webhook will be registered for the type.
func (webhook *Machine) Default(_ context.Context, m *clusterv1.Machine) error {
	if m.Labels == nil {
		m.Labels = make(map[string]string)
	}
	m.Labels[clusterv1.ClusterNameLabel] = m.Spec.ClusterName

	if m.Spec.Version != "" && !strings.HasPrefix(m.Spec.Version, "v") {
		normalizedVersion := "v" + m.Spec.Version
		m.Spec.Version = normalizedVersion
	}

	DefaultMachineNodeDeletionTimeoutSeconds(m)

	return nil
}

// DefaultMachineNodeDeletionTimeoutSeconds defaults the Machine NodeDeletionTimeoutSeconds field.
func DefaultMachineNodeDeletionTimeoutSeconds(m *clusterv1.Machine) {
	if m.Spec.Deletion.NodeDeletionTimeoutSeconds == nil {
		m.Spec.Deletion.NodeDeletionTimeoutSeconds = new(defaultNodeDeletionTimeoutSeconds)
	}
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type.
func (webhook *Machine) ValidateCreate(_ context.Context, m *clusterv1.Machine) (admission.Warnings, error) {
	return nil, webhook.validate(nil, m)
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type.
func (webhook *Machine) ValidateUpdate(_ context.Context, oldM, newM *clusterv1.Machine) (admission.Warnings, error) {
	return nil, webhook.validate(oldM, newM)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type.
func (webhook *Machine) ValidateDelete(_ context.Context, _ *clusterv1.Machine) (admission.Warnings, error) {
	return nil, nil
}

func (webhook *Machine) validate(oldM, newM *clusterv1.Machine) error {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")
	if !newM.Spec.Bootstrap.ConfigRef.IsDefined() && newM.Spec.Bootstrap.DataSecretName == nil {
		// MachinePool Machines don't have a bootstrap configRef, so don't require it. The bootstrap config is instead owned by the MachinePool.
		if !labels.IsMachinePoolOwned(newM) {
			allErrs = append(
				allErrs,
				field.Required(
					specPath.Child("bootstrap"),
					"expected either spec.bootstrap.dataSecretName or spec.bootstrap.configRef to be populated",
				),
			)
		}
	}

	if oldM != nil && oldM.Spec.ClusterName != newM.Spec.ClusterName {
		allErrs = append(
			allErrs,
			field.Forbidden(specPath.Child("clusterName"), "field is immutable"),
		)
	}

	if newM.Spec.Version != "" {
		if !strings.HasPrefix(newM.Spec.Version, "v") {
			allErrs = append(allErrs, field.Invalid(specPath.Child("version"), newM.Spec.Version, "must start with v"))
		}
		if _, err := semver.Parse(strings.TrimPrefix(newM.Spec.Version, "v")); err != nil {
			allErrs = append(allErrs, field.Invalid(specPath.Child("version"), newM.Spec.Version, "must be a valid semantic version"))
		}
	}

	allErrs = append(allErrs, validateAdditionalNodeConditions(newM.Spec.AdditionalNodeConditions, specPath.Child("additionalNodeConditions"))...)
	allErrs = append(allErrs, taints.ValidateMachineTaints(newM.Spec.Taints, specPath.Child("taints"))...)
	allErrs = append(allErrs, validateMachineTaintsForWorkers(newM.Spec.Taints, newM, specPath.Child("taints"))...)

	if len(allErrs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(clusterv1.GroupVersion.WithKind("Machine").GroupKind(), newM.Name, allErrs)
}

func validateAdditionalNodeConditions(conditions []string, fldPath *field.Path) field.ErrorList {
	reserved := map[string]struct{}{
		clusterv1.MachineReadyCondition:                {},
		clusterv1.MachineAvailableCondition:            {},
		clusterv1.MachineUpToDateCondition:             {},
		clusterv1.MachineUpdatingCondition:             {},
		clusterv1.MachineBootstrapConfigReadyCondition: {},
		clusterv1.MachineInfrastructureReadyCondition:  {},
		clusterv1.MachineNodeReadyCondition:            {},
		clusterv1.MachineNodeHealthyCondition:          {},
		clusterv1.MachineHealthCheckSucceededCondition: {},
		clusterv1.MachineOwnerRemediatedCondition:      {},
		clusterv1.MachineExternallyRemediatedCondition: {},
		clusterv1.MachineDeletingCondition:             {},
		clusterv1.PausedCondition:                      {},
	}
	seen := make(map[string]struct{}, len(conditions))
	var allErrs field.ErrorList
	for i, condition := range conditions {
		idxPath := fldPath.Index(i)
		if condition == "" {
			allErrs = append(allErrs, field.Invalid(idxPath, condition, "condition type must not be empty"))
			continue
		}
		if _, ok := seen[condition]; ok {
			allErrs = append(allErrs, field.Duplicate(idxPath, condition))
		}
		seen[condition] = struct{}{}
		if _, ok := reserved[condition]; ok {
			allErrs = append(allErrs, field.Invalid(idxPath, condition, "condition type is reserved for Machine conditions"))
		}
	}
	return allErrs
}

func validateMachineTaintsForWorkers(taints []clusterv1.MachineTaint, machine *clusterv1.Machine, taintsPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList

	if !features.Gates.Enabled(features.MachineTaintPropagation) {
		return allErrs
	}

	// Skip for control-plane machines.
	if machine != nil && machine.Labels != nil {
		if _, ok := machine.Labels[clusterv1.MachineControlPlaneLabel]; ok {
			return allErrs
		}
	}

	// Validate taints for worker machines.
	for i, taint := range taints {
		idxPath := taintsPath.Index(i)

		if taint.Key == "node-role.kubernetes.io/control-plane" {
			allErrs = append(allErrs, field.Invalid(idxPath.Child("key"), taint.Key, "taint is not allowed for worker Machines"))
		}
	}

	return allErrs
}
