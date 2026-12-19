# Control Plane Configuration

When creating a cluster managed by Cluster API, you have to define options for managing the cluster's control plane.

This is achieved by defining a control plane resource (for example, a `KubeadmControlPlane`).

For example, if you are using the [kubeadm control plane provider].

```yaml
---
apiVersion: controlplane.cluster.x-k8s.io/v1beta2
kind: KubeadmControlPlane
metadata:
  name: my-cluster-controlplane
spec:
  kubeadmConfigSpec:
    clusterConfiguration:
      controllerManager:
        extraArgs:
          - name: cloud-provider
            value: external
    initConfiguration:
      nodeRegistration:
        criSocket: /var/run/containerd/containerd.sock
        kubeletExtraArgs:
          - name: cloud-provider
            value: external
        name: '{{ local_hostname }}'
    joinConfiguration:
      nodeRegistration:
        criSocket: /var/run/containerd/containerd.sock
        kubeletExtraArgs:
          - name: cloud-provider
            value: external
        name: '{{ local_hostname }}'
    users:
      - name: my-cluster-admin
        sshAuthorizedKeys:
          - '...'
        sudo: ALL=(ALL) NOPASSWD:ALL
  machineTemplate:
    spec:
      deletion:
        nodeDeletionTimeoutSeconds: 0
      infrastructureRef:
        apiGroup: infrastructure.cluster.x-k8s.io
        kind: VSphereMachineTemplate
        name: my-cluster-control-plane-machine-infrastructure
  replicas: 3
  version: v1.34.0
```

See documentation for the specific control plane provider for more details.

> [!IMPORTANT]
> Depending on the control plane provider you are planning to use, some additional prerequisites should be satisfied
> before configuring a cluster with Cluster API.
> See [Required configuration for common providers] for more details.

> [!TIP]
> If you are using [ClusterClass], the [ClusterClass] author will take ownership of the responsibility of defining
> control plane resources, hiding all the complexity.
>
> [ClusterClass] users can configure control plane options directly from the Cluster object. See [Cluster Creation].

## Failure domains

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

[Required configuration for common providers]: ../../../quick-start.md#required-configuration-for-common-providers
[ClusterClass]: ../cluster-class/index.md
[Cluster Creation]: ../create-cluster/index.md
[kubeadm control plane provider]: ./kubeadm-control-plane/index.md
