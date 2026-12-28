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
	"fmt"
	"strconv"
	"strings"

	"github.com/blang/semver/v4"
	pkgerrors "github.com/pkg/errors"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/core/webhooks/conversion"
	"sigs.k8s.io/cluster-api/pkg/features"
	validationutil "sigs.k8s.io/cluster-api/util/validation"
)

// SetupWebhookWithManager sets up the webhook with the Manager.
func (webhook *MachinePool) SetupWebhookWithManager(mgr ctrl.Manager) error {
	if webhook.decoder == nil {
		webhook.decoder = admission.NewDecoder(mgr.GetScheme())
	}

	return ctrl.NewWebhookManagedBy(mgr, &clusterv1.MachinePool{}).
		WithDefaulter(webhook).
		WithValidator(webhook).
		WithConverter(conversion.MachinePool).
		Complete()
}

// +kubebuilder:webhook:verbs=create;update,path=/validate-cluster-x-k8s-io-v1beta2-machinepool,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=cluster.x-k8s.io,resources=machinepools,versions=v1beta2,name=validation.machinepool.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1
// +kubebuilder:webhook:verbs=create;update,path=/mutate-cluster-x-k8s-io-v1beta2-machinepool,mutating=true,failurePolicy=fail,matchPolicy=Equivalent,groups=cluster.x-k8s.io,resources=machinepools,versions=v1beta2,name=default.machinepool.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// MachinePool implements a validation and defaulting webhook for MachinePool.
type MachinePool struct {
	decoder admission.Decoder
}

var _ admission.Validator[*clusterv1.MachinePool] = &MachinePool{}
var _ admission.Defaulter[*clusterv1.MachinePool] = &MachinePool{}

