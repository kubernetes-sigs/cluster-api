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
	"strconv"
	"strings"

	"github.com/blang/semver/v4"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimecatalog "sigs.k8s.io/cluster-api/api/runtime/catalog"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	"sigs.k8s.io/cluster-api/internal/contract"
	"sigs.k8s.io/cluster-api/pkg/features"
	"sigs.k8s.io/cluster-api/pkg/runtimesdk/hooks"
	"sigs.k8s.io/cluster-api/util/version"
)

// validateClusterTopologyVersions validates the versions of the topology (VER-1 to VER-17): Cluster.spec.topology.version
// with validateClusterTopologyVersion and the MachineDeployment/MachinePool versions with
// validateClusterTopologyWorkersVersion.
func (webhook *Cluster) validateClusterTopologyVersions(ctx context.Context, oldCluster, newCluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass, topologyPath *field.Path) (admission.Warnings, field.ErrorList) {
	log := ctrl.LoggerFrom(ctx)

	// The versions are compared with the old Cluster only if it used a ClusterClass and the ClusterClass of the new
	// Cluster exists, otherwise the version rules run like on create.
	// Note: If the old Cluster didn't use a ClusterClass, there is no topology to compare with; the update is rejected by
	// CLASS-6, unless the unsafe-update-class-name annotation is set.
	// Note: If the ClusterClass of the new Cluster doesn't exist, the update is rejected by CLASS-5; the comparison is
	// skipped to not report follow-up errors, e.g. that the control plane is still upgrading.
	if oldCluster != nil && (clusterClass == nil || !oldCluster.Spec.Topology.IsDefined() || oldCluster.GetClassKey().Name == "") {
		oldCluster = nil
	}

	// Parse all the version once, and a version that can't be parsed is reported once: the rules that need it
	// are skipped (VER-1, VER-4, VER-8).
	versions, allErrs := parseClusterTopologyVersions(oldCluster, newCluster, topologyPath)

	// VER-9: Add warning if the unsafe-update-version annotation is set.
	// Note: this is done here to avoid adding the warning more than once.
	var allWarnings admission.Warnings
	if _, ok := newCluster.GetAnnotations()[clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation]; ok && oldCluster != nil {
		warningMsg := fmt.Sprintf("Skipping version validation for Cluster because annotation %q is set.", clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation)
		log.Info(warningMsg)
		allWarnings = append(allWarnings, warningMsg)
	}

	// currentState holds the objects managed by the topology: the control plane, the MachineDeployments and the MachinePools.
	// Each object is read at most once and only when needed; all the rules of an admission request see the same state.
	// Note: The objects are read only on update (the state is nil on create).
	// Note: The old Cluster is used, because it describes what runs now.
	var currentState *clusterTopologyState
	if oldCluster != nil {
		currentState = newClusterTopologyState(webhook.Client, webhook.ClusterCacheReader, oldCluster)
	}

	if err := validateClusterTopologyVersion(ctx, currentState, newCluster, clusterClass, versions, topologyPath); err != nil {
		allErrs = append(allErrs, err)
	}
	allErrs = append(allErrs, validateClusterTopologyWorkersVersion(ctx, currentState, newCluster, clusterClass, versions, topologyPath)...)
	return allWarnings, allErrs
}

// clusterTopologyVersions are the versions of the topology of a new Cluster and, on update, of the old Cluster,
// parsed once per request.
type clusterTopologyVersions struct {
	newVersion       string
	parsedNewVersion *semver.Version

	oldVersion       string
	parsedOldVersion *semver.Version
	workers          []workerVersion
}

// workerVersion is the version of a MachineDeployment/MachinePool topology in the new Cluster and, on update, in the
// old Cluster, parsed once per request.
type workerVersion struct {
	kind        string
	name        string
	annotations map[string]string

	newVersion       string
	parsedNewVersion *semver.Version
	oldVersion       string
	parsedOldVersion *semver.Version

	// removed is true if the topology exists only in the old Cluster.
	removed bool
	// added is true if the topology exists only in the new Cluster.
	added bool
}

func (w workerVersion) key() workerKey {
	return workerKey{kind: w.kind, name: w.name}
}

func (w workerVersion) changed() bool {
	return w.newVersion != w.oldVersion
}

// versionPath returns the path of the version field of the MachineDeployment/MachinePool topology.
func (w workerVersion) versionPath(topologyPath *field.Path) *field.Path {
	return w.path(topologyPath).Child("version")
}

// path returns the path of the MachineDeployment/MachinePool topology.
func (w workerVersion) path(topologyPath *field.Path) *field.Path {
	workersPath := topologyPath.Child("workers", "machineDeployments")
	if w.kind == machinePoolKind {
		workersPath = topologyPath.Child("workers", "machinePools")
	}
	return workersPath.Key(w.name)
}

