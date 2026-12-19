# Workers Configuration

When creating a Cluster managed by Cluster API, you have to define how to manage your worker machines, the
machines where Kubernetes nodes and your workload will be hosted.

Instead of managing each worker machine individually one by one, it is a common practice to manage groups of
worker machines with a similar configuration by using `MachineDeployment` or `MachinePool` resources.

For example, if you are using the `MachineDeployment` resource (see [MachinePools] for the `MachinePool` alternative).

```yaml
---
apiVersion: cluster.x-k8s.io/v1beta2
kind: MachineDeployment
metadata:
  name: my-cluster-md-0
spec:
  clusterName: my-cluster
  replicas: 5
  template:
    spec:
      bootstrap:
        configRef:
          apiGroup: bootstrap.cluster.x-k8s.io
          kind: KubeadmConfigTemplate
          name: my-cluster-workers
      deletion:
        nodeDeletionTimeoutSeconds: 30
      infrastructureRef:
        apiGroup: infrastructure.cluster.x-k8s.io
        kind: VSphereMachineTemplate
        name: my-cluster-worker-machine
      version: v1.34.0
```

> [!TIP]
> [ClusterClass] users can configure worker options (e.g. replicas and variables) directly from the Cluster object using `spec.topology.workers`. See [Cluster Creation].

## Failure domains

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

> [!IMPORTANT]
> Cluster API does not set the `topology.kubernetes.io/zone` label on Nodes.
> This label is usually set by the workload cluster's cloud controller manager.
> Pod topology spread constraints that use this label as their `topologyKey` rely on it,
> so check that your cloud provider integration sets it.

[MachinePools]: ./machine-pools.md
[ClusterClass]: ../cluster-class/index.md
[Cluster Creation]: ../create-cluster/index.md
[Rollout Changes]: ../../lifecycle/rollout.md
