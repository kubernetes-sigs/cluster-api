# Failure Domains

## What failure domains are

A failure domain is a part of the infrastructure that can fail independently of other parts, such as a cloud
availability zone. What exactly a failure domain is depends on the infrastructure provider.

Cluster API does not create failure domains. An infrastructure provider that supports failure domains reports them in the status of its InfraCluster resource
(for example, `OpenStackCluster`). Cluster API exposes them through `Cluster.status.failureDomains`:

```yaml
apiVersion: cluster.x-k8s.io/v1beta2
kind: Cluster
metadata:
  name: my-cluster
status:
  failureDomains:
    - name: zone-a
      # Allows control plane Machines in this failure domain (defaults to false if unset).
      controlPlane: true
    - name: zone-b
      controlPlane: true
    - name: zone-c
      controlPlane: true
    - name: zone-d
      controlPlane: false
      # Optional free-form map for provider-specific metadata (not read by core Cluster API).
      attributes:
        example-key: example-value
```

> [!IMPORTANT]
> Cluster API does not set the `topology.kubernetes.io/zone` label on Nodes.
> This label is usually set by the workload cluster's cloud controller manager.
> Pod topology spread constraints that use this label as their `topologyKey` rely on it,
> so check that your cloud provider integration sets it.

## Control plane

Control plane providers are expected to place control plane Machines across failure domains.
For example, the `KubeadmControlPlane` (KCP) controller spreads control plane Machines across failure domains
defined in `Cluster.status.failureDomains`. Only failure domains with `controlPlane: true` are used. If none
are available, KCP creates Machines without `spec.failureDomain`, leaving placement to the infrastructure provider.

Spreading is also respected when deleting control plane Machines, whenever possible. However, spreading is best
effort:

- If there are more replicas than failure domains, some failure domains get more Machines than others
  (for example, 5 replicas in 3 failure domains are spread as 2, 2, and 1).
- KCP does not move existing Machines when `Cluster.status.failureDomains` changes, and a change does not
  trigger a rollout. New failure domains are used when creating new Machines, and Machines in failure domains
  that are no longer used are prioritized for deletion when KCP removes Machines.

> [!TIP]
> With stacked etcd, each control plane Machine runs an etcd member, and etcd requires a majority of members
> to maintain quorum. With 3 replicas across 3 failure domains, the control plane can tolerate losing any
> 1 failure domain. With 3 replicas across 2 failure domains, losing the domain that contains 2 replicas
> breaks quorum. Use an odd number of replicas and enough failure domains with `controlPlane: true` for the
> failures you want to survive.

## Workers with MachineDeployments

A MachineDeployment places all its Machines in a single failure domain, if specified via
`spec.template.spec.failureDomain`. Otherwise, placement is left to the infrastructure provider.

To spread workers across failure domains, create one MachineDeployment per failure domain:

```yaml
apiVersion: cluster.x-k8s.io/v1beta2
kind: MachineDeployment
metadata:
  name: my-cluster-md-zone-a
spec:
  clusterName: my-cluster
  replicas: 2
  template:
    spec:
      bootstrap:
        configRef:
          apiGroup: bootstrap.cluster.x-k8s.io
          kind: KubeadmConfigTemplate
          name: my-cluster-workers
      failureDomain: zone-a
      infrastructureRef:
        apiGroup: infrastructure.cluster.x-k8s.io
        kind: VSphereMachineTemplate
        name: my-cluster-worker-machine
      version: v1.34.0
# Create my-cluster-md-zone-b and my-cluster-md-zone-c in the same way,
# with failureDomain: zone-b and failureDomain: zone-c.
```

Each MachineDeployment has its own replica count. To get an even spread across failure domains, give each
MachineDeployment the same number of replicas.

Changing `spec.template.spec.failureDomain` triggers a rollout, replacing existing Machines with new
Machines in the specified failure domain. See [Rollout Changes] for more details.

If you are using [ClusterClass], a MachineDeployment class can set a default `failureDomain`, and each
MachineDeployment in `Cluster.spec.topology.workers.machineDeployments` can override it.
For example, one MachineDeployment per failure domain with the same class:

```yaml
apiVersion: cluster.x-k8s.io/v1beta2
kind: Cluster
metadata:
  name: my-cluster
spec:
  # Other fields are omitted.
  topology:
    classRef:
      name: vsphere-clusterclass-v0.1.0
    version: v1.34.0
    controlPlane:
      replicas: 3
    workers:
      machineDeployments:
      - class: default-worker
        name: md-zone-a
        replicas: 2
        failureDomain: zone-a
      - class: default-worker
        name: md-zone-b
        replicas: 2
        failureDomain: zone-b
      - class: default-worker
        name: md-zone-c
        replicas: 2
        failureDomain: zone-c
```

## Workers with MachinePools

MachinePools defer placement to underlying infrastructure; check your infrastructure provider's documentation
for how it uses `spec.failureDomains` in MachinePools. See [MachinePools] for more details.

If you are using [ClusterClass], a MachinePool class can set a default list, and each MachinePool in
`Cluster.spec.topology.workers.machinePools` can override it.

```yaml
apiVersion: cluster.x-k8s.io/v1beta2
kind: MachinePool
metadata:
  name: my-cluster-mp-0
spec:
  clusterName: my-cluster
  replicas: 6
  # List of failure domains passed to the infrastructure provider.
  failureDomains:
  - zone-a
  - zone-b
  - zone-c
  template:
    spec:
      # Bootstrap, infrastructure and version fields are omitted.
```

## Failure domain operations

### Failure domain outages and maintenance

Cluster API does not automatically handle failure domain outages or maintenance.

When a failure domain becomes unavailable or needs maintenance, external automation can ensure that the
infrastructure provider no longer reports it as available. This prevents new or replacement control plane Machines from being placed in that failure domain.

For workers managed by MachineDeployments, the automation should also update
`spec.template.spec.failureDomain` to another available failure domain when a rollout is needed.

### Cluster Autoscaler

When using one `MachineDeployment` per failure domain, each `MachineDeployment` is a separate node group.
The Cluster Autoscaler manages scaling of these node groups and can be configured to balance similar
node groups across failure domains. See [Autoscaling] and the
[Cluster Autoscaler documentation](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler)
for details.

[ClusterClass]: ./cluster-class/index.md
[Rollout Changes]: ../lifecycle/rollout.md
[MachinePools]: ./workers/machine-pools.md
[Autoscaling]: ../lifecycle/autoscaling.md