// workerKey identifies a MachineDeployment/MachinePool topology.
type workerKey struct {
	kind string
	name string
}

// worker returns the versions of the MachineDeployment/MachinePool topology with the given key, or an empty
// workerVersion if there is none.
func (v clusterTopologyVersions) worker(key workerKey) workerVersion {
	for _, w := range v.workers {
		if w.key() == key {
			return w
		}
	}
	return workerVersion{}
}

// parseClusterTopologyVersions parses the versions of the topology of the new Cluster (VER-1, VER-4) and of the old Cluster
// to compare with (VER-8), if any.
// Note: The versions of the new Cluster are parsed strictly; versions of the old Cluster are parsed tolerantly. An
// invalid old topology version is reported (VER-8), while the checks that need an invalid old MachineDeployment/MachinePool
// version are skipped.
func parseClusterTopologyVersions(oldCluster, newCluster *clusterv1.Cluster, fldPath *field.Path) (clusterTopologyVersions, field.ErrorList) {
	var v clusterTopologyVersions
	var allErrs field.ErrorList

	var errs field.ErrorList
	v.newVersion = newCluster.Spec.Topology.Version
	v.parsedNewVersion, errs = parseVersion(v.newVersion, fldPath.Child("version"))
	allErrs = append(allErrs, errs...)

	var oldWorkerVersions []workerVersion
	if oldCluster != nil {
		v.oldVersion = oldCluster.Spec.Topology.Version
		if parsed := parseOldVersion(v.oldVersion); parsed != nil {
			v.parsedOldVersion = parsed
		} else {
			// NOTE: this should never happen because old cluster was valid before. Nevertheless, handling this for extra caution.
			allErrs = append(allErrs, field.Invalid(fldPath.Child("version"), v.oldVersion,
				"old version must be a valid semantic version"))
		}
		oldWorkerVersions = getWorkerVersions(oldCluster.Spec.Topology)
	}

	for _, w := range getWorkerVersions(newCluster.Spec.Topology) {
		if w.newVersion != "" {
			w.parsedNewVersion, errs = parseVersion(w.newVersion, w.versionPath(fldPath))
			allErrs = append(allErrs, errs...)
		}
		if i := slices.IndexFunc(oldWorkerVersions, func(old workerVersion) bool { return old.key() == w.key() }); i >= 0 {
			w.oldVersion = oldWorkerVersions[i].newVersion
			w.parsedOldVersion = parseOldVersion(oldWorkerVersions[i].newVersion)
		} else {
			w.added = true
		}
		v.workers = append(v.workers, w)
	}
	for _, old := range oldWorkerVersions {
		if slices.ContainsFunc(v.workers, func(w workerVersion) bool { return w.key() == old.key() }) {
			continue
		}
		v.workers = append(v.workers, workerVersion{
			kind:             old.kind,
			name:             old.name,
			oldVersion:       old.newVersion,
			parsedOldVersion: parseOldVersion(old.newVersion),
			removed:          true,
		})
	}
	return v, allErrs
}

// parseVersion parses a version that must start with v and be a strict semantic version.
// Note: A version without the v prefix is reported, but still returned because it can be compared.
func parseVersion(v string, fldPath *field.Path) (*semver.Version, field.ErrorList) {
	var allErrs field.ErrorList
	if !strings.HasPrefix(v, "v") {
		allErrs = append(allErrs, field.Invalid(fldPath, v,
			"must start with v"))
	}
	parsed, err := semver.Parse(strings.TrimPrefix(v, "v"))
	if err != nil {
		return nil, append(allErrs, field.Invalid(fldPath, v,
			"version must be a valid semantic version"))
	}
	return &parsed, allErrs
}

// parseOldVersion parses a version of the old Cluster, nil if not set or invalid.
// Note: Versions of the old Cluster are parsed tolerantly, i.e. without requiring the v prefix or a strict semantic
// version like for the new Cluster (VER-1, VER-4), because the request can't change them.
func parseOldVersion(v string) *semver.Version {
	if v == "" {
		return nil
	}
	parsed, err := semver.ParseTolerant(v)
	if err != nil {
		return nil
	}
	return &parsed
}

// getWorkerVersions returns the MachineDeployment topologies, followed by the MachinePool topologies.
func getWorkerVersions(topology clusterv1.Topology) []workerVersion {
	workers := make([]workerVersion, 0, len(topology.Workers.MachineDeployments)+len(topology.Workers.MachinePools))
	for _, md := range topology.Workers.MachineDeployments {
		workers = append(workers, workerVersion{kind: machineDeploymentKind, name: md.Name, newVersion: md.Version, annotations: md.Metadata.Annotations})
	}
	for _, mp := range topology.Workers.MachinePools {
		workers = append(workers, workerVersion{kind: machinePoolKind, name: mp.Name, newVersion: mp.Version, annotations: mp.Metadata.Annotations})
	}
	return workers
}