// Default implements webhook.Defaulter so a webhook will be registered for the type.
func (webhook *MachinePool) Default(ctx context.Context, m *clusterv1.MachinePool) error {
	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return err
	}
	dryRun := false
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}
	var oldMP *clusterv1.MachinePool
	if req.Operation == admissionv1.Update {
		oldMP = &clusterv1.MachinePool{}
		if err := webhook.decoder.DecodeRaw(req.OldObject, oldMP); err != nil {
			return pkgerrors.Wrapf(err, "failed to decode oldObject to MachinePool")
		}
	}

	if m.Labels == nil {
		m.Labels = make(map[string]string)
	}
	m.Labels[clusterv1.ClusterNameLabel] = m.Spec.ClusterName

	replicas, err := calculateMachinePoolReplicas(ctx, oldMP, m, dryRun)
	if err != nil {
		return err
	}

	m.Spec.Replicas = new(replicas)

	// Set the default value for the node deletion timeout.
	if m.Spec.Template.Spec.Deletion.NodeDeletionTimeoutSeconds == nil {
		m.Spec.Template.Spec.Deletion.NodeDeletionTimeoutSeconds = new(defaultNodeDeletionTimeoutSeconds)
	}

	// tolerate version strings without a "v" prefix: prepend it if it's not there.
	if m.Spec.Template.Spec.Version != "" && !strings.HasPrefix(m.Spec.Template.Spec.Version, "v") {
		normalizedVersion := "v" + m.Spec.Template.Spec.Version
		m.Spec.Template.Spec.Version = normalizedVersion
	}

	return nil
}

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type.
func (webhook *MachinePool) ValidateCreate(_ context.Context, mp *clusterv1.MachinePool) (admission.Warnings, error) {
	return nil, webhook.validate(nil, mp)
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type.
func (webhook *MachinePool) ValidateUpdate(_ context.Context, oldMP, newMP *clusterv1.MachinePool) (admission.Warnings, error) {
	return nil, webhook.validate(oldMP, newMP)
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type.
func (webhook *MachinePool) ValidateDelete(_ context.Context, mp *clusterv1.MachinePool) (admission.Warnings, error) {
	return nil, webhook.validate(nil, mp)
}

func (webhook *MachinePool) validate(oldObj, newObj *clusterv1.MachinePool) error {
	// NOTE: MachinePool is behind MachinePool feature gate flag; the web hook
	// must prevent creating newObj objects when the feature flag is disabled.
	specPath := field.NewPath("spec")
	if !features.Gates.Enabled(features.MachinePool) {
		return field.Forbidden(
			specPath,
			"can be set only if the MachinePool feature flag is enabled",
		)
	}
	var allErrs field.ErrorList
	if !newObj.Spec.Template.Spec.Bootstrap.ConfigRef.IsDefined() && newObj.Spec.Template.Spec.Bootstrap.DataSecretName == nil {
		allErrs = append(
			allErrs,
			field.Required(
				specPath.Child("template", "spec", "bootstrap"),
				"expected either spec.template.spec.bootstrap.dataSecretName or spec.template.spec.bootstrap.configRef to be populated",
			),
		)
	}

	if oldObj != nil && oldObj.Spec.ClusterName != newObj.Spec.ClusterName {
		allErrs = append(
			allErrs,
			field.Forbidden(
				specPath.Child("clusterName"),
				"field is immutable"),
		)
	}

	if newObj.Spec.ClusterName != newObj.Spec.Template.Spec.ClusterName {
		allErrs = append(
			allErrs,
			field.Invalid(
				specPath.Child("clusterName"),
				newObj.Spec.ClusterName,
				"spec.clusterName and spec.template.spec.clusterName must be set to the same value",
			),
		)
	}

	if newObj.Spec.Template.Spec.Version != "" {
		if !strings.HasPrefix(newObj.Spec.Template.Spec.Version, "v") {
			allErrs = append(allErrs, field.Invalid(specPath.Child("template", "spec", "version"), newObj.Spec.Template.Spec.Version, "must start with v"))
		}
		if _, err := semver.Parse(strings.TrimPrefix(newObj.Spec.Template.Spec.Version, "v")); err != nil {
			allErrs = append(allErrs, field.Invalid(specPath.Child("template", "spec", "version"), newObj.Spec.Template.Spec.Version, "must be a valid semantic version"))
		}
	}

	allErrs = append(allErrs, validateAdditionalNodeConditions(newObj.Spec.Template.Spec.AdditionalNodeConditions, specPath.Child("template", "spec", "additionalNodeConditions"))...)
	allErrs = append(allErrs, validateMachinePoolTaints(newObj.Spec.Template.Spec.Taints, specPath.Child("template", "spec", "taints"))...)

	// Validate the metadata of the MachinePool template.
	allErrs = append(allErrs, validationutil.ValidateObjectMeta(newObj.Spec.Template.ObjectMeta, specPath.Child("template", "metadata"))...)

	if len(allErrs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(clusterv1.GroupVersion.WithKind("MachinePool").GroupKind(), newObj.Name, allErrs)
}

func validateMachinePoolsFeatureGate[T any](machinePools []T, machinePoolsPath *field.Path) field.ErrorList {
	if len(machinePools) == 0 || features.Gates.Enabled(features.MachinePool) {
		return nil
	}
	return field.ErrorList{
		field.Forbidden(machinePoolsPath, "can be set only if the MachinePool feature flag is enabled"),
	}
}

func validateMachinePoolTaints(taints []clusterv1.MachineTaint, taintsPath *field.Path) field.ErrorList {
	if len(taints) == 0 {
		return nil
	}

	allErrs := field.ErrorList{
		field.Forbidden(taintsPath, "taints feature for MachinePools is not yet implemented"),
	}
	if !features.Gates.Enabled(features.MachineTaintPropagation) {
		allErrs = append(allErrs, field.Forbidden(taintsPath, "taints are not allowed to be set when the feature gate MachineTaintPropagation is disabled"))
	}
	return allErrs
}

func calculateMachinePoolReplicas(ctx context.Context, oldMP *clusterv1.MachinePool, newMP *clusterv1.MachinePool, dryRun bool) (int32, error) {
	// If replicas is already set => Keep the current value.
	if newMP.Spec.Replicas != nil {
		return *newMP.Spec.Replicas, nil
	}

	log := ctrl.LoggerFrom(ctx)

	// If both autoscaler annotations are set, use them to calculate the default value.
	minSizeString, hasMinSizeAnnotation := newMP.Annotations[clusterv1.AutoscalerMinSizeAnnotation]
	maxSizeString, hasMaxSizeAnnotation := newMP.Annotations[clusterv1.AutoscalerMaxSizeAnnotation]
	if hasMinSizeAnnotation && hasMaxSizeAnnotation {
		minSize, err := strconv.ParseInt(minSizeString, 10, 32)
		if err != nil {
			return 0, pkgerrors.Wrapf(err, "failed to caculate MachinePool replicas value: could not parse the value of the %q annotation", clusterv1.AutoscalerMinSizeAnnotation)
		}
		maxSize, err := strconv.ParseInt(maxSizeString, 10, 32)
		if err != nil {
			return 0, pkgerrors.Wrapf(err, "failed to caculate MachinePool replicas value: could not parse the value of the %q annotation", clusterv1.AutoscalerMaxSizeAnnotation)
		}

		// If it's a new MachinePool => Use the min size.
		// Note: This will result in a scale up to get into the range where autoscaler takes over.
		if oldMP == nil {
			if !dryRun {
				log.V(2).Info(fmt.Sprintf("Replica field has been defaulted to %d based on the %s annotation (MP is a new MP)", minSize, clusterv1.AutoscalerMinSizeAnnotation))
			}
			return int32(minSize), nil
		}

		// Otherwise we are handing over the control for the replicas field for an existing MachinePool
		// to the autoscaler.

		switch {
		// If the old MachinePool doesn't have replicas set => Use the min size.
		// Note: As defaulting always sets the replica field, this case should not be possible
		// We only have this handling to be 100% safe against panics.
		case oldMP.Spec.Replicas == nil:
			if !dryRun {
				log.V(2).Info(fmt.Sprintf("Replica field has been defaulted to %d based on the %s annotation (old MP didn't have replicas set)", minSize, clusterv1.AutoscalerMinSizeAnnotation))
			}
			return int32(minSize), nil
		// If the old MachinePool replicas are lower than min size => Use the min size.
		// Note: This will result in a scale up to get into the range where autoscaler takes over.
		case *oldMP.Spec.Replicas < int32(minSize):
			if !dryRun {
				log.V(2).Info(fmt.Sprintf("Replica field has been defaulted to %d based on the %s annotation (old MP had replicas below min size)", minSize, clusterv1.AutoscalerMinSizeAnnotation))
			}
			return int32(minSize), nil
		// If the old MachinePool replicas are higher than max size => Use the max size.
		// Note: This will result in a scale down to get into the range where autoscaler takes over.
		case *oldMP.Spec.Replicas > int32(maxSize):
			if !dryRun {
				log.V(2).Info(fmt.Sprintf("Replica field has been defaulted to %d based on the %s annotation (old MP had replicas above max size)", maxSize, clusterv1.AutoscalerMaxSizeAnnotation))
			}
			return int32(maxSize), nil
		// If the old MachinePool replicas are between min and max size => Keep the current value.
		default:
			if !dryRun {
				log.V(2).Info(fmt.Sprintf("Replica field has been defaulted to %d based on replicas of the old MachinePool (old MP had replicas within min size / max size range)", *oldMP.Spec.Replicas))
			}
			return *oldMP.Spec.Replicas, nil
		}
	}

	// If neither the default nor the autoscaler annotations are set => Default to 1.
	if !dryRun {
		log.V(2).Info("Replica field has been defaulted to 1")
	}
	return 1, nil
}
