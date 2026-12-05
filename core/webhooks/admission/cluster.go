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
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/blang/semver/v4"
	pkgerrors "github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validate/content"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimecatalog "sigs.k8s.io/cluster-api/api/runtime/catalog"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/core/reconcilers/machinehealthcheck/cel"
	"sigs.k8s.io/cluster-api/core/webhooks/conversion"
	"sigs.k8s.io/cluster-api/internal/contract"
	"sigs.k8s.io/cluster-api/internal/topology/check"
	"sigs.k8s.io/cluster-api/internal/topology/variables"
	"sigs.k8s.io/cluster-api/internal/util/taints"
	"sigs.k8s.io/cluster-api/pkg/features"
	"sigs.k8s.io/cluster-api/pkg/runtimesdk/hooks"
	"sigs.k8s.io/cluster-api/util/cache"
	"sigs.k8s.io/cluster-api/util/conditions"
	validationutil "sigs.k8s.io/cluster-api/util/validation"
	"sigs.k8s.io/cluster-api/util/version"
)

// SetupWebhookWithManager sets up the webhook with the Manager.
func (webhook *Cluster) SetupWebhookWithManager(mgr ctrl.Manager) error {
	if webhook.decoder == nil {
		webhook.decoder = admission.NewDecoder(mgr.GetScheme())
	}

	return ctrl.NewWebhookManagedBy(mgr, &clusterv1.Cluster{}).
		WithDefaulter(webhook).
		WithValidator(webhook).
		WithConverter(conversion.Cluster).
		Complete()
}

// +kubebuilder:webhook:verbs=create;update;delete,path=/validate-cluster-x-k8s-io-v1beta2-cluster,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=cluster.x-k8s.io,resources=clusters,versions=v1beta2,name=validation.cluster.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1
// +kubebuilder:webhook:verbs=create;update,path=/mutate-cluster-x-k8s-io-v1beta2-cluster,mutating=true,failurePolicy=fail,matchPolicy=Equivalent,groups=cluster.x-k8s.io,resources=clusters,versions=v1beta2,name=default.cluster.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// ClusterCacheReader is a scoped-down interface from ClusterCacheTracker that only allows to get a reader client.
type ClusterCacheReader interface {
	GetReader(ctx context.Context, cluster client.ObjectKey) (client.Reader, error)
}

// Cluster implements a validating and defaulting webhook for Cluster.
type Cluster struct {
	Client             client.Reader
	ClusterCacheReader ClusterCacheReader
	MHCProgramCache    cache.Cache[cel.ProgramEntry]

	decoder admission.Decoder
}

var _ admission.Defaulter[*clusterv1.Cluster] = &Cluster{}
var _ admission.Validator[*clusterv1.Cluster] = &Cluster{}