// validateClusterTopologyVersion validates Cluster.spec.topology.version (VER-2 for the topology version, VER-10 to
// VER-14). The rules on version changes run only if there is an old Cluster to compare with (currentState is nil on
// create), and only the first one that fails is reported.
// Note: The version is parsed by parseClusterTopologyVersions (VER-1, VER-8); the rules on version changes are skipped
// if the version or the old version is invalid.
func validateClusterTopologyVersion(ctx context.Context, currentState *clusterTopologyState, newCluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass, versions clusterTopologyVersions, topologyPath *field.Path) *field.Error {
	fldPath := topologyPath.Child("version")
	fldValue := newCluster.Spec.Topology.Version

	// VER-2: the version must be one of the versions defined in the ClusterClass, if any.
	// Note: This is always checked to ensure consistency with the ClusterClass:
	// e.g. a version could otherwise stay set on a Cluster after changing classRef to a ClusterClass that doesn't define it.
	if clusterClass != nil && len(clusterClass.Spec.KubernetesVersions) > 0 && !slices.Contains(clusterClass.Spec.KubernetesVersions, fldValue) {
		return field.Invalid(fldPath, fldValue,
			"version must match one of the versions defined in the ClusterClass")
	}

	// VER-9: If the unsafe-update-version annotation is set, skip VER-10 to VER-14.
	if _, ok := newCluster.GetAnnotations()[clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation]; ok {
		return nil
	}

	// If one of newVersion or oldVersion is not available, e.g. on create or due to parse error, VER-10 to VER-14 cannot be performed.
	if currentState == nil || versions.parsedNewVersion == nil || versions.parsedOldVersion == nil {
		return nil
	}
	newTopologyVersion, oldTopologyVersion := *versions.parsedNewVersion, *versions.parsedOldVersion

	// Nothing to do if the version does not change.
	if newTopologyVersion.String() == oldTopologyVersion.String() {
		return nil
	}

	// VER-10: the version can only be increased.
	// Note: pre-releases and build tags are compared too, like for MachineDeployment/MachinePool versions. Build tags
	// that can't be compared (e.g. commit hashes) are accepted.
	if version.Compare(newTopologyVersion, oldTopologyVersion, version.WithBuildTags()) < 0 {
		return field.Invalid(fldPath, fldValue,
			fmt.Sprintf("version cannot be decreased from %q to %q", versions.oldVersion, versions.newVersion))
	}

	// VER-11: the minor version cannot be increased by 2 or more.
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
	// Note: Skipped if ClusterClass is nil (already reported by CLASS-5).
	if clusterClass != nil && len(clusterClass.Spec.KubernetesVersions) == 0 && clusterClass.Spec.Upgrade.External.GenerateUpgradePlanExtension == "" {
		ceilVersion := semver.Version{
			Major: oldTopologyVersion.Major,
			Minor: oldTopologyVersion.Minor + 2,
			Patch: 0,
		}
		if version.Compare(newTopologyVersion, ceilVersion, version.WithoutPreReleases()) >= 0 {
			return field.Invalid(fldPath, fldValue,
				fmt.Sprintf("version cannot be increased from %q to %q", versions.oldVersion, versions.newVersion))
		}
	}

	// VER-12: MachineDeployments/MachinePools with their own version are not upgraded together with the Cluster,
	// so the topology version cannot be increased beyond what the Kubernetes version skew policy allows for them.
	if workers := clusterTopologyWorkersLeftOutsideVersionSkew(versions.workers, newTopologyVersion); len(workers) > 0 {
		return field.Invalid(fldPath, fldValue,
			fmt.Sprintf("version does not conform to the Kubernetes version skew policy: it cannot be more than %d minor versions newer than the version of %s", maxWorkerMinorVersionSkew, strings.Join(workers, ", ")))
	}

	// VER-13: the version cannot be changed while the lifecycle hooks of the previous upgrade are still being completed.
	if hooks.IsPending(runtimehooksv1.AfterClusterUpgrade, newCluster) {
		return field.Forbidden(fldPath,
			fmt.Sprintf("version cannot be changed: the %q hook is still blocking", runtimecatalog.HookName(runtimehooksv1.AfterClusterUpgrade)))
	}

	// VER-14: the version cannot be changed until the control plane and the MachineDeployments/MachinePools completed
	// the previous upgrade.
	allErrs := []error{}
	if err := validateControlPlaneUpgradeCompleted(ctx, currentState, versions); err != nil {
		allErrs = append(allErrs, err)
	}
	allErrs = append(allErrs, validateWorkersUpgradeCompleted(ctx, currentState, versions, allWorkers)...)

	if len(allErrs) > 0 {
		return field.Forbidden(fldPath,
			fmt.Sprintf("version cannot be changed: %v", kerrors.NewAggregate(allErrs)))
	}
	return nil
}

