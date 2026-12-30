# Cluster validating webhook rules

This is the catalog of the rules enforced by the Cluster validating webhook (`ValidateCreate`, `ValidateUpdate`).
Each group of rules is implemented in its own file (e.g. VER in `cluster_topology_version.go`) and tested by a black-box
test in the matching test file (e.g. `TestClusterWebhookTopologyVersion` in `cluster_topology_version_test.go`). Each
test case name starts with the ID of the rule it tests, and the godoc or a comment in the code names the rules each
function enforces. When you add or change a rule, update this catalog, the code and the tests together;
`Test_clusterRulesCatalog` fails if a rule has no test case or a test case refers to a rule that is not in the catalog.

The defaulting webhook (`Default`, variables) is not covered here.

Legend:
- **When**: C = create, U = update.
- **Result**: the type of the field error and its field path, or a warning. All errors are returned together in one
  `Invalid` API error, so the order of the rules doesn't matter, except where a rule **stops** other rules.
- "ClusterClass available" means that the ClusterClass was found (CLASS-2); it doesn't need to be reconciled.
- Each error is reported once. When an error prevents other rules from running (e.g. a version that can't be parsed),
  they are skipped silently. The only skip that is surfaced is a missing ClusterClass (warning, CLASS-2), because the
  Cluster and its ClusterClass can be applied at the same time.
- Each group validates create and update: `validateClusterTopology` resolves the ClusterClass first (CLASS-2), then
  calls each group once. The rules on update compare with the old Cluster only if it used a ClusterClass and the
  ClusterClass exists; otherwise CLASS-5 or CLASS-6 apply, and the other groups run their rules like on create.
- **Result** uses Forbidden when the request is rejected because of the current state (e.g. an upgrade in progress, a
  pending hook) and Invalid when the value itself is wrong.

## SPEC: Cluster spec

The shape of `spec`: which of `controlPlaneRef`, `infrastructureRef` and `topology` are set, and how that changes.

| ID     | When | Rule                                                                                 | Result                                                      |
|--------|------|--------------------------------------------------------------------------------------|-------------------------------------------------------------|
| SPEC-1 | C/U  | `metadata.name` must be a valid label value                                          | Invalid `metadata.name`, one per violation                  |
| SPEC-2 | C/U  | one of `spec.controlPlaneRef`, `spec.infrastructureRef`, `spec.topology` must be set | Required `spec`                                             |
| SPEC-3 | U    | `spec.infrastructureRef` cannot be removed                                           | Forbidden `spec.infrastructureRef`                          |
| SPEC-4 | U    | `spec.controlPlaneRef` cannot be removed                                             | Forbidden `spec.controlPlaneRef`                            |
| SPEC-5 | C/U  | `spec.clusterNetwork.{pods,services}.cidrBlocks` must be valid CIDRs                 | Invalid `spec.clusterNetwork.<pods,services>.cidrBlocks[i]` |
| SPEC-6 | U    | `spec.topology` cannot be removed                                                    | Forbidden `spec.topology`                                   |

## TOPO: managed topology

The content of `spec.topology` once it is set, for the fields that don't belong to a more specific group below.

| ID     | When | Rule                                                                                                                                                            | Result                                                                          |
|--------|------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------|
| TOPO-1 | C/U  | `spec.topology` requires the ClusterTopology feature gate                                                                                                       | Forbidden `spec.topology`; **stops** all topology rules                         |
| TOPO-2 | C/U  | MachinePools require the MachinePool feature gate                                                                                                               | Forbidden `spec.topology.workers.machinePools`                                  |
| TOPO-3 | C/U  | control plane, MachineDeployment and MachinePool metadata must have valid labels and annotations                                                                | Invalid on `.metadata.labels` / `.metadata.annotations`                         |
| TOPO-4 | C/U  | MachineDeployment `rollout.strategy.rollingUpdate`: `maxUnavailable`/`maxSurge` non-negative int or percentage, not both 0                                      | Invalid on the field                                                            |
| TOPO-5 | C/U  | control plane and MachineDeployment taints must be valid; MachineDeployments cannot have the control plane taint (MachineTaintPropagation feature gate enabled) | Invalid/Forbidden on `.taints`                                                  |
| TOPO-6 | C/U  | MachinePool taints are not supported                                                                                                                            | Forbidden `spec.topology.workers.machinePools[name].taints`                     |
| TOPO-7 | C/U  | MachineDeployment `machineNaming.template` must contain `{{ .random }}`, be a valid template and generate a valid DNS name                                      | Invalid `spec.topology.workers.machineDeployments[name].machineNaming.template` |

## CLASS: ClusterClass reference

| ID      | When | Rule                                                                                                                                                              | Result                                                                                                                                                                                                                                         |
|---------|------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| CLASS-1 | C/U  | `spec.topology.classRef.name` must be set                                                                                                                         | Required `spec.topology.classRef.name`; **stops** all other topology rules                                                                                                                                                                     |
| CLASS-2 | C/U  | the ClusterClass is read, retrying for up to 2s until it is found and reconciled (`metadata.generation` == `status.observedGeneration` and `VariablesReady` true) | not found: warning, the rules that need the ClusterClass are skipped (on update see CLASS-5); not reconciled: warning, the ClusterClass is still used; read error: Internal error `spec.topology.classRef`, **stops** all other topology rules |
| CLASS-3 | C/U  | MachineDeployment topologies: name set and unique, class defined in the ClusterClass (ClusterClass available)                                                     | Required/Invalid `spec.topology.workers.machineDeployments[i].{name,class}`                                                                                                                                                                    |
| CLASS-4 | C/U  | MachinePool topologies: name set and unique, class defined in the ClusterClass (ClusterClass available)                                                           | Required/Invalid `spec.topology.workers.machinePools[i].{name,class}`                                                                                                                                                                          |
| CLASS-5 | U    | the ClusterClass must exist                                                                                                                                       | Internal error `spec.topology.classRef`; **stops** CLASS-6, CLASS-7 and the VER update rules                                                                                                                                                   |
| CLASS-6 | U    | `classRef` cannot be set on an existing Cluster that has no `classRef` yet, unless the `ClusterTopologyUnsafeUpdateClassNameAnnotation` is set                    | Forbidden `spec.topology.classRef`; with or without the annotation it **stops** CLASS-7 and the VER update rules                                                                                                                               |
| CLASS-7 | U    | when `classRef` changes, the old ClusterClass must be readable and compatible with the new one (`check.ClusterClassesAreCompatible`)                              | Forbidden `spec.topology.classRef` if the old ClusterClass can't be read, otherwise the compatibility errors                                                                                                                                   |

## VER: topology version consistency

Rules for any Cluster:

| ID    | When | Rule                                                                                                                                                                                                                                                                                              | Result                                                                                                    |
|-------|------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------|
| VER-1 | C/U  | `spec.topology.version` must start with `v` and be a strict semantic version                                                                                                                                                                                                                      | Invalid `spec.topology.version`, one per violation                                                        |
| VER-2 | C/U  | if the ClusterClass defines `kubernetesVersions`, the topology version and every MachineDeployment/MachinePool version must be one of them, also if they don't change, to ensure consistency with the ClusterClass                                                                                | Invalid `spec.topology.version` / `spec.topology.workers.<machineDeployments,machinePools>[name].version` |
| VER-3 | C/U  | a MachineDeployment/MachinePool version that is set or changed requires the ClusterTopologyWorkerVersionPinning feature gate                                                                                                                                                                      | Forbidden `spec.topology.workers.<machineDeployments,machinePools>[name].version`                         |
| VER-4 | C/U  | a MachineDeployment/MachinePool version must start with `v` and be a strict semantic version                                                                                                                                                                                                      | Invalid `...[name].version`; an unparsable version skips VER-5 and VER-16                                 |
| VER-5 | C/U  | a MachineDeployment/MachinePool version that is set or changed is not greater than the topology version (pre-releases and build tags compared) and is at most 3 minor versions older, with the same major; for unchanged versions the skew is checked by VER-12 when the topology version changes | Invalid `...[name].version`; skipped on update with VER-9                                                 |
| VER-6 | C/U  | no MachineDeployment/MachinePool can have the `ClusterTopologyDeferUpgradeAnnotation` or `ClusterTopologyHoldUpgradeSequenceAnnotation` if any of them has a version                                                                                                                              | Forbidden `...[name].metadata.annotations`, one per annotation                                            |
| VER-7 | C/U  | the `ClusterTopologyUpgradeConcurrencyAnnotation` must be an integer >= 1                                                                                                                                                                                                                         | Invalid `metadata.annotations.topology.cluster.x-k8s.io/upgrade-concurrency`                              |

Rules for an update (they run only if the old Cluster used a ClusterClass and the ClusterClass exists, i.e. CLASS-5 and
CLASS-6 don't stop them):

| ID     | When | Rule                                                                                                                                                                                                           | Result                                                                                                                                                                        |
|--------|------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| VER-8  | U    | the old `spec.topology.version` must be a semantic version (parsed tolerantly; the new one is VER-1)                                                                                                           | Invalid `spec.topology.version`; an invalid old version **stops** VER-10 to VER-14, and the checks of VER-15 and VER-16 that need it                                          |
| VER-9  | U    | with the `ClusterTopologyUnsafeUpdateVersionAnnotation` the version change rules are skipped                                                                                                                   | warning; **stops** VER-5 on update and VER-10 to VER-17 (see below)                                                                                                           |
| VER-10 | U    | a topology version change cannot decrease the version (pre-releases and build tags compared; build tags that can't be compared are accepted)                                                                   | Invalid `spec.topology.version`                                                                                                                                               |
| VER-11 | U    | a topology version change cannot increase the minor version by 2 or more, unless the ClusterClass defines `kubernetesVersions` or a `generateUpgradePlan` extension                                            | Invalid `spec.topology.version`                                                                                                                                               |
| VER-12 | U    | a topology version change cannot exceed the version skew policy (3 minors) for the MachineDeployment/MachinePool versions of the old Cluster                                                                   | Invalid `spec.topology.version`                                                                                                                                               |
| VER-13 | U    | a topology version change is rejected while the `AfterClusterUpgrade` hook is pending                                                                                                                          | Forbidden `spec.topology.version`                                                                                                                                             |
| VER-14 | U    | a topology version change is rejected until the previous upgrade completed (see below)                                                                                                                         | one Forbidden `spec.topology.version` that aggregates all reasons                                                                                                             |
| VER-15 | U    | (feature gate enabled) setting or changing a MachineDeployment/MachinePool version requires the previous upgrade to be completed (see below)                                                                   | Forbidden `...[name].version`, one per reason; Internal error `...[name].version` if the objects can't be read                                                                |
| VER-16 | U    | (feature gate enabled) limits on the version that is set, changed or unset (see below)                                                                                                                         | Invalid `...[name].version` for a set or changed version; Forbidden `...[name].version` for an unset version; Internal error `...[name].version` if the objects can't be read |
| VER-17 | U    | a MachineDeployment/MachinePool version cannot be set, changed or unset in the same request that changes `spec.topology.version`; a MachineDeployment/MachinePool added in the same request can have a version | Forbidden `...[name].version`; **stops** VER-15 and VER-16 for that MachineDeployment/MachinePool                                                                             |

Details:
- VER-14:
  - the control plane of the old Cluster runs the old version and is neither provisioning nor upgrading (skipped if the
    old Cluster has no `controlPlaneRef` yet);
  - every MachineDeployment/MachinePool runs its version (own or topology) and is not upgrading;
  - read errors also reject.
- VER-15:
  - the `AfterClusterUpgrade` hook is not pending;
  - the control plane is as in VER-14;
  - the MachineDeployment/MachinePool whose version changes runs its version and is not upgrading;
  - every MachineDeployment/MachinePool that follows the topology version (no version in the old Cluster, not added,
    removed or changed by the request) runs it and is not upgrading, so that the upgrade of a pinned worker and the
    upgrade of the topology are mutually exclusive also without the hook.
- VER-16:
  - a set or changed version is not greater than the control plane version and within its skew, and not lower than the
    old version;
  - a version set on a topology that had none is not lower than the version the MachineDeployment/MachinePool runs;
  - a version can be unset only if equal to the topology version, only once the MachineDeployment/MachinePool runs it,
    and not while it is upgrading.

- VER-9 skips only the "functional" rules that guard a version change, on update; the rules on the syntax and consistency
  of the objects and the feature gate still run, and so does everything on create:
  - skipped: VER-5 (the version bounds of a MachineDeployment/MachinePool), VER-10 to VER-14 (topology version changes),
    VER-15 to VER-17 (MachineDeployment/MachinePool version changes);
  - not skipped: VER-1, VER-4 (valid versions), VER-2 (versions defined by the ClusterClass), VER-3 (feature gate),
    VER-6, VER-7 (annotations), VER-8 (the old version can be parsed).

Notes:
- VER-2 (for the topology version) and VER-10 to VER-14 are checked in order: the first one that fails is the only error
  for the topology version.
- VER-15 and the VER-16 checks of set or changed versions are skipped if the feature gate is disabled. The VER-16 checks of
  an unset version run also with the feature gate disabled: unsetting a version is then the only change that VER-3 doesn't
  reject, and it must be as safe as with the gate enabled (use VER-9 to force it).
  VER-17 runs like VER-16: for set or changed versions only with the feature gate enabled, for unset versions always.

## MHC: topology health checks

| ID    | When | Rule                                                                                                                                                                     | Result                                                                         |
|-------|------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------|
| MHC-1 | C/U  | a control plane health check requires `spec.controlPlane.machineInfrastructure` in the ClusterClass (ClusterClass available)                                             | Forbidden `spec.topology.controlPlane.healthCheck`                             |
| MHC-2 | C/U  | control plane health check values: `nodeStartupTimeoutSeconds` >= 30 or 0, `unhealthyExpressions` valid CEL, `unhealthyLessThanOrEqualTo` non-negative int or percentage | Invalid on the field                                                           |
| MHC-3 | C/U  | `enabled: true` requires a control plane health check in the topology or in the ClusterClass (ClusterClass available)                                                    | Forbidden `spec.topology.controlPlane.healthCheck.enabled`                     |
| MHC-4 | C/U  | MachineDeployment health check values: as MHC-2, plus `remediation.maxInFlight` non-negative int or percentage                                                           | Invalid on the field                                                           |
| MHC-5 | C/U  | `enabled: true` requires a MachineDeployment health check in the topology or in its MachineDeploymentClass (ClusterClass available, class found)                         | Forbidden `spec.topology.workers.machineDeployments[name].healthCheck.enabled` |
| MHC-6 | C/U  | a health check (control plane or MachineDeployment) with `enabled: false` and other values set                                                                           | warning                                                                        |

## AUTOSCALER: replicas and autoscaler annotations

| ID           | When | Rule                                                                                                                                      | Result                                                            |
|--------------|------|-------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------|
| AUTOSCALER-1 | C/U  | MachineDeployment `replicas` cannot be set together with autoscaler min/max size annotations in its metadata                              | Invalid `spec.topology.workers.machineDeployments[name].replicas` |
| AUTOSCALER-2 | C/U  | MachineDeployment `replicas` cannot be set if its MachineDeploymentClass has autoscaler min/max size annotations (ClusterClass available) | Invalid `spec.topology.workers.machineDeployments[name].replicas` |

## Not covered by the black-box tests

These branches can't be reached through `ValidateCreate`/`ValidateUpdate` with valid objects in the management
cluster:

- parse errors of versions that were already validated (the MachineDeployment/MachinePool versions of the old Cluster,
  MachineDeployment/MachinePool spec versions, control plane version) and errors of the control plane contract (version
  or status fields with a wrong type);
- reads that already succeeded in the same request, because `clusterTopologyState` caches them: the control plane
  object and version after they were read for VER-14 or VER-15;
- guards for cases that the callers already exclude ("should never happen").

## Appendix: call tree

`[STOP]` marks a gate: when it triggers, the functions below it in the same block are not called.
Functions not marked with a file are in the file of their group.

```
ValidateCreate / ValidateUpdate                                  cluster.go
└─ validate(oldCluster, newCluster)                              oldCluster is nil on create
   ├─ validateClusterSpec                                        SPEC-1..6        cluster_spec.go
   │  └─ validateCIDRBlocks
   └─ validateClusterTopology                                    only if spec.topology is set     cluster_topology.go
      ├─ ClusterTopology feature gate                            TOPO-1   [STOP]
      ├─ getClusterClass                                         input: CLASS-1, CLASS-2 [STOP on error]  cluster_topology_clusterclass.go
      │  └─ pollClusterClassForCluster                           also used by Default
      │     └─ clusterClassIsReconciled
      ├─ validateClusterTopologyVersions                         VER-1..17        cluster_topology_version.go
      │  ├─ old Cluster to compare with                          nil on create, without ClusterClass or if the old Cluster didn't use one
      │  ├─ parseClusterTopologyVersions                         VER-1, VER-4, VER-8
      │  │  ├─ parseVersion                                      strict, for the new Cluster
      │  │  └─ parseOldVersion                                   tolerant, for the old Cluster
      │  ├─ unsafe-update-version annotation                     VER-9 warning
      │  ├─ newClusterTopologyState(old Cluster)                 only on update   cluster_topology_version_state.go
      │  ├─ validateClusterTopologyVersion                       VER-2, VER-10..14, first failing rule only
      │  │  ├─ clusterTopologyWorkersLeftOutsideVersionSkew      VER-12
      │  │  ├─ validateControlPlaneUpgradeCompleted              VER-14
      │  │  └─ validateWorkersUpgradeCompleted(allWorkers)       VER-14, once for MachineDeployments, once for MachinePools
      │  │     └─ workerIsUpgrading
      │  └─ validateClusterTopologyWorkersVersion                VER-7, VER-6, VER-2 for every version, then per set, changed or unset version
      │     ├─ validateClusterTopologyUpgradeConcurrencyAnnotation   VER-7
      │     ├─ validateClusterTopologyWorkersUpgradeSequenceAnnotations   VER-6, if any worker is pinned
      │     ├─ validateClusterTopologyWorkerPinnedVersion        VER-3, VER-5 (not on update with VER-9); on update VER-17 [STOP], VER-15, VER-16 [STOP] with VER-9 or the feature gate disabled
      │     │  ├─ validateClusterTopologyWorkerVersionNotChangedWithTopologyVersion   VER-17
      │     │  ├─ clusterTopologyState.getWorker
      │     │  ├─ validateControlPlaneUpgradeCompleted           VER-15
      │     │  ├─ workerIsUpgrading                              VER-15
      │     │  └─ validateWorkersUpgradeCompleted(followerWorkersOf)   VER-15, workers following the topology version
      │     └─ validateClusterTopologyWorkerUnpinnedVersion      on update VER-17 [STOP], VER-16 [STOP] with VER-9
      │        ├─ validateClusterTopologyWorkerVersionNotChangedWithTopologyVersion   VER-17
      │        └─ clusterTopologyState.getWorker
      ├─ validateClusterTopologyHealthChecks                     MHC-1..6         cluster_topology_healthcheck.go
      │  └─ machineDeploymentClassOfName
      ├─ validateClusterTopologyClassRef                         CLASS-3..7       cluster_topology_clusterclass.go
      │  ├─ check.MachineDeploymentTopologiesAreValidAndDefinedInClusterClass   CLASS-3 (skipped without ClusterClass)
      │  ├─ check.MachinePoolTopologiesAreValidAndDefinedInClusterClass         CLASS-4 (skipped without ClusterClass)
      │  └─ check.ClusterClassesAreCompatible                    CLASS-7, if classRef changes
      ├─ validateClusterTopologyAutoscaler                       AUTOSCALER-1, 2  cluster_topology_autoscaler.go
      ├─ validateMachinePoolsFeatureGate                         TOPO-2           machinepool.go
      ├─ validateClusterTopologyMetadata                         TOPO-3
      ├─ validateClusterTopologyWorkersRollout                   TOPO-4
      ├─ validateClusterTopologyWorkersMachineNaming             TOPO-7
      │  └─ validateMDMachineNaming                              machinedeployment.go
      └─ validateClusterTopologyTaints                           TOPO-5, TOPO-6
```

The versions are parsed once: `parseClusterTopologyVersions` returns a `clusterTopologyVersions` with the old and new
version of the topology and of each MachineDeployment/MachinePool topology (nil if not set or invalid). On update,
`clusterTopologyState` reads the objects managed by the topology of the old Cluster (its `controlPlaneRef` refers to the
control plane that runs today), at most once per request:

```
clusterTopologyState                                             cluster_topology_version_state.go
├─ getControlPlane          ← validateControlPlaneUpgradeCompleted, getControlPlaneVersion (not read if controlPlaneRef is not set)
├─ getControlPlaneVersion   ← validateControlPlaneUpgradeCompleted
├─ getMachineDeployments    ← validateWorkersUpgradeCompleted, getWorker (via getWorkers)
├─ getMachinePools          ← validateWorkersUpgradeCompleted, getWorker (via getWorkers)
└─ getWorkloadClient        ← validateWorkersUpgradeCompleted, workerState.isUpgrading of a MachinePool
```

Each `worker` returned by `getMachineDeployments`/`getMachinePools` checks whether it is upgrading with
`check.IsMachineDeploymentUpgrading` or `check.IsMachinePoolUpgrading`.