// Default satisfies the defaulting webhook interface.
func (webhook *Cluster) Default(ctx context.Context, cluster *clusterv1.Cluster) error {
	// We gather all defaulting errors and return them together.
	var allErrs field.ErrorList

	// Additional defaulting if the Cluster uses a managed topology.
	if cluster.Spec.Topology.IsDefined() {
		// Tolerate version strings without a "v" prefix: prepend it if it's not there.
		if !strings.HasPrefix(cluster.Spec.Topology.Version, "v") {
			cluster.Spec.Topology.Version = "v" + cluster.Spec.Topology.Version
		}

		if cluster.GetClassKey().Name == "" {
			allErrs = append(
				allErrs,
				field.Required(
					field.NewPath("spec", "topology", "classRef", "name"),
					"cannot be empty",
				),
			)
			return apierrors.NewInvalid(clusterv1.GroupVersion.WithKind("Cluster").GroupKind(), cluster.Name, allErrs)
		}

		clusterClass, clusterClassNotReconciled, clusterClassNotFound, err := webhook.pollClusterClassForCluster(ctx, cluster)
		if err != nil {
			return apierrors.NewInternalError(pkgerrors.Wrapf(err, "Cluster %s can't be defaulted. ClusterClass %s can not be retrieved", cluster.Name, cluster.GetClassKey().Name))
		}
		if clusterClassNotReconciled || clusterClassNotFound {
			// If the ClusterClass can't be found or is not reconciled, return as we shouldn't
			// default and validate variables in that case.
			return nil
		}

		// Validate cluster class variables transitions that may be enforced by CEL validation rules on variables.
		// If no request found in context, then this has not come via a webhook request, so skip validation of old cluster.
		var oldCluster *clusterv1.Cluster
		req, err := admission.RequestFromContext(ctx)

		if err == nil && len(req.OldObject.Raw) > 0 {
			oldCluster = &clusterv1.Cluster{}
			if err := webhook.decoder.DecodeRaw(req.OldObject, oldCluster); err != nil {
				return apierrors.NewBadRequest(pkgerrors.Wrap(err, "failed to decode old cluster object").Error())
			}
		}

		// Doing both defaulting and validating here prevents a race condition where the ClusterClass could be
		// different in the defaulting and validating webhook.
		allErrs = append(allErrs, webhook.DefaultAndValidateVariables(ctx, cluster, oldCluster, clusterClass)...)
		if len(allErrs) > 0 {
			return apierrors.NewInvalid(clusterv1.GroupVersion.WithKind("Cluster").GroupKind(), cluster.Name, allErrs)
		}
	}
	return nil
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type.
func (webhook *Cluster) ValidateCreate(ctx context.Context, cluster *clusterv1.Cluster) (admission.Warnings, error) {
	return webhook.validate(ctx, nil, cluster)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type.
func (webhook *Cluster) ValidateUpdate(ctx context.Context, oldCluster, newCluster *clusterv1.Cluster) (admission.Warnings, error) {
	return webhook.validate(ctx, oldCluster, newCluster)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type.
func (webhook *Cluster) ValidateDelete(_ context.Context, _ *clusterv1.Cluster) (admission.Warnings, error) {
	return nil, nil
}

func (webhook *Cluster) validate(ctx context.Context, oldCluster, newCluster *clusterv1.Cluster) (admission.Warnings, error) {
	var allErrs field.ErrorList
	var allWarnings admission.Warnings
	// The Cluster name is used as a label value. This check ensures that names which are not valid label values are rejected.
	if errs := content.IsLabelValue(newCluster.Name); len(errs) != 0 {
		for _, err := range errs {
			allErrs = append(
				allErrs,
				field.Invalid(
					field.NewPath("metadata", "name"),
					newCluster.Name,
					fmt.Sprintf("must be a valid label value %s", err),
				),
			)
		}
	}

	specPath := field.NewPath("spec")
	if !newCluster.Spec.InfrastructureRef.IsDefined() && oldCluster != nil && oldCluster.Spec.InfrastructureRef.IsDefined() {
		allErrs = append(
			allErrs,
			field.Forbidden(
				specPath.Child("infrastructureRef"),
				"cannot be removed",
			),
		)
	}

	if !newCluster.Spec.ControlPlaneRef.IsDefined() && !newCluster.Spec.InfrastructureRef.IsDefined() &&
		!newCluster.Spec.Topology.IsDefined() {
		allErrs = append(
			allErrs,
			field.Forbidden(
				specPath,
				"one of spec.controlPlaneRef, spec.infrastructureRef or spec.topology must be set",
			),
		)
	}

	if !newCluster.Spec.ControlPlaneRef.IsDefined() && oldCluster != nil && oldCluster.Spec.ControlPlaneRef.IsDefined() {
		allErrs = append(
			allErrs,
			field.Forbidden(
				specPath.Child("controlPlaneRef"),
				"cannot be removed",
			),
		)
	}

	// Ensure that the CIDR blocks defined under ClusterNetwork are valid.
	allErrs = append(allErrs, validateCIDRBlocks(specPath.Child("clusterNetwork", "pods", "cidrBlocks"),
		newCluster.Spec.ClusterNetwork.Pods.CIDRBlocks)...)
	allErrs = append(allErrs, validateCIDRBlocks(specPath.Child("clusterNetwork", "services", "cidrBlocks"),
		newCluster.Spec.ClusterNetwork.Services.CIDRBlocks)...)

	topologyPath := specPath.Child("topology")

	// Validate the managed topology, if defined.
	if newCluster.Spec.Topology.IsDefined() {
		topologyWarnings, topologyErrs := webhook.validateTopology(ctx, oldCluster, newCluster, topologyPath)
		allWarnings = append(allWarnings, topologyWarnings...)
		allErrs = append(allErrs, topologyErrs...)
	}

	// On update.
	if oldCluster != nil {
		// Error if the update moves the cluster from Managed to Unmanaged i.e. the managed topology is removed on update.
		if oldCluster.Spec.Topology.IsDefined() && !newCluster.Spec.Topology.IsDefined() {
			allErrs = append(allErrs, field.Forbidden(
				topologyPath,
				"cannot be removed from an existing Cluster",
			))
		}
	}

	if len(allErrs) > 0 {
		return allWarnings, apierrors.NewInvalid(clusterv1.GroupVersion.WithKind("Cluster").GroupKind(), newCluster.Name, allErrs)
	}
	return allWarnings, nil
}

func (webhook *Cluster) validateTopology(ctx context.Context, oldCluster, newCluster *clusterv1.Cluster, fldPath *field.Path) (admission.Warnings, field.ErrorList) {
	var allWarnings admission.Warnings

	// NOTE: ClusterClass and managed topologies are behind ClusterTopology feature gate flag; the web hook
	// must prevent the usage of Cluster.Topology in case the feature flag is disabled.
	if !features.Gates.Enabled(features.ClusterTopology) {
		return allWarnings, field.ErrorList{
			field.Forbidden(
				fldPath,
				"can be set only if the ClusterTopology feature flag is enabled",
			),
		}
	}

	var allErrs field.ErrorList

	// class should be defined.
	if newCluster.GetClassKey().Name == "" {
		allErrs = append(
			allErrs,
			field.Required(
				fldPath.Child("classRef", "name"),
				"classRef.name cannot be empty",
			),
		)
		// Return early if there is no defined class to validate.
		return allWarnings, allErrs
	}

	allErrs = append(allErrs, validateTopologyVersion(newCluster.Spec.Topology, fldPath)...)
	allErrs = append(allErrs, validateTopologyWorkerVersionsFeatureGate(newCluster, fldPath)...)
	allErrs = append(allErrs, validateMachinePoolsFeatureGate(newCluster.Spec.Topology.Workers.MachinePools, fldPath.Child("workers", "machinePools"))...)

	// metadata in topology should be valid
	allErrs = append(allErrs, validateTopologyMetadata(newCluster.Spec.Topology, fldPath)...)

	allErrs = append(allErrs, validateTopologyRollout(newCluster.Spec.Topology, fldPath)...)
	allErrs = append(allErrs, validateTopologyMachineNaming(newCluster.Spec.Topology, fldPath)...)

	allErrs = append(allErrs, validateTopologyTaints(newCluster.Spec.Topology, fldPath)...)

	// upgrade concurrency should be a numeric value.
	if concurrency, ok := newCluster.Annotations[clusterv1.ClusterTopologyUpgradeConcurrencyAnnotation]; ok {
		concurrencyAnnotationField := field.NewPath("metadata", "annotations", clusterv1.ClusterTopologyUpgradeConcurrencyAnnotation)
		concurrencyInt, err := strconv.Atoi(concurrency)
		if err != nil {
			allErrs = append(allErrs, field.Invalid(
				concurrencyAnnotationField,
				concurrency,
				pkgerrors.Wrap(err, "could not parse the value of the annotation").Error(),
			))
		} else if concurrencyInt < 1 {
			allErrs = append(allErrs, field.Invalid(
				concurrencyAnnotationField,
				concurrency,
				"value cannot be less than 1",
			))
		}
	}

	// Get the ClusterClass referenced in the Cluster.
	// Note: If the ClusterClass is not found, a warning and no err is returned and the ClusterClass is nil.
	// Note: If the ClusterClass is not reconciled, a warning and no err is returned and the ClusterClass is returned.
	clusterClass, warnings, err := webhook.validateClusterClassExistsAndIsReconciled(ctx, newCluster)
	if err != nil {
		return allWarnings, append(allErrs, field.InternalError(fldPath.Child("classRef"), err))
	}
	allWarnings = append(allWarnings, warnings...)

	// If we could get the ClusterClass validate the Cluster based on the ClusterClass.
	if clusterClass != nil {
		allErrs = append(allErrs, ValidateClusterForClusterClass(newCluster, clusterClass)...)
	}

	// Validate the MachineHealthChecks defined in the cluster topology.
	// Note: ClusterClass validation is only run if clusterClass is not nil.
	mhcWarnings, mhcErrs := validateMachineHealthChecks(webhook.MHCProgramCache, newCluster, clusterClass)
	allWarnings = append(allWarnings, mhcWarnings...)
	allErrs = append(allErrs, mhcErrs...)

	// Validate the Cluster and associated ClusterClass' autoscaler annotations.
	// Note: ClusterClass validation is only run if clusterClass is not nil.
	allErrs = append(allErrs, validateAutoscalerAnnotationsForCluster(newCluster, clusterClass)...)

	if oldCluster != nil { // On update
		// The ClusterClass must exist to proceed with update validation as in that case the ClusterClass
		// should always be there (vs. during create it could be racy if Cluster and ClusterClass are created
		// at the same time). Return an error if the ClusterClass was not found.
		if clusterClass == nil {
			allErrs = append(
				allErrs, field.InternalError(
					fldPath.Child("classRef"),
					pkgerrors.Errorf("ClusterClass %s not found", newCluster.GetClassKey())))
			return allWarnings, allErrs
		}

		// Topology or Class can not be added or update unless ClusterTopologyUnsafeUpdateClassNameAnnotation is set.
		if !oldCluster.Spec.Topology.IsDefined() || oldCluster.GetClassKey().Name == "" {
			if _, ok := newCluster.Annotations[clusterv1.ClusterTopologyUnsafeUpdateClassNameAnnotation]; ok {
				return allWarnings, allErrs
			}

			allErrs = append(
				allErrs,
				field.Forbidden(
					fldPath.Child("classRef"),
					"classRef cannot be set on an existing Cluster",
				),
			)
			// return early here if there is no class to compare.
			return allWarnings, allErrs
		}

		versionWarnings, versionErrs := webhook.validateTopologyVersionUpdate(ctx, oldCluster, newCluster, clusterClass, fldPath)
		allWarnings = append(allWarnings, versionWarnings...)
		allErrs = append(allErrs, versionErrs...)

		// If the ClusterClass referenced in the Topology has changed compatibility checks are needed.
		if oldCluster.GetClassKey() != newCluster.GetClassKey() {
			// Check to see if the ClusterClass referenced in the old version of the Cluster exists.
			// Return early with errors if the old ClusterClass can't be retrieved.
			oldClusterClass := &clusterv1.ClusterClass{}
			if err := webhook.Client.Get(ctx, oldCluster.GetClassKey(), oldClusterClass); err != nil {
				allErrs = append(
					allErrs, field.Forbidden(
						fldPath.Child("classRef"),
						fmt.Sprintf("valid ClusterClass with name %q could not be retrieved, change from class %[1]q to class %q cannot be validated. Error: %s",
							oldCluster.GetClassKey(), newCluster.GetClassKey(), err.Error())))
				return allWarnings, allErrs
			}

			// Note: We don't care if the old ClusterClass is reconciled as the validation below doesn't need it
			// and we want to allow to rebase away from a broken ClusterClass.

			// Check if the new and old ClusterClasses are compatible with one another.
			allErrs = append(allErrs, check.ClusterClassesAreCompatible(oldClusterClass, clusterClass)...)
		}
	}

	return allWarnings, allErrs
}

func validateTopologyMachineNaming(topology clusterv1.Topology, fldPath *field.Path) field.ErrorList {
	allErrs := make(field.ErrorList, 0, len(topology.Workers.MachineDeployments))
	for _, md := range topology.Workers.MachineDeployments {
		machineNamingPath := fldPath.Child("workers", "machineDeployments").Key(md.Name).Child("machineNaming")
		allErrs = append(allErrs, validateMDMachineNaming(md.MachineNaming, machineNamingPath)...)
	}
	return allErrs
}

// validateTopologyVersion validates the versions defined in the topology, from
// Cluster.spec.topology.version down to the MachineDeployments/MachinePools, independently of any
// previous state of the Cluster. It is the entry point for version validation on create; on update
// it runs in addition to validateTopologyVersionUpdate.
func validateTopologyVersion(topology clusterv1.Topology, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList

	// version should be valid.
	if !strings.HasPrefix(topology.Version, "v") {
		allErrs = append(
			allErrs,
			field.Invalid(
				fldPath.Child("version"),
				topology.Version,
				"must start with v",
			),
		)
	}
	if _, err := semver.Parse(strings.TrimPrefix(topology.Version, "v")); err != nil {
		allErrs = append(
			allErrs,
			field.Invalid(
				fldPath.Child("version"),
				topology.Version,
				"version must be a valid semantic version",
			),
		)
	}

	allErrs = append(allErrs, validateTopologyWorkerVersions(topology, fldPath)...)

	return allErrs
}

// validateTopologyVersionUpdate validates changes to the versions defined in the topology, from
// Cluster.spec.topology.version down to the MachineDeployments/MachinePools. It is the entry point
// for version validation on update.
// Note: The ClusterClass must not be nil.
func (webhook *Cluster) validateTopologyVersionUpdate(ctx context.Context, oldCluster, newCluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass, fldPath *field.Path) (admission.Warnings, field.ErrorList) {
	var allWarnings admission.Warnings
	var allErrs field.ErrorList

	// Note: parsed strictly, like in validateTopologyVersion.
	inVersion, err := semver.Parse(strings.TrimPrefix(newCluster.Spec.Topology.Version, "v"))
	if err != nil {
		allErrs = append(
			allErrs,
			field.Invalid(
				fldPath.Child("version"),
				newCluster.Spec.Topology.Version,
				"version must be a valid semantic version",
			),
		)
	}
	oldVersion, err := semver.Parse(strings.TrimPrefix(oldCluster.Spec.Topology.Version, "v"))
	if err != nil {
		// NOTE: this should never happen. Nevertheless, handling this for extra caution.
		allErrs = append(
			allErrs,
			field.Invalid(
				fldPath.Child("version"),
				oldCluster.Spec.Topology.Version,
				"old version must be a valid semantic version",
			),
		)
	}

	if _, ok := newCluster.GetAnnotations()[clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation]; ok {
		log := ctrl.LoggerFrom(ctx)
		warningMsg := fmt.Sprintf("Skipping version validation for Cluster because annotation %q is set.", clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation)
		log.Info(warningMsg)
		allWarnings = append(allWarnings, warningMsg)
		return allWarnings, allErrs
	}

	// NOTE: Validate the version ceiling only if:
	// * there are no Kubernetes versions defined in the ClusterClass and
	// * there is no generateUpgradePlan extension defined in the ClusterClass
	//
	// If there are Kubernetes versions defined, we will instead validate that the Cluster.spec.topology.version
	// is one of these versions and then we can use the chained upgrade feature to upgrade to that version.
	// Note: The ClusterClass webhook ensures the KubernetesVersions in the ClusterClass don't have any gaps.
	//
	// If a generateUpgradePlan extension is defined, we assume that additionally a Cluster validating webhook is implemented
	// that validates Cluster.spec.topology.version in a way that matches with GenerateUpgradePlan responses.
	shouldValidateVersionCeiling := len(clusterClass.Spec.KubernetesVersions) == 0 && clusterClass.Spec.Upgrade.External.GenerateUpgradePlanExtension == ""
	if err := webhook.validateClusterVersionUpdate(ctx, fldPath.Child("version"), newCluster.Spec.Topology.Version, inVersion, oldVersion, newCluster, oldCluster, shouldValidateVersionCeiling); err != nil {
		allErrs = append(allErrs, err)
	}

	allErrs = append(allErrs, webhook.validateTopologyWorkerVersionsUpdate(ctx, oldCluster, newCluster, fldPath)...)

	return allWarnings, allErrs
}

// validateClusterVersionUpdate validates a change of Cluster.spec.topology.version, the version
// of the control plane and of all the MachineDeployments/MachinePools managed by the Cluster.
func (webhook *Cluster) validateClusterVersionUpdate(ctx context.Context, fldPath *field.Path, fldValue string, inVersion, oldVersion semver.Version, newCluster, oldCluster *clusterv1.Cluster, shouldValidateCeiling bool) *field.Error {
	// Nothing to do if the version doesn't change.
	if inVersion.String() == oldVersion.String() {
		return nil
	}

	// Version could only be increased.
	if inVersion.NE(semver.Version{}) && oldVersion.NE(semver.Version{}) && version.Compare(inVersion, oldVersion, version.WithoutPreReleases()) < 0 {
		return field.Invalid(
			fldPath,
			fldValue,
			fmt.Sprintf("version cannot be decreased from %q to %q", oldVersion, inVersion),
		)
	}

	if shouldValidateCeiling {
		// A +2 minor version upgrade is not allowed.
		ceilVersion := semver.Version{
			Major: oldVersion.Major,
			Minor: oldVersion.Minor + 2,
			Patch: 0,
		}
		if version.Compare(inVersion, ceilVersion, version.WithoutPreReleases()) >= 0 {
			return field.Invalid(
				fldPath,
				fldValue,
				fmt.Sprintf("version cannot be increased from %q to %q", oldVersion, inVersion),
			)
		}
	}

	// MachineDeployments/MachinePools with their own version are not upgraded together with the Cluster,
	// so the version cannot be increased beyond what the Kubernetes version skew policy allows for them.
	// Note: the versions of the old Cluster are used, because they are the versions the
	// MachineDeployments/MachinePools run while the control plane is upgraded.
	if inVersion.NE(semver.Version{}) {
		if workers := workersOutsideVersionSkew(oldCluster.Spec.Topology, inVersion); len(workers) > 0 {
			return field.Invalid(
				fldPath,
				fldValue,
				fmt.Sprintf("version does not conform to the Kubernetes version skew policy: it cannot be more than %d minor versions newer than the version of %s", maxWorkerMinorVersionSkew, strings.Join(workers, ", ")),
			)
		}
	}

	// Cannot upgrade when lifecycle hooks are still being completed for the previous upgrade.
	if hooks.IsPending(runtimehooksv1.AfterClusterUpgrade, newCluster) {
		return field.Invalid(
			fldPath,
			fldValue,
			fmt.Sprintf("version cannot be changed when the %q hook is still blocking", runtimecatalog.HookName(runtimehooksv1.AfterClusterUpgrade)),
		)
	}

	allErrs := []error{}
	// minor version cannot be increased if control plane is upgrading or not yet on the current version
	if err := validateTopologyControlPlaneVersion(ctx, webhook.Client, oldCluster, oldVersion); err != nil {
		allErrs = append(allErrs, err)
	}

	// minor version cannot be increased if MachineDeployments are upgrading or not yet on the current version
	if err := validateTopologyMachineDeploymentVersions(ctx, webhook.Client, oldCluster, oldVersion); err != nil {
		allErrs = append(allErrs, err)
	}

	// minor version cannot be increased if MachinePools are upgrading or not yet on the current version
	if err := validateTopologyMachinePoolVersions(ctx, webhook.Client, webhook.ClusterCacheReader, oldCluster, oldVersion); err != nil {
		allErrs = append(allErrs, err)
	}

	if len(allErrs) > 0 {
		return field.Invalid(
			fldPath,
			fldValue,
			fmt.Sprintf("version cannot be changed: %v", kerrors.NewAggregate(allErrs)),
		)
	}

	return nil
}

func validateTopologyControlPlaneVersion(ctx context.Context, ctrlClient client.Reader, oldCluster *clusterv1.Cluster, oldVersion semver.Version) error {
	cp, err := external.GetObjectFromContractVersionedRef(ctx, ctrlClient, oldCluster.Spec.ControlPlaneRef, oldCluster.Namespace)
	if err != nil {
		return pkgerrors.Wrap(err, "failed to check if control plane is upgrading: failed to get control plane object")
	}

	cpVersionString, err := contract.ControlPlane().Version().Get(cp)
	if err != nil {
		return pkgerrors.Wrap(err, "failed to check if control plane is upgrading: failed to get control plane version")
	}

	cpVersion, err := semver.ParseTolerant(*cpVersionString)
	if err != nil {
		// NOTE: this should never happen. Nevertheless, handling this for extra caution.
		return pkgerrors.Wrapf(err, "failed to check if control plane is upgrading: failed to parse control plane version %s", *cpVersionString)
	}
	if cpVersion.String() != oldVersion.String() {
		return fmt.Errorf("Cluster.spec.topology.version %s was not propagated to control plane yet (control plane version %s)", oldVersion, cpVersion) //nolint:staticcheck // capitalization is intentional
	}

	provisioning, err := contract.ControlPlane().IsProvisioning(cp)
	if err != nil {
		return pkgerrors.Wrap(err, "failed to check if control plane is provisioning")
	}

	if provisioning {
		return pkgerrors.New("control plane is currently provisioning")
	}

	upgrading, err := contract.ControlPlane().IsUpgrading(cp)
	if err != nil {
		return pkgerrors.Wrap(err, "failed to check if control plane is upgrading")
	}

	if upgrading {
		return pkgerrors.New("control plane is still completing a previous upgrade")
	}

	return nil
}

func validateTopologyMachineDeploymentVersions(ctx context.Context, ctrlClient client.Reader, oldCluster *clusterv1.Cluster, oldVersion semver.Version) error {
	// List all the machine deployments in the current cluster and in a managed topology.
	// FROM: current_state.go getCurrentMachineDeploymentState
	mds := &clusterv1.MachineDeploymentList{}
	err := ctrlClient.List(ctx, mds,
		client.MatchingLabels{
			clusterv1.ClusterNameLabel:          oldCluster.Name,
			clusterv1.ClusterTopologyOwnedLabel: "",
		},
		client.InNamespace(oldCluster.Namespace),
	)
	if err != nil {
		return pkgerrors.Wrap(err, "failed to check if MachineDeployments are upgrading: failed to get MachineDeployments")
	}

	if len(mds.Items) == 0 {
		return nil
	}

	mdUpgradingNames := []string{}

	for i := range mds.Items {
		md := &mds.Items[i]

		mdVersion, err := semver.ParseTolerant(md.Spec.Template.Spec.Version)
		if err != nil {
			// NOTE: this should never happen. Nevertheless, handling this for extra caution.
			return pkgerrors.Wrapf(err, "failed to check if MachineDeployment %s is upgrading: failed to parse version %s", md.Name, md.Spec.Template.Spec.Version)
		}

		// A MachineDeployment with its own version intentionally runs a different version than the
		// Cluster topology, so compare to its own version instead.
		desiredVersion := oldVersion
		if pinnedVersion := machineDeploymentTopologyVersion(oldCluster.Spec.Topology, md.Labels[clusterv1.ClusterTopologyMachineDeploymentNameLabel]); pinnedVersion != "" {
			desiredVersion, err = semver.ParseTolerant(pinnedVersion)
			if err != nil {
				// NOTE: this should never happen. Nevertheless, handling this for extra caution.
				return pkgerrors.Wrapf(err, "failed to check if MachineDeployment %s is upgrading: failed to parse version %s", md.Name, pinnedVersion)
			}
		}
		if mdVersion.String() != desiredVersion.String() {
			mdUpgradingNames = append(mdUpgradingNames, md.Name)
			continue
		}

		upgrading, err := check.IsMachineDeploymentUpgrading(ctx, ctrlClient, md)
		if err != nil {
			return err
		}
		if upgrading {
			mdUpgradingNames = append(mdUpgradingNames, md.Name)
		}
	}

	if len(mdUpgradingNames) > 0 {
		return fmt.Errorf("there are still MachineDeployments completing a previous upgrade: [%s]", strings.Join(mdUpgradingNames, ", "))
	}

	return nil
}

func validateTopologyMachinePoolVersions(ctx context.Context, ctrlClient client.Reader, clusterCacheReader ClusterCacheReader, oldCluster *clusterv1.Cluster, oldVersion semver.Version) error {
	// List all the machine pools in the current cluster and in a managed topology.
	// FROM: current_state.go getCurrentMachinePoolState
	mps := &clusterv1.MachinePoolList{}
	err := ctrlClient.List(ctx, mps,
		client.MatchingLabels{
			clusterv1.ClusterNameLabel:          oldCluster.Name,
			clusterv1.ClusterTopologyOwnedLabel: "",
		},
		client.InNamespace(oldCluster.Namespace),
	)
	if err != nil {
		return pkgerrors.Wrap(err, "failed to check if MachinePools are upgrading: failed to get MachinePools")
	}

	if len(mps.Items) == 0 {
		return nil
	}

	wlClient, err := clusterCacheReader.GetReader(ctx, client.ObjectKeyFromObject(oldCluster))
	if err != nil {
		return pkgerrors.Wrap(err, "failed to check if MachinePools are upgrading: unable to get client for workload cluster")
	}

	mpUpgradingNames := []string{}

	for i := range mps.Items {
		mp := &mps.Items[i]

		mpVersion, err := semver.ParseTolerant(mp.Spec.Template.Spec.Version)
		if err != nil {
			// NOTE: this should never happen. Nevertheless, handling this for extra caution.
			return pkgerrors.Wrapf(err, "failed to check if MachinePool %s is upgrading: failed to parse version %s", mp.Name, mp.Spec.Template.Spec.Version)
		}

		// A MachinePool with its own version intentionally runs a different version than the
		// Cluster topology, so compare to its own version instead.
		desiredVersion := oldVersion
		if pinnedVersion := machinePoolTopologyVersion(oldCluster.Spec.Topology, mp.Labels[clusterv1.ClusterTopologyMachinePoolNameLabel]); pinnedVersion != "" {
			desiredVersion, err = semver.ParseTolerant(pinnedVersion)
			if err != nil {
				// NOTE: this should never happen. Nevertheless, handling this for extra caution.
				return pkgerrors.Wrapf(err, "failed to check if MachinePool %s is upgrading: failed to parse version %s", mp.Name, pinnedVersion)
			}
		}
		if mpVersion.String() != desiredVersion.String() {
			mpUpgradingNames = append(mpUpgradingNames, mp.Name)
			continue
		}

		upgrading, err := check.IsMachinePoolUpgrading(ctx, wlClient, mp)
		if err != nil {
			return err
		}
		if upgrading {
			mpUpgradingNames = append(mpUpgradingNames, mp.Name)
		}
	}

	if len(mpUpgradingNames) > 0 {
		return fmt.Errorf("there are still MachinePools completing a previous upgrade: [%s]", strings.Join(mpUpgradingNames, ", "))
	}

	return nil
}

func validateTopologyRollout(topology clusterv1.Topology, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList //nolint:prealloc // Not all paths append

	for _, md := range topology.Workers.MachineDeployments {
		fldPath := fldPath.Child("workers", "machineDeployments").Key(md.Name).Child("rollout")
		allErrs = append(allErrs, validateRolloutStrategy(fldPath.Child("strategy"), md.Rollout.Strategy.RollingUpdate.MaxUnavailable, md.Rollout.Strategy.RollingUpdate.MaxSurge)...)
	}

	return allErrs
}

func validateTopologyTaints(topology clusterv1.Topology, fldPath *field.Path) field.ErrorList {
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

// validateTopologyWorkerVersions validates the MachineDeployment/MachinePool topology versions
// independently of any previous state of the Cluster.
func validateTopologyWorkerVersions(topology clusterv1.Topology, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList //nolint:prealloc // Not all paths append

	for _, md := range topology.Workers.MachineDeployments {
		fldPath := fldPath.Child("workers", "machineDeployments").Key(md.Name).Child("version")
		allErrs = append(allErrs, validateWorkerVersion(md.Version, md.Metadata.Annotations, topology.Version, fldPath)...)
	}

	for _, mp := range topology.Workers.MachinePools {
		fldPath := fldPath.Child("workers", "machinePools").Key(mp.Name).Child("version")
		allErrs = append(allErrs, validateWorkerVersion(mp.Version, mp.Metadata.Annotations, topology.Version, fldPath)...)
	}

	return allErrs
}

// validateTopologyWorkerVersionsFeatureGate rejects MachineDeployment/MachinePool versions while the
// ClusterTopologyWorkerVersionPinning feature gate is disabled.
func validateTopologyWorkerVersionsFeatureGate(newCluster *clusterv1.Cluster, fldPath *field.Path) field.ErrorList {
	if features.Gates.Enabled(features.ClusterTopologyWorkerVersionPinning) {
		return nil
	}

	var allErrs field.ErrorList
	forbidden := fmt.Sprintf("can be set only if the %s feature flag is enabled", features.ClusterTopologyWorkerVersionPinning)
	for _, md := range newCluster.Spec.Topology.Workers.MachineDeployments {
		if md.Version != "" {
			allErrs = append(allErrs, field.Forbidden(fldPath.Child("workers", "machineDeployments").Key(md.Name).Child("version"), forbidden))
		}
	}
	for _, mp := range newCluster.Spec.Topology.Workers.MachinePools {
		if mp.Version != "" {
			allErrs = append(allErrs, field.Forbidden(fldPath.Child("workers", "machinePools").Key(mp.Name).Child("version"), forbidden))
		}
	}

	return allErrs
}

func validateWorkerVersion(workerVersion string, annotations map[string]string, topologyVersion string, fldPath *field.Path) field.ErrorList {
	if workerVersion == "" {
		return nil
	}

	var allErrs field.ErrorList
	if !strings.HasPrefix(workerVersion, "v") {
		allErrs = append(allErrs, field.Invalid(fldPath, workerVersion, "must start with v"))
	}
	// Note: parsed strictly, exactly like Cluster.spec.topology.version. A tolerantly parsed version
	// like "v1.34" would be admitted here and then rejected by the MachineDeployment/MachinePool
	// webhook once the topology controller propagates it, leaving the topology unreconcilable.
	workerSemVer, err := semver.Parse(strings.TrimPrefix(workerVersion, "v"))
	if err != nil {
		return append(allErrs, field.Invalid(fldPath, workerVersion, "version must be a valid semantic version"))
	}

	// The version is bounded by the version the Cluster manages the control plane to, because a
	// MachineDeployment/MachinePool with its own version is not upgraded by the cluster-level rollout.
	// These are the only bounds on create, where there is neither a previous version nor a control
	// plane object to compare against.
	// Note: pre-releases are compared too, so that a worker never runs a newer version than the
	// control plane, as required by the Kubernetes version skew policy.
	// Note: an unparsable topology version is already reported for spec.topology.version.
	if topologySemVer, err := semver.Parse(strings.TrimPrefix(topologyVersion, "v")); err == nil {
		switch {
		case version.Compare(workerSemVer, topologySemVer, version.WithBuildTags()) == 1:
			allErrs = append(allErrs, field.Invalid(fldPath, workerVersion,
				fmt.Sprintf("version cannot be greater than Cluster.spec.topology.version %q", topologyVersion)))
		case !workerVersionSkewSupported(topologySemVer, workerSemVer):
			allErrs = append(allErrs, field.Invalid(fldPath, workerVersion,
				fmt.Sprintf("version does not conform to the Kubernetes version skew policy: it cannot be more than %d minor versions older than Cluster.spec.topology.version %q", maxWorkerMinorVersionSkew, topologyVersion)))
		}
	}

	// A MachineDeployment/MachinePool with its own version is excluded from the cluster-level upgrade
	// sequence, so the annotations controlling that sequence would have no effect and are likely a mistake.
	for _, annotation := range []string{clusterv1.ClusterTopologyDeferUpgradeAnnotation, clusterv1.ClusterTopologyHoldUpgradeSequenceAnnotation} {
		if _, ok := annotations[annotation]; ok {
			allErrs = append(allErrs, field.Invalid(fldPath, workerVersion, fmt.Sprintf("cannot be set together with the %s annotation", annotation)))
		}
	}

	return allErrs
}

// validateTopologyWorkerVersionsUpdate validates changes to the MachineDeployment/MachinePool
// topology versions, including the versions of MachineDeployments/MachinePools added to the topology.
// Note: like every other check on version changes, it is skipped if the
// ClusterTopologyUnsafeUpdateVersionAnnotation is set (see validateTopologyVersionUpdate).
func (webhook *Cluster) validateTopologyWorkerVersionsUpdate(ctx context.Context, oldCluster, newCluster *clusterv1.Cluster, fldPath *field.Path) field.ErrorList {
	// If the feature gate is disabled every version is rejected by validateTopologyWorkerVersionsFeatureGate,
	// so the only valid change is unsetting a version. It is always allowed, otherwise a version
	// behind Cluster.spec.topology.version could never be removed.
	if !features.Gates.Enabled(features.ClusterTopologyWorkerVersionPinning) {
		return nil
	}

	changes := workerVersionChanges(oldCluster, newCluster, fldPath)
	if len(changes) == 0 {
		return nil
	}

	// The version of the control plane is the ceiling for every version, in addition to
	// Cluster.spec.topology.version: a MachineDeployment/MachinePool with its own version is rolled
	// out as soon as the version changes, so it must never get ahead of the control plane.
	// Note: the control plane is read only if at least one version is set; unsetting a version never depends on it.
	// Note: if the control plane cannot be read the change is rejected, because it cannot be validated.
	var controlPlaneVersion *semver.Version
	if slices.ContainsFunc(changes, func(change workerVersionChange) bool { return change.newVersion != "" }) {
		// Like Cluster.spec.topology.version, a version can be set only while the Cluster is not
		// completing a previous upgrade. This also ensures that the version of the control plane is
		// the version it runs, not the target of an upgrade.
		if err := webhook.validateClusterUpgradeCompleted(ctx, oldCluster); err != nil {
			return field.ErrorList{field.Forbidden(fldPath.Child("workers"), fmt.Sprintf("MachineDeployment/MachinePool versions cannot be changed: %v", err))}
		}

		var err error
		controlPlaneVersion, err = getControlPlaneVersion(ctx, webhook.Client, oldCluster)
		if err != nil {
			return field.ErrorList{field.InternalError(fldPath.Child("workers"), pkgerrors.Wrap(err, "failed to validate MachineDeployment/MachinePool versions"))}
		}
	}

	// The MachineDeployments/MachinePools are read to ensure that a version is never unset while
	// they are upgrading, nor before they run it, and that setting a version for the first time never
	// downgrades them.
	// Note: same as above, if they cannot be read the change is rejected.
	mdStates, mpStates, err := webhook.currentWorkerStates(ctx, oldCluster, changes)
	if err != nil {
		return field.ErrorList{field.InternalError(fldPath.Child("workers"), pkgerrors.Wrap(err, "failed to validate MachineDeployment/MachinePool versions"))}
	}

	var allErrs field.ErrorList
	for _, change := range changes {
		state, ok := mdStates[change.topologyName]
		if change.isMachinePool {
			state, ok = mpStates[change.topologyName]
		}
		var currentState *workerState
		if ok {
			currentState = &state
		}
		allErrs = append(allErrs, validateWorkerVersionUpdate(change, controlPlaneVersion, currentState, newCluster.Spec.Topology.Version)...)
	}

	return allErrs
}

// validateClusterUpgradeCompleted returns an error if the control plane or the MachineDeployments/MachinePools
// of the Cluster are still completing a previous upgrade, or if the AfterClusterUpgrade hook is still blocking.
func (webhook *Cluster) validateClusterUpgradeCompleted(ctx context.Context, cluster *clusterv1.Cluster) error {
	topologyVersion, err := semver.ParseTolerant(cluster.Spec.Topology.Version)
	if err != nil {
		return pkgerrors.Wrapf(err, "failed to parse Cluster.spec.topology.version %s", cluster.Spec.Topology.Version)
	}

	allErrs := []error{}
	if err := validateTopologyControlPlaneVersion(ctx, webhook.Client, cluster, topologyVersion); err != nil {
		allErrs = append(allErrs, err)
	}
	if hooks.IsPending(runtimehooksv1.AfterClusterUpgrade, cluster) {
		allErrs = append(allErrs, fmt.Errorf("the %q hook is still blocking", runtimecatalog.HookName(runtimehooksv1.AfterClusterUpgrade)))
	}
	if err := validateTopologyMachineDeploymentVersions(ctx, webhook.Client, cluster, topologyVersion); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateTopologyMachinePoolVersions(ctx, webhook.Client, webhook.ClusterCacheReader, cluster, topologyVersion); err != nil {
		allErrs = append(allErrs, err)
	}
	return kerrors.NewAggregate(allErrs)
}

// workerState is the current state of a MachineDeployment/MachinePool.
type workerState struct {
	name      string
	version   string
	upgrading bool
}

// currentWorkerStates returns the current state of the MachineDeployments/MachinePools whose
// version changes, keyed by their topology name.
func (webhook *Cluster) currentWorkerStates(ctx context.Context, cluster *clusterv1.Cluster, changes []workerVersionChange) (map[string]workerState, map[string]workerState, error) {
	mdChanges := sets.Set[string]{}
	mpChanges := sets.Set[string]{}
	for _, change := range changes {
		if change.isMachinePool {
			mpChanges.Insert(change.topologyName)
		} else {
			mdChanges.Insert(change.topologyName)
		}
	}

	listOptions := []client.ListOption{
		client.MatchingLabels{
			clusterv1.ClusterNameLabel:          cluster.Name,
			clusterv1.ClusterTopologyOwnedLabel: "",
		},
		client.InNamespace(cluster.Namespace),
	}

	mdStates := map[string]workerState{}
	if mdChanges.Len() > 0 {
		mds := &clusterv1.MachineDeploymentList{}
		if err := webhook.Client.List(ctx, mds, listOptions...); err != nil {
			return nil, nil, pkgerrors.Wrap(err, "failed to get MachineDeployments")
		}
		for i := range mds.Items {
			md := &mds.Items[i]
			topologyName := md.Labels[clusterv1.ClusterTopologyMachineDeploymentNameLabel]
			if !mdChanges.Has(topologyName) {
				continue
			}
			upgrading, err := check.IsMachineDeploymentUpgrading(ctx, webhook.Client, md)
			if err != nil {
				return nil, nil, err
			}
			mdStates[topologyName] = workerState{name: md.Name, version: md.Spec.Template.Spec.Version, upgrading: upgrading}
		}
	}

	mpStates := map[string]workerState{}
	if mpChanges.Len() > 0 {
		mps := &clusterv1.MachinePoolList{}
		if err := webhook.Client.List(ctx, mps, listOptions...); err != nil {
			return nil, nil, pkgerrors.Wrap(err, "failed to get MachinePools")
		}
		changedMPs := slices.DeleteFunc(slices.Clone(mps.Items), func(mp clusterv1.MachinePool) bool {
			return !mpChanges.Has(mp.Labels[clusterv1.ClusterTopologyMachinePoolNameLabel])
		})
		var wlClient client.Reader
		if len(changedMPs) > 0 {
			var err error
			wlClient, err = webhook.ClusterCacheReader.GetReader(ctx, client.ObjectKeyFromObject(cluster))
			if err != nil {
				return nil, nil, pkgerrors.Wrap(err, "unable to get client for workload cluster")
			}
		}
		for i := range changedMPs {
			mp := &changedMPs[i]
			topologyName := mp.Labels[clusterv1.ClusterTopologyMachinePoolNameLabel]
			upgrading, err := check.IsMachinePoolUpgrading(ctx, wlClient, mp)
			if err != nil {
				return nil, nil, err
			}
			mpStates[topologyName] = workerState{name: mp.Name, version: mp.Spec.Template.Spec.Version, upgrading: upgrading}
		}
	}

	return mdStates, mpStates, nil
}

// workerVersionChange is a change to the version of a MachineDeployment/MachinePool topology.
type workerVersionChange struct {
	topologyName  string
	isMachinePool bool
	oldVersion    string
	newVersion    string
	fldPath       *field.Path
}

// workerVersionChanges returns the changes to the MachineDeployment/MachinePool topology versions.
// Note: a MachineDeployment/MachinePool added to the topology with a version is a change from no version.
func workerVersionChanges(oldCluster, newCluster *clusterv1.Cluster, fldPath *field.Path) []workerVersionChange {
	var changes []workerVersionChange

	oldMDVersions := map[string]string{}
	for _, md := range oldCluster.Spec.Topology.Workers.MachineDeployments {
		oldMDVersions[md.Name] = md.Version
	}
	for _, md := range newCluster.Spec.Topology.Workers.MachineDeployments {
		if oldMDVersions[md.Name] == md.Version {
			continue
		}
		changes = append(changes, workerVersionChange{
			topologyName: md.Name,
			oldVersion:   oldMDVersions[md.Name],
			newVersion:   md.Version,
			fldPath:      fldPath.Child("workers", "machineDeployments").Key(md.Name).Child("version"),
		})
	}

	oldMPVersions := map[string]string{}
	for _, mp := range oldCluster.Spec.Topology.Workers.MachinePools {
		oldMPVersions[mp.Name] = mp.Version
	}
	for _, mp := range newCluster.Spec.Topology.Workers.MachinePools {
		if oldMPVersions[mp.Name] == mp.Version {
			continue
		}
		changes = append(changes, workerVersionChange{
			topologyName:  mp.Name,
			isMachinePool: true,
			oldVersion:    oldMPVersions[mp.Name],
			newVersion:    mp.Version,
			fldPath:       fldPath.Child("workers", "machinePools").Key(mp.Name).Child("version"),
		})
	}

	return changes
}

// validateWorkerVersionUpdate validates a change to the version of a MachineDeployment/MachinePool topology.
// Note: currentState is nil if the MachineDeployment/MachinePool does not exist yet.
// Note: controlPlaneVersion is nil if the version is unset.
func validateWorkerVersionUpdate(change workerVersionChange, controlPlaneVersion *semver.Version, currentState *workerState, topologyVersion string) field.ErrorList {
	kind := "MachineDeployment"
	if change.isMachinePool {
		kind = "MachinePool"
	}

	// Unpinning returns the MachineDeployment/MachinePool to cluster-managed versioning, which is
	// only safe once it is already at the version the Cluster manages it to.
	// Note: setting a version is already rejected while any MachineDeployment/MachinePool is upgrading,
	// see validateClusterUpgradeCompleted.
	if change.newVersion == "" {
		if currentState != nil && currentState.upgrading {
			return field.ErrorList{field.Invalid(change.fldPath, change.newVersion,
				fmt.Sprintf("version cannot be unset while %s %s is still completing a previous upgrade", kind, currentState.name))}
		}
		if change.oldVersion != topologyVersion {
			return field.ErrorList{field.Invalid(change.fldPath, change.newVersion,
				fmt.Sprintf("version can be unset only if it is equal to Cluster.spec.topology.version %q, current version is %q", topologyVersion, change.oldVersion))}
		}
		// The version must also have reached the MachineDeployment/MachinePool, otherwise it would
		// return to cluster-managed versioning while still running an older version.
		if currentState != nil {
			oldVersion, oldErr := semver.ParseTolerant(change.oldVersion)
			runningVersion, runningErr := semver.ParseTolerant(currentState.version)
			if oldErr != nil || runningErr != nil || version.Compare(oldVersion, runningVersion, version.WithBuildTags()) != 0 {
				return field.ErrorList{field.Invalid(change.fldPath, change.newVersion,
					fmt.Sprintf("version can be unset only once %s %s runs version %q, current version is %q", kind, currentState.name, change.oldVersion, currentState.version))}
			}
		}
		return nil
	}

	newVersion, err := semver.ParseTolerant(change.newVersion)
	if err != nil {
		// Note: already reported by validateTopologyWorkerVersions.
		return nil
	}

	var allErrs field.ErrorList
	if change.oldVersion != "" {
		oldVersion, err := semver.ParseTolerant(change.oldVersion)
		if err != nil {
			return field.ErrorList{field.Invalid(change.fldPath, change.oldVersion, "old version must be a valid semantic version")}
		}
		if version.Compare(newVersion, oldVersion, version.WithBuildTags()) < 0 {
			allErrs = append(allErrs, field.Invalid(change.fldPath, change.newVersion,
				fmt.Sprintf("version cannot be decreased from %q to %q", change.oldVersion, change.newVersion)))
		}
	} else if currentState != nil {
		// When a version is set for the first time there is no previous version to compare to, and
		// the MachineDeployment/MachinePool can run a version other than Cluster.spec.topology.version,
		// e.g. while its upgrade is deferred. Compare to the version it currently runs instead, so that
		// setting a version never downgrades it.
		runningVersion, err := semver.ParseTolerant(currentState.version)
		if err != nil {
			return field.ErrorList{field.Invalid(change.fldPath, currentState.version, "current version must be a valid semantic version")}
		}
		if version.Compare(newVersion, runningVersion, version.WithBuildTags()) < 0 {
			allErrs = append(allErrs, field.Invalid(change.fldPath, change.newVersion,
				fmt.Sprintf("version cannot be lower than the version currently running %q", currentState.version)))
		}
	}

	if controlPlaneVersion != nil {
		switch {
		case version.Compare(newVersion, *controlPlaneVersion, version.WithBuildTags()) == 1:
			allErrs = append(allErrs, field.Invalid(change.fldPath, change.newVersion,
				fmt.Sprintf("version cannot be greater than the control plane version %q", controlPlaneVersion)))
		case !workerVersionSkewSupported(*controlPlaneVersion, newVersion):
			allErrs = append(allErrs, field.Invalid(change.fldPath, change.newVersion,
				fmt.Sprintf("version does not conform to the Kubernetes version skew policy: it cannot be more than %d minor versions older than the control plane version %q", maxWorkerMinorVersionSkew, controlPlaneVersion)))
		}
	}

	return allErrs
}

// maxWorkerMinorVersionSkew is the number of minor versions a worker (kubelet) is allowed to lag
// behind the control plane (kube-apiserver).
// See https://kubernetes.io/releases/version-skew-policy/#kubelet
const maxWorkerMinorVersionSkew = uint64(3)

// workerVersionSkewSupported returns true if worker conforms to the Kubernetes version skew policy
// relative to controlPlane: it must be of the same major version, must not be on a newer minor
// version than the control plane, and must not be more than maxWorkerMinorVersionSkew minor
// versions older.
func workerVersionSkewSupported(controlPlane, worker semver.Version) bool {
	if worker.Major != controlPlane.Major {
		return false
	}
	if worker.Minor > controlPlane.Minor {
		return false
	}
	// Note: the check above guarantees worker.Minor <= controlPlane.Minor, which is what keeps this
	// unsigned subtraction from underflowing when the control plane minor version is lower than the
	// tolerated skew. Do not reorder or drop it.
	return controlPlane.Minor-worker.Minor <= maxWorkerMinorVersionSkew
}

// workersOutsideVersionSkew returns the MachineDeployments/MachinePools of the topology whose version
// does not conform to the Kubernetes version skew policy with the given control plane version.
func workersOutsideVersionSkew(topology clusterv1.Topology, controlPlaneVersion semver.Version) []string {
	var workers []string
	for _, md := range topology.Workers.MachineDeployments {
		if mdVersion, err := semver.ParseTolerant(md.Version); err == nil && !workerVersionSkewSupported(controlPlaneVersion, mdVersion) {
			workers = append(workers, fmt.Sprintf("MachineDeployment %s (%s)", md.Name, md.Version))
		}
	}
	for _, mp := range topology.Workers.MachinePools {
		if mpVersion, err := semver.ParseTolerant(mp.Version); err == nil && !workerVersionSkewSupported(controlPlaneVersion, mpVersion) {
			workers = append(workers, fmt.Sprintf("MachinePool %s (%s)", mp.Name, mp.Version))
		}
	}
	return workers
}

// machineDeploymentTopologyVersion returns the version set on the MachineDeploymentTopology with
// the given name, or "" if the topology does not exist or no version is set.
func machineDeploymentTopologyVersion(topology clusterv1.Topology, mdTopologyName string) string {
	for _, mdTopology := range topology.Workers.MachineDeployments {
		if mdTopology.Name == mdTopologyName {
			return mdTopology.Version
		}
	}
	return ""
}

// machinePoolTopologyVersion returns the version set on the MachinePoolTopology with the given
// name, or "" if the topology does not exist or no version is set.
func machinePoolTopologyVersion(topology clusterv1.Topology, mpTopologyName string) string {
	for _, mpTopology := range topology.Workers.MachinePools {
		if mpTopology.Name == mpTopologyName {
			return mpTopology.Version
		}
	}
	return ""
}

func getControlPlaneVersion(ctx context.Context, ctrlClient client.Reader, cluster *clusterv1.Cluster) (*semver.Version, error) {
	cp, err := external.GetObjectFromContractVersionedRef(ctx, ctrlClient, cluster.Spec.ControlPlaneRef, cluster.Namespace)
	if err != nil {
		return nil, pkgerrors.Wrap(err, "failed to get control plane object")
	}

	cpVersionString, err := contract.ControlPlane().Version().Get(cp)
	if err != nil {
		return nil, pkgerrors.Wrap(err, "failed to get control plane version")
	}

	cpVersion, err := semver.ParseTolerant(*cpVersionString)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to parse control plane version %s", *cpVersionString)
	}

	return &cpVersion, nil
}

func validateMachineHealthChecks(mhcProgramCache cache.Cache[cel.ProgramEntry], cluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass) (admission.Warnings, field.ErrorList) {
	var allWarnings admission.Warnings
	var allErrs field.ErrorList

	fldPath := field.NewPath("spec", "topology", "controlPlane", "healthCheck")

	// Validate ControlPlane MachineHealthCheck if defined.
	if cluster.Spec.Topology.ControlPlane.HealthCheck.IsDefined() {
		// Ensure ControlPlane does not define a MachineHealthCheck if the ClusterClass does not define MachineInfrastructure.
		if clusterClass != nil && !clusterClass.Spec.ControlPlane.MachineInfrastructure.IsDefined() {
			allErrs = append(allErrs, field.Forbidden(
				fldPath,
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
			allErrs = append(allErrs, field.Forbidden(
				fldPath.Child("enabled"),
				fmt.Sprintf("cannot be set to %t as healthCheck definition is not available in the Cluster topology or the ClusterClass", *cluster.Spec.Topology.ControlPlane.HealthCheck.Enabled),
			))
		}
	}

	for i := range cluster.Spec.Topology.Workers.MachineDeployments {
		md := cluster.Spec.Topology.Workers.MachineDeployments[i]
		fldPath := field.NewPath("spec", "topology", "workers", "machineDeployments").Key(md.Name).Child("healthCheck")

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
						allErrs = append(allErrs, field.Forbidden(
							fldPath.Child("enabled"),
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
// TODO: Check if there is already a helper function that can do this.
func machineDeploymentClassOfName(clusterClass *clusterv1.ClusterClass, name string) *clusterv1.MachineDeploymentClass {
	for _, mdClass := range clusterClass.Spec.Workers.MachineDeployments {
		if mdClass.Class == name {
			return &mdClass
		}
	}
	return nil
}

// validateCIDRBlocks ensures the passed CIDR is valid.
func validateCIDRBlocks(fldPath *field.Path, cidrs []string) field.ErrorList {
	var allErrs field.ErrorList
	for i, cidr := range cidrs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			allErrs = append(allErrs, field.Invalid(
				fldPath.Index(i),
				cidr,
				err.Error()))
		}
	}
	return allErrs
}

// DefaultAndValidateVariables can be used to default and validate variables of a Cluster
// based on the corresponding ClusterClass.
// Before it can be used, all fields of the webhooks.Cluster have to be set
// and SetupWithManager has to be called.
// This method can be used when testing the behavior of the desired state computation of
// the Cluster topology controller (because variables are always defaulted and validated
// before the desired state is computed).
func (webhook *Cluster) DefaultAndValidateVariables(ctx context.Context, cluster, oldCluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass) field.ErrorList {
	var allErrs field.ErrorList
	allErrs = append(allErrs, DefaultVariables(cluster, clusterClass)...)

	// Capture variables from old cluster if it is present to be used in validation for transitions that may be specified
	// via CEL validation rules.
	var (
		oldClusterVariables, oldCPOverrides []clusterv1.ClusterVariable
		oldMDVariables                      map[string][]clusterv1.ClusterVariable
		oldMPVariables                      map[string][]clusterv1.ClusterVariable
	)
	if oldCluster != nil {
		oldClusterVariables = oldCluster.Spec.Topology.Variables
		oldCPOverrides = oldCluster.Spec.Topology.ControlPlane.Variables.Overrides

		oldMDVariables = make(map[string][]clusterv1.ClusterVariable, len(oldCluster.Spec.Topology.Workers.MachineDeployments))
		for _, md := range oldCluster.Spec.Topology.Workers.MachineDeployments {
			oldMDVariables[md.Name] = md.Variables.Overrides
		}

		oldMPVariables = make(map[string][]clusterv1.ClusterVariable, len(oldCluster.Spec.Topology.Workers.MachinePools))
		for _, mp := range oldCluster.Spec.Topology.Workers.MachinePools {
			oldMPVariables[mp.Name] = mp.Variables.Overrides
		}
	}

	// Variables must be validated in the defaulting webhook. Variable definitions are stored in the ClusterClass status
	// and are patched in the ClusterClass reconcile.

	// Validate cluster-wide variables.
	allErrs = append(allErrs, variables.ValidateClusterVariables(
		ctx,
		cluster.Spec.Topology.Variables,
		oldClusterVariables,
		clusterClass.Status.Variables,
		field.NewPath("spec", "topology", "variables"))...)

	// Validate ControlPlane variable overrides.
	if len(cluster.Spec.Topology.ControlPlane.Variables.Overrides) > 0 {
		allErrs = append(allErrs, variables.ValidateControlPlaneVariables(
			ctx,
			cluster.Spec.Topology.ControlPlane.Variables.Overrides,
			oldCPOverrides,
			clusterClass.Status.Variables,
			field.NewPath("spec", "topology", "controlPlane", "variables", "overrides"))...,
		)
	}

	// Validate MachineDeployment variable overrides.
	for _, md := range cluster.Spec.Topology.Workers.MachineDeployments {
		// Continue if there are no variable overrides.
		if len(md.Variables.Overrides) == 0 {
			continue
		}
		allErrs = append(allErrs, variables.ValidateMachineVariables(
			ctx,
			md.Variables.Overrides,
			oldMDVariables[md.Name],
			clusterClass.Status.Variables,
			field.NewPath("spec", "topology", "workers", "machineDeployments").Key(md.Name).Child("variables", "overrides"))...,
		)
	}

	// Validate MachinePool variable overrides.
	for _, mp := range cluster.Spec.Topology.Workers.MachinePools {
		// Continue if there are no variable overrides.
		if len(mp.Variables.Overrides) == 0 {
			continue
		}
		allErrs = append(allErrs, variables.ValidateMachineVariables(
			ctx,
			mp.Variables.Overrides,
			oldMPVariables[mp.Name],
			clusterClass.Status.Variables,
			field.NewPath("spec", "topology", "workers", "machinePools").Key(mp.Name).Child("variables", "overrides"))...,
		)
	}
	return allErrs
}

// DefaultVariables defaults variables in the Cluster based on information in the ClusterClass.
func DefaultVariables(cluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass) field.ErrorList {
	var allErrs field.ErrorList
	if cluster == nil {
		return field.ErrorList{field.InternalError(field.NewPath(""), pkgerrors.New("Cluster can not be nil"))}
	}
	if clusterClass == nil {
		return field.ErrorList{field.InternalError(field.NewPath(""), pkgerrors.New("ClusterClass can not be nil"))}
	}

	// Default cluster-wide variables.
	defaultedVariables, errs := variables.DefaultClusterVariables(cluster.Spec.Topology.Variables, clusterClass.Status.Variables,
		field.NewPath("spec", "topology", "variables"))
	if len(errs) > 0 {
		allErrs = append(allErrs, errs...)
	} else {
		cluster.Spec.Topology.Variables = defaultedVariables
	}

	// Default ControlPlane variable overrides.
	if len(cluster.Spec.Topology.ControlPlane.Variables.Overrides) > 0 {
		defaultedVariables, errs := variables.DefaultMachineVariables(cluster.Spec.Topology.ControlPlane.Variables.Overrides, clusterClass.Status.Variables,
			field.NewPath("spec", "topology", "controlPlane", "variables", "overrides"))
		if len(errs) > 0 {
			allErrs = append(allErrs, errs...)
		} else {
			cluster.Spec.Topology.ControlPlane.Variables.Overrides = defaultedVariables
		}
	}

	// Default MachineDeployment variable overrides.
	for i, md := range cluster.Spec.Topology.Workers.MachineDeployments {
		// Continue if there are no variable overrides.
		if len(md.Variables.Overrides) == 0 {
			continue
		}
		defaultedVariables, errs := variables.DefaultMachineVariables(md.Variables.Overrides, clusterClass.Status.Variables,
			field.NewPath("spec", "topology", "workers", "machineDeployments").Key(md.Name).Child("variables", "overrides"))
		if len(errs) > 0 {
			allErrs = append(allErrs, errs...)
		} else {
			cluster.Spec.Topology.Workers.MachineDeployments[i].Variables.Overrides = defaultedVariables
		}
	}

	// Default MachinePool variable overrides.
	for i, mp := range cluster.Spec.Topology.Workers.MachinePools {
		// Continue if there are no variable overrides.
		if len(mp.Variables.Overrides) == 0 {
			continue
		}
		defaultedVariables, errs := variables.DefaultMachineVariables(mp.Variables.Overrides, clusterClass.Status.Variables,
			field.NewPath("spec", "topology", "workers", "machinePools").Key(mp.Name).Child("variables", "overrides"))
		if len(errs) > 0 {
			allErrs = append(allErrs, errs...)
		} else {
			cluster.Spec.Topology.Workers.MachinePools[i].Variables.Overrides = defaultedVariables
		}
	}
	return allErrs
}

// ValidateClusterForClusterClass uses information in the ClusterClass to validate the Cluster.
func ValidateClusterForClusterClass(cluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass) field.ErrorList {
	var allErrs field.ErrorList
	if cluster == nil {
		return field.ErrorList{field.InternalError(field.NewPath(""), pkgerrors.New("Cluster can not be nil"))}
	}
	if clusterClass == nil {
		return field.ErrorList{field.InternalError(field.NewPath(""), pkgerrors.New("ClusterClass can not be nil"))}
	}

	// If the ClusterClass defines a list of versions, check the versions are one of them.
	if len(clusterClass.Spec.KubernetesVersions) > 0 {
		versions := sets.New(clusterClass.Spec.KubernetesVersions...)
		if !versions.Has(cluster.Spec.Topology.Version) {
			allErrs = append(allErrs, field.Invalid(
				field.NewPath("spec", "topology", "version"),
				cluster.Spec.Topology.Version,
				"version must match one of the versions defined in the ClusterClass",
			))
		}
		for _, md := range cluster.Spec.Topology.Workers.MachineDeployments {
			if md.Version != "" && !versions.Has(md.Version) {
				allErrs = append(allErrs, field.Invalid(
					field.NewPath("spec", "topology", "workers", "machineDeployments").Key(md.Name).Child("version"),
					md.Version,
					"version must match one of the versions defined in the ClusterClass",
				))
			}
		}
		for _, mp := range cluster.Spec.Topology.Workers.MachinePools {
			if mp.Version != "" && !versions.Has(mp.Version) {
				allErrs = append(allErrs, field.Invalid(
					field.NewPath("spec", "topology", "workers", "machinePools").Key(mp.Name).Child("version"),
					mp.Version,
					"version must match one of the versions defined in the ClusterClass",
				))
			}
		}
	}

	allErrs = append(allErrs, check.MachineDeploymentTopologiesAreValidAndDefinedInClusterClass(cluster, clusterClass)...)

	allErrs = append(allErrs, check.MachinePoolTopologiesAreValidAndDefinedInClusterClass(cluster, clusterClass)...)

	return allErrs
}

// validateClusterClassExistsAndIsReconciled will try to get the ClusterClass referenced in the Cluster. If it does not exist or is not reconciled it will add a warning.
// In any other case it will return an error.
func (webhook *Cluster) validateClusterClassExistsAndIsReconciled(ctx context.Context, newCluster *clusterv1.Cluster) (*clusterv1.ClusterClass, admission.Warnings, error) {
	var allWarnings admission.Warnings
	clusterClass, clusterClassNotReconciled, clusterClassNotFound, err := webhook.pollClusterClassForCluster(ctx, newCluster)
	// Add a warning if the Class does not exist or if it has not been successfully reconciled.
	switch {
	case err != nil:
		allWarnings = append(allWarnings,
			fmt.Sprintf(
				"Cluster refers to ClusterClass %s, but this ClusterClass could not be retrieved. "+
					"Cluster topology has not been fully validated: %s", newCluster.GetClassKey(), err.Error()),
		)
	case clusterClassNotFound:
		allWarnings = append(allWarnings,
			fmt.Sprintf(
				"Cluster refers to ClusterClass %s, but this ClusterClass does not exist. "+
					"Cluster topology has not been fully validated. "+
					"The ClusterClass must be created to reconcile the Cluster", newCluster.GetClassKey()),
		)
	case clusterClassNotReconciled:
		allWarnings = append(allWarnings,
			fmt.Sprintf(
				"Cluster refers to ClusterClass %s, but this ClusterClass hasn't been successfully reconciled. "+
					"Cluster topology has not been fully validated. "+
					"Please take a look at the ClusterClass status", newCluster.GetClassKey()),
		)
	}
	return clusterClass, allWarnings, err
}

// pollClusterClassForCluster will retry getting the ClusterClass referenced in the Cluster for two seconds.
func (webhook *Cluster) pollClusterClassForCluster(ctx context.Context, cluster *clusterv1.Cluster) (_ *clusterv1.ClusterClass, clusterClassNotReconciled, clusterClassNotFound bool, _ error) {
	var errClusterClassNotReconciled = pkgerrors.New("ClusterClass is not successfully reconciled")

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
		if pkgerrors.Is(clusterClassPollErr, errClusterClassNotReconciled) {
			// Return ClusterClass if we were able to get it and it's just not reconciled.
			return clusterClass, true, false, nil
		}
		return nil, false, false, clusterClassPollErr
	}
	return clusterClass, false, false, nil
}

// clusterClassIsReconciled returns errClusterClassNotReconciled if the ClusterClass has not successfully reconciled or if the
// ClusterClass variables have not been successfully reconciled.
func clusterClassIsReconciled(clusterClass *clusterv1.ClusterClass) bool {
	// If the clusterClass metadata generation does not match the status observed generation, the ClusterClass has not been successfully reconciled.
	if clusterClass.Generation != clusterClass.Status.ObservedGeneration {
		return false
	}
	// If the clusterClass does not have ClusterClassVariablesReconciled==True, the ClusterClass has not been successfully reconciled.
	if !conditions.Has(clusterClass, clusterv1.ClusterClassVariablesReadyCondition) ||
		conditions.IsFalse(clusterClass, clusterv1.ClusterClassVariablesReadyCondition) {
		return false
	}
	return true
}

func validateTopologyMetadata(topology clusterv1.Topology, fldPath *field.Path) field.ErrorList {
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

// validateAutoscalerAnnotationsForCluster iterates the MachineDeploymentsTopology objects under Workers and ensures the replicas
// field and min/max annotations for autoscaler are not set at the same time. Optionally it also checks if a given ClusterClass has
// the annotations that may apply to this Cluster.
func validateAutoscalerAnnotationsForCluster(cluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass) field.ErrorList {
	var allErrs field.ErrorList

	if !cluster.Spec.Topology.IsDefined() {
		return allErrs
	}

	fldPath := field.NewPath("spec", "topology")
	for _, mdt := range cluster.Spec.Topology.Workers.MachineDeployments {
		if mdt.Replicas == nil {
			continue
		}
		for k := range mdt.Metadata.Annotations {
			if k == clusterv1.AutoscalerMinSizeAnnotation || k == clusterv1.AutoscalerMaxSizeAnnotation {
				allErrs = append(
					allErrs,
					field.Invalid(
						fldPath.Child("workers", "machineDeployments").Key(mdt.Name).Child("replicas"),
						mdt.Replicas,
						fmt.Sprintf("cannot be set for cluster %q in namespace %q if the same MachineDeploymentTopology has autoscaler annotations",
							cluster.Name, cluster.Namespace),
					),
				)
				break
			}
		}

		// Find a matching MachineDeploymentClass for this MachineDeploymentTopology and make sure it does not have
		// the autoscaler annotations in its Template. Skip this step entirely if clusterClass is nil.
		if clusterClass == nil {
			continue
		}
		for _, mdc := range clusterClass.Spec.Workers.MachineDeployments {
			if mdc.Class != mdt.Class {
				continue
			}
			for k := range mdc.Metadata.Annotations {
				if k == clusterv1.AutoscalerMinSizeAnnotation || k == clusterv1.AutoscalerMaxSizeAnnotation {
					allErrs = append(
						allErrs,
						field.Invalid(
							fldPath.Child("workers", "machineDeployments").Key(mdt.Name).Child("replicas"),
							mdt.Replicas,
							fmt.Sprintf("cannot be set for cluster %q in namespace %q if the source class %q of this MachineDeploymentTopology has autoscaler annotations",
								cluster.Name, cluster.Namespace, mdt.Class),
						),
					)
					break
				}
			}
		}
	}
	return allErrs
}