// clusterTopologyWorkersLeftOutsideVersionSkew returns the MachineDeployments/MachinePools of the Cluster whose version
// would be left outside of the Kubernetes version skew policy if upgrading the control plane to the given version.
func clusterTopologyWorkersLeftOutsideVersionSkew(workers []workerVersion, newControlPlaneVersion semver.Version) []string {
	var outside []string
	for _, w := range workers {
		// Note: the versions of the old Cluster are used, because they are the versions the
		// MachineDeployments/MachinePools run while the control plane is upgraded.
		if w.parsedOldVersion != nil && !workerVersionSkewSupported(newControlPlaneVersion, *w.parsedOldVersion) {
			outside = append(outside, fmt.Sprintf("%s %s (%s)", w.kind, w.name, w.oldVersion))
		}
	}
	return outside
}

// validateControlPlaneUpgradeCompleted returns an error if the control plane doesn't run the given version
// of the Cluster topology yet, or if it is provisioning or upgrading.
func validateControlPlaneUpgradeCompleted(ctx context.Context, currentState *clusterTopologyState, versions clusterTopologyVersions) error {
	if versions.parsedOldVersion == nil {
		return nil
	}
	oldTopologyVersion := *versions.parsedOldVersion

	cp, err := currentState.getControlPlane(ctx)
	if err != nil {
		return fmt.Errorf("failed to check if control plane is upgrading: %w", err)
	}

	// Note: in a managed topology, ControlPlaneRef is empty on create. Skip the upgrade check.
	if cp == nil {
		return nil
	}

	// Note: getControlPlaneVersion uses the control plane read above.
	cpVersion, err := currentState.getControlPlaneVersion(ctx)
	if err != nil {
		return fmt.Errorf("failed to check if control plane is upgrading: %w", err)
	}
	if cpVersion.String() != oldTopologyVersion.String() {
		return fmt.Errorf("Cluster.spec.topology.version %s was not propagated to control plane yet (control plane version %s)", versions.oldVersion, formatVersion(cpVersion)) //nolint:staticcheck // capitalization is intentional
	}

	provisioning, err := contract.ControlPlane().IsProvisioning(cp)
	if err != nil {
		return fmt.Errorf("failed to check if control plane is provisioning: %w", err)
	}
	if provisioning {
		return errors.New("control plane is currently provisioning")
	}

	upgrading, err := contract.ControlPlane().IsUpgrading(cp)
	if err != nil {
		return fmt.Errorf("failed to check if control plane is upgrading: %w", err)
	}
	if upgrading {
		return errors.New("control plane is completing a previous upgrade")
	}

	return nil
}

// allWorkers selects every MachineDeployment/MachinePool.
func allWorkers(workerState) bool { return true }

// validateWorkersUpgradeCompleted returns an error for the MachineDeployments and one for the MachinePools that are selected
// and don't run their version yet or are upgrading. Their version is the version set on their topology, or the given
// version of the Cluster topology.
// Note: VER-14 selects all the workers, pinned and unpinned.
func validateWorkersUpgradeCompleted(ctx context.Context, currentState *clusterTopologyState, versions clusterTopologyVersions, selected func(workerState) bool) []error {
	var allErrs []error

kinds:
	for _, kind := range []string{machineDeploymentKind, machinePoolKind} {
		allWorkers, err := currentState.getWorkers(ctx, kind)
		if err != nil {
			allErrs = append(allErrs, fmt.Errorf("failed to check if %ss are upgrading: %w", kind, err))
			continue
		}
		workers := []workerState{}
		for _, w := range allWorkers {
			if selected(w) {
				workers = append(workers, w)
			}
		}
		if kind == machinePoolKind && len(workers) > 0 {
			// Note: The workload cluster must be reachable to check if the MachinePools are upgrading.
			if _, err := currentState.getWorkloadClient(ctx); err != nil {
				allErrs = append(allErrs, fmt.Errorf("failed to check if %ss are upgrading: %w", kind, err))
				continue
			}
		}

		upgradingNames := []string{}
		for _, w := range workers {
			upgrading, err := workerIsUpgrading(ctx, versions, w)
			if err != nil {
				// Note: An error from workerIsUpgrading stops the check for that kind only (most likely if one fails, others will fail too).
				allErrs = append(allErrs, err)
				continue kinds
			}
			if upgrading {
				upgradingNames = append(upgradingNames, w.name)
			}
		}
		if len(upgradingNames) > 0 {
			allErrs = append(allErrs, fmt.Errorf("%ss are completing a previous upgrade: [%s]", kind, strings.Join(upgradingNames, ", ")))
		}
	}

	return allErrs
}

// workerIsUpgrading returns true if the MachineDeployment/MachinePool doesn't run its version yet (the version set on its
// topology in the old Cluster, or the old topology version), or if it is upgrading.
func workerIsUpgrading(ctx context.Context, versions clusterTopologyVersions, w workerState) (bool, error) {
	if versions.parsedOldVersion == nil {
		// NOTE: this should never happen because this function is called only if old version is not nil. Nevertheless, handling this for extra caution.
		return false, nil
	}
	oldTopologyVersion := *versions.parsedOldVersion

	// Check if the MachineDeployment/MachinePool version is aligned with the corresponding topology version.
	// A MachineDeployment/MachinePool with its own version intentionally runs a different version than the
	// Cluster topology, so compare to its own version instead.
	desiredVersion := oldTopologyVersion
	if oldPinnedVersion := versions.worker(workerKey{kind: w.kind, name: w.topologyName}).parsedOldVersion; oldPinnedVersion != nil {
		desiredVersion = *oldPinnedVersion
	}
	if w.parsedVersion.String() != desiredVersion.String() {
		return true, nil
	}

	// If the MachineDeployment/MachinePool version is aligned with the corresponding topology version,
	// check if the upgrade is completed for all the controlled Machines.
	upgrading, err := w.isUpgrading(ctx)
	if err != nil {
		return false, err
	}
	return upgrading, nil
}

// validateClusterTopologyWorkersVersion validates the versions of the MachineDeployment/MachinePool topologies
// (VER-2, VER-3, VER-5 to VER-7, VER-9, VER-15 to VER-17).
func validateClusterTopologyWorkersVersion(ctx context.Context, currentState *clusterTopologyState, newCluster *clusterv1.Cluster, clusterClass *clusterv1.ClusterClass, versions clusterTopologyVersions, topologyPath *field.Path) field.ErrorList {
	allErrs := validateClusterTopologyUpgradeConcurrencyAnnotation(newCluster)

	// VER-2: every MachineDeployment/MachinePool version must be one of the versions defined in the ClusterClass, if any.
	// Note: This is always checked to ensure consistency with the ClusterClass:
	// e.g. a version could otherwise stay set on a Cluster after changing classRef to a ClusterClass that doesn't define it.
	if clusterClass != nil && len(clusterClass.Spec.KubernetesVersions) > 0 {
		for _, w := range versions.workers {
			if !w.removed && w.newVersion != "" && !slices.Contains(clusterClass.Spec.KubernetesVersions, w.newVersion) {
				allErrs = append(allErrs, field.Invalid(w.versionPath(topologyPath), w.newVersion,
					"version must match one of the versions defined in the ClusterClass"))
			}
		}
	}

	allErrs = append(allErrs, validateClusterTopologyWorkersUpgradeSequenceAnnotations(versions, topologyPath)...)

	// Nothing to do if the MachineDeployment/MachinePool versions does not change.
	workersVersionChanged := slices.ContainsFunc(versions.workers, func(w workerVersion) bool { return !w.removed && w.changed() })
	if !workersVersionChanged {
		return allErrs
	}

	for _, w := range versions.workers {
		if w.removed {
			continue
		}
		fldPath := w.versionPath(topologyPath)

		// When pinning or changing the pinned version.
		if w.newVersion != "" {
			allErrs = append(allErrs, validateClusterTopologyWorkerPinnedVersion(ctx, currentState, newCluster, versions, w, fldPath)...)
			continue
		}

		// Unpinning returns the MachineDeployment/MachinePool to cluster-managed versioning, which is
		// only safe once it is already at the version the Cluster manages it to.
		allErrs = append(allErrs, validateClusterTopologyWorkerUnpinnedVersion(ctx, currentState, newCluster, versions, w, fldPath)...)
	}
	return allErrs
}

// validateClusterTopologyUpgradeConcurrencyAnnotation validates that the upgrade concurrency annotation is a positive
// number (VER-7).
// Note: this is not strictly related to version validation, but keeping it here because it is related to upgrade.
func validateClusterTopologyUpgradeConcurrencyAnnotation(cluster *clusterv1.Cluster) field.ErrorList {
	concurrency, ok := cluster.Annotations[clusterv1.ClusterTopologyUpgradeConcurrencyAnnotation]
	if !ok {
		return nil
	}

	fldPath := field.NewPath("metadata", "annotations", clusterv1.ClusterTopologyUpgradeConcurrencyAnnotation)
	concurrencyInt, err := strconv.Atoi(concurrency)
	if err != nil {
		return field.ErrorList{field.Invalid(fldPath, concurrency,
			fmt.Errorf("could not parse the value of the annotation: %w", err).Error())}
	}
	if concurrencyInt < 1 {
		return field.ErrorList{field.Invalid(fldPath, concurrency,
			"value cannot be less than 1")}
	}
	return nil
}

// validateClusterTopologyWorkersUpgradeSequenceAnnotations validates that no MachineDeployment/MachinePool has the
// annotations controlling the cluster-level upgrade sequence if any MachineDeployment/MachinePool has its own version
// (VER-6).
// Note: Intentionally the two ways of controlling the upgrade of the workers are exclusive for the whole Cluster, so that
// their combinations don't have to be handled.
// Note: This is checked on every request, not only when a version changes, so that the annotations can't be added later.
func validateClusterTopologyWorkersUpgradeSequenceAnnotations(versions clusterTopologyVersions, topologyPath *field.Path) field.ErrorList {
	if !slices.ContainsFunc(versions.workers, func(w workerVersion) bool { return !w.removed && w.newVersion != "" }) {
		return nil
	}

	var allErrs field.ErrorList
	for _, w := range versions.workers {
		for _, annotation := range []string{clusterv1.ClusterTopologyDeferUpgradeAnnotation, clusterv1.ClusterTopologyHoldUpgradeSequenceAnnotation} {
			// Note: Removed MachineDeployments/MachinePools have no annotations.
			if _, ok := w.annotations[annotation]; ok {
				allErrs = append(allErrs, field.Forbidden(w.path(topologyPath).Child("metadata", "annotations"),
					fmt.Sprintf("the %s annotation cannot be set if any MachineDeployment or MachinePool has a version", annotation)))
			}
		}
	}
	return allErrs
}

// validateClusterTopologyWorkerPinnedVersion validates the version of a MachineDeployment/MachinePool topology when it is
// set for the first time or changed (VER-3, VER-5 on create and update; VER-15 to VER-17 on update).
// Note: currentState is nil on create.
func validateClusterTopologyWorkerPinnedVersion(ctx context.Context, currentState *clusterTopologyState, newCluster *clusterv1.Cluster, versions clusterTopologyVersions, w workerVersion, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	if w.newVersion == "" {
		// NOTE: this should never happen because this func is called only for pinned MachineDeployment/MachinePool. Nevertheless, handling this for extra caution.
		return nil
	}

	// Nothing to do if the MachineDeployment/MachinePool pinned version does not change.
	if w.newVersion == w.oldVersion {
		return nil
	}

	// VER-3: the version requires the ClusterTopologyWorkerVersionPinning feature gate.
	workerVersionPinningEnabled := features.Gates.Enabled(features.ClusterTopologyWorkerVersionPinning)
	if !workerVersionPinningEnabled {
		allErrs = append(allErrs, field.Forbidden(fldPath,
			fmt.Sprintf("can only be set if the %s feature gate is enabled", features.ClusterTopologyWorkerVersionPinning)))
	}

	// Note: if the worker version is not a valid semantic version, do not perform other checks (already reported by VER-4).
	if w.parsedNewVersion == nil {
		return allErrs
	}

	// VER-5 and the rules on version changes (VER-15 to VER-17) are skipped on update if the unsafe-update-version annotation is set (VER-9).
	// Note: The annotation has effect only on update (currentState != nil).
	_, unsafeUpdateVersion := newCluster.GetAnnotations()[clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation]
	unsafeUpdateVersion = unsafeUpdateVersion && currentState != nil

	// VER-5: the version is bounded by the version the Cluster manages the control plane to, because a
	// MachineDeployment/MachinePool with its own version is not upgraded by the cluster-level rollout.
	// Note: pre-releases are compared too, so that a worker never runs a newer version than the
	// control plane, as required by the Kubernetes version skew policy.
	if versions.parsedNewVersion != nil && !unsafeUpdateVersion {
		switch {
		case version.Compare(*w.parsedNewVersion, *versions.parsedNewVersion, version.WithBuildTags()) == 1:
			allErrs = append(allErrs, field.Invalid(fldPath, w.newVersion,
				fmt.Sprintf("version cannot be greater than Cluster.spec.topology.version %q", versions.newVersion)))
		case !workerVersionSkewSupported(*versions.parsedNewVersion, *w.parsedNewVersion):
			allErrs = append(allErrs, field.Invalid(fldPath, w.newVersion,
				fmt.Sprintf("version does not conform to the Kubernetes version skew policy: it cannot be more than %d minor versions older than Cluster.spec.topology.version %q", maxWorkerMinorVersionSkew, versions.newVersion)))
		}
	}

	// The rules VER-15 to VER-17 run only on update, and they are skipped:
	// - if the unsafe-update-version annotation is set (VER-9);
	// - if the feature gate is disabled, because setting the version is already rejected (VER-3).
	if currentState == nil || unsafeUpdateVersion || !workerVersionPinningEnabled {
		return allErrs
	}

	// VER-17: the version cannot change together with Cluster.spec.topology.version.
	if err := validateClusterTopologyWorkerVersionNotChangedWithTopologyVersion(versions, w, fldPath); err != nil {
		return append(allErrs, err)
	}

	// Note: getWorker returns nil if the MachineDeployment/MachinePool does not exist yet.
	wState, err := currentState.getWorker(ctx, w.kind, w.name)
	if err != nil {
		return append(allErrs, field.InternalError(fldPath, err))
	}

	// VER-15: setting or changing a MachineDeployment/MachinePool version requires the previous upgrade to be completed:
	// the AfterClusterUpgrade hook is not pending, the control plane and the MachineDeployment/MachinePool are not upgrading.
	if hooks.IsPending(runtimehooksv1.AfterClusterUpgrade, newCluster) {
		allErrs = append(allErrs, field.Forbidden(fldPath,
			fmt.Sprintf("version cannot be changed: the %q hook is still blocking", runtimecatalog.HookName(runtimehooksv1.AfterClusterUpgrade))))
	}
	if err := validateControlPlaneUpgradeCompleted(ctx, currentState, versions); err != nil {
		allErrs = append(allErrs, field.Forbidden(fldPath,
			fmt.Sprintf("version cannot be changed: %v", err)))
	}
	// Note: Intentionally the workers following Cluster.spec.topology.version are checked too, instead of relying only on the
	// AfterClusterUpgrade hook, which is not pending if the RuntimeSDK feature gate is disabled. This guarantees that
	// pinned workers and the topology upgrade never roll at the same time.
	// Example: the topology went from v1.33.0 to v1.34.0, the control plane runs v1.34.0 and the MachineDeployment md-a (no
	// version) is still rolling from v1.33.0 to v1.34.0. Raising the version of md-b, pinned at v1.33.0, to v1.34.0 would
	// roll md-a and md-b together, so it is rejected until md-a is done.
	if errs := validateWorkersUpgradeCompleted(ctx, currentState, versions, followerWorkersOf(versions)); len(errs) > 0 {
		allErrs = append(allErrs, field.Forbidden(fldPath,
			fmt.Sprintf("version cannot be changed: %v", kerrors.NewAggregate(errs))))
	}
	if wState != nil {
		upgrading, err := workerIsUpgrading(ctx, versions, *wState)
		if err != nil {
			allErrs = append(allErrs, field.InternalError(fldPath, err))
		} else if upgrading {
			allErrs = append(allErrs, field.Forbidden(fldPath,
				fmt.Sprintf("version cannot be changed: %s %s is completing a previous upgrade", wState.kind, wState.name)))
		}
	}

	// VER-16: the version is validated against the version of the control plane, the old version and the version the
	// MachineDeployment/MachinePool runs.

	// Not greater than the control plane version and within its skew.
	// Note: parsedControlPlaneVersion has been read by validateControlPlaneUpgradeCompleted above; it is nil if the
	// control plane doesn't exist yet or can't be read.
	if cpVersion := currentState.parsedControlPlaneVersion; cpVersion != nil {
		switch {
		case version.Compare(*w.parsedNewVersion, *cpVersion, version.WithBuildTags()) == 1:
			allErrs = append(allErrs, field.Invalid(fldPath, w.newVersion,
				fmt.Sprintf("version cannot be greater than the control plane version %q", formatVersion(*cpVersion))))
		case !workerVersionSkewSupported(*cpVersion, *w.parsedNewVersion):
			allErrs = append(allErrs, field.Invalid(fldPath, w.newVersion,
				fmt.Sprintf("version does not conform to the Kubernetes version skew policy: it cannot be more than %d minor versions older than the control plane version %q", maxWorkerMinorVersionSkew, formatVersion(*cpVersion))))
		}
	}

	// Not lower than the old version.
	// Note: Intentionally skipped if the old version can't be parsed, so that the user can replace it with a valid one.
	if w.parsedOldVersion != nil && version.Compare(*w.parsedNewVersion, *w.parsedOldVersion, version.WithBuildTags()) < 0 {
		allErrs = append(allErrs, field.Invalid(fldPath, w.newVersion,
			fmt.Sprintf("version cannot be decreased from %q to %q", w.oldVersion, w.newVersion)))
	}

	// When a version is set for the first time, it cannot be lower than the running version.
	// Note: When a version is set for the first time there is no previous version to compare to, and
	// the MachineDeployment/MachinePool can run a version other than Cluster.spec.topology.version,
	// e.g. while its upgrade is deferred. Compare to the version it currently runs instead, so that
	// setting a version never downgrades it.
	if w.oldVersion == "" && wState != nil {
		if version.Compare(*w.parsedNewVersion, wState.parsedVersion, version.WithBuildTags()) < 0 {
			allErrs = append(allErrs, field.Invalid(fldPath, w.newVersion,
				fmt.Sprintf("version cannot be lower than the version currently running %q", wState.version)))
		}
	}

	return allErrs
}

// followerWorkersOf returns a selector for the MachineDeployments/MachinePools that follow Cluster.spec.topology.version
// in the old Cluster and are not changed by the request: their topology has no version, and it is not added, removed or
// changed. Objects of a topology that doesn't exist anymore (being deleted) are not selected, because they don't follow
// the topology version anymore.
func followerWorkersOf(versions clusterTopologyVersions) func(workerState) bool {
	return func(w workerState) bool {
		wv := versions.worker(workerKey{kind: w.kind, name: w.topologyName})
		return wv.name != "" && !wv.added && !wv.removed && wv.oldVersion == "" && wv.newVersion == ""
	}
}

// validateClusterTopologyWorkerUnpinnedVersion validates the removal of the version of a MachineDeployment/MachinePool
// topology (VER-16, VER-17 on update).
// Note: currentState is nil on create.
func validateClusterTopologyWorkerUnpinnedVersion(ctx context.Context, currentState *clusterTopologyState, newCluster *clusterv1.Cluster, versions clusterTopologyVersions, w workerVersion, fldPath *field.Path) field.ErrorList {
	if w.newVersion != "" {
		// NOTE: this should never happen because this func is called only for unpinned MachineDeployment/MachinePool. Nevertheless, handling this for extra caution.
		return nil
	}

	// if the MachineDeployment/MachinePool was also not pinned, there are no changes to be validated.
	if w.newVersion == w.oldVersion {
		return nil
	}

	// The rules on version changes run only on update, and they are skipped if the unsafe-update-version annotation is set (VER-9).
	// Note: They are checked also if the ClusterTopologyWorkerVersionPinning feature gate is disabled: unsetting a version
	// is then the only change that the feature gate (VER-3) doesn't reject, and it must be safe like with the gate enabled.
	// A version behind Cluster.spec.topology.version can still be removed with the unsafe-update-version annotation.
	if currentState == nil {
		return nil
	}
	if _, ok := newCluster.GetAnnotations()[clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation]; ok {
		return nil
	}

	var allErrs field.ErrorList

	// VER-17: the version cannot be unset together with a change of Cluster.spec.topology.version.
	if err := validateClusterTopologyWorkerVersionNotChangedWithTopologyVersion(versions, w, fldPath); err != nil {
		return append(allErrs, err)
	}

	// A version can be removed from a MachineDeployment/MachinePool only if equal to the topology version.
	newTopologyVersion := versions.newVersion
	if w.oldVersion != newTopologyVersion {
		return append(allErrs, field.Forbidden(fldPath,
			fmt.Sprintf("version can be unset only if it is equal to Cluster.spec.topology.version %q, current version is %q", newTopologyVersion, w.oldVersion)))
	}

	// The version must also have reached the MachineDeployment/MachinePool, otherwise it would
	// return to cluster-managed versioning while still running an older version.

	wState, err := currentState.getWorker(ctx, w.kind, w.name)
	if err != nil {
		return append(allErrs, field.InternalError(fldPath, err))
	}

	if wState != nil {
		if w.parsedOldVersion != nil && version.Compare(*w.parsedOldVersion, wState.parsedVersion, version.WithBuildTags()) != 0 {
			return append(allErrs, field.Forbidden(fldPath,
				fmt.Sprintf("version can be unset only once %s %s runs version %q, current version is %q", wState.kind, wState.name, w.oldVersion, wState.version)))
		}

		if upgrading, err := wState.isUpgrading(ctx); err != nil {
			allErrs = append(allErrs, field.InternalError(fldPath, err))
		} else if upgrading {
			allErrs = append(allErrs, field.Forbidden(fldPath,
				fmt.Sprintf("version cannot be changed: %s %s is completing a previous upgrade", wState.kind, wState.name)))
		}
	}

	return allErrs
}

// validateClusterTopologyWorkerVersionNotChangedWithTopologyVersion returns an error if the version of a
// MachineDeployment/MachinePool topology is set, changed or unset in the same request that changes
// Cluster.spec.topology.version (VER-17).
// Note: A MachineDeployment/MachinePool added in the same request is allowed to have a version, because it doesn't run
// yet; its version is bounded by Cluster.spec.topology.version (VER-5).
func validateClusterTopologyWorkerVersionNotChangedWithTopologyVersion(versions clusterTopologyVersions, w workerVersion, fldPath *field.Path) *field.Error {
	if w.added || !w.changed() || versions.newVersion == versions.oldVersion {
		return nil
	}
	return field.Forbidden(fldPath,
		"version cannot be changed: Cluster.spec.topology.version is changed in the same request")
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
	return controlPlane.Minor-worker.Minor <= maxWorkerMinorVersionSkew
}

// formatVersion returns a parsed version with the v prefix, like the versions in the API.
func formatVersion(v semver.Version) string {
	return "v" + v.String()
}
