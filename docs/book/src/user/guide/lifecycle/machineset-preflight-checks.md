# MachineSet Preflight Checks

> [!NOTE]
> The `MachineSetPreflightChecks` feature gate is enabled by default (Beta). It must be set to true in order to use this feature,
> so make sure it was not explicitly disabled.
> See [Feature Gates](../../../reference/feature-gates.md) for more details.

The `MachineSetPreflightChecks` feature can provide additional safety while creating new Machines and remediating existing unhealthy Machines of a MachineSet.

When a MachineSet creates machines under certain circumstances, the operation fails or leads to a new machine that will be deleted and recreated in a short timeframe,
leading to unwanted Machine churn. Some of these circumstances include, but are not limited to, creating a new Machine when Kubernetes version skew could be violated or
joining a Machine when the Control Plane is upgrading leading to failure because of mixed kube-apiserver version or due to the cluster load balancer delays in adapting
to the changes.

Enabling `MachineSetPreflightChecks` provides safety in such circumstances by making sure that a Machine is only created when it is safe to do so.

## Interaction with MachineDeployment rollouts

During a rolling update, the MachineDeployment controller evaluates the same preflight checks for the new MachineSet.
While the preflight checks are not passing, scaling down the old MachineSets for replacing Machines is deferred, because
Machines deleted in this timeframe could not be replaced until the preflight checks pass, e.g. for the whole duration of
a control plane upgrade, and the MachineDeployment would be left with less replicas than desired.

Please note that:
* Scaling down old MachineSets to align to the MachineDeployment `spec.replicas`, e.g. when the user reduces the number
  of replicas, is not deferred.
* Machines rolled out with in-place updates are not impacted, because moving Machines to the new MachineSet does not
  depend on the creation of new Machines.

## Supported PreflightChecks

### `ControlPlaneIsStable`

* This preflight check ensures that the ControlPlane is currently stable i.e. the ControlPlane is currently neither provisioning nor upgrading.
* For Clusters with a managed topology it also checks if a control plane upgrade is pending.
* This preflight check is only performed if:
  * The Cluster uses a ControlPlane provider.
  * ControlPlane version is defined (`ControlPlane.spec.version` is set).

### `KubernetesVersionSkew`

* This preflight check ensures that the MachineSet and the ControlPlane conform to the [Kubernetes version skew](https://kubernetes.io/releases/version-skew-policy/#kubelet).
* This preflight check is only performed if:
  * The Cluster uses a ControlPlane provider.
  * ControlPlane version is defined (`ControlPlane.spec.version` is set).
  * MachineSet version is defined (`MachineSet.spec.template.spec.version` is set).

### `KubeadmVersionSkew`

* This preflight check ensures that the MachineSet and the ControlPlane conform to the [kubeadm version skew](https://kubernetes.io/docs/setup/production-environment/tools/kubeadm/create-cluster-kubeadm/#kubeadm-s-skew-against-kubeadm).
* This preflight check is only performed if:
  * The Cluster uses a ControlPlane provider.
  * ControlPlane version is defined (`ControlPlane.spec.version` is set).
  * MachineSet version is defined (`MachineSet.spec.template.spec.version` is set).
  * MachineSet uses the `Kubeadm` Bootstrap provider.

### `ControlPlaneVersionSkew`

* This preflight check ensures that the MachineSet and the ControlPlane have the same version. The idea behind this
  check is that it doesn't make sense to create a Machine with an old version, if we already know based on the control
  plane version that the Machine has to be replaced soon.
* This preflight check is only performed if:
  * The Cluster has a managed topology
  * The Cluster uses a ControlPlane provider.
  * ControlPlane version is defined (`ControlPlane.spec.version` is set).
  * MachineSet version is defined (`MachineSet.spec.template.spec.version` is set).

## Configuring MachineSet PreflightChecks

By default all preflight checks are enabled for all MachineSets including new and existing MachineSets.
The enabled preflight checks can be overridden with the `--machineset-preflight-checks` command-line flag.

It is also possible to opt-out of one or all of the preflight checks on a per MachineSet basis by specifying a
comma-separated list of the preflight checks via the `machineset.cluster.x-k8s.io/skip-preflight-checks` annotation
on the MachineSet or on the corresponding BootstrapConfigTemplate (annotation on the MachineSet has higher priority).

Examples:
* To opt out of all the preflight checks set the `machineset.cluster.x-k8s.io/skip-preflight-checks: All` annotation.
* To opt out of the `ControlPlaneIsStable` preflight check set the `machineset.cluster.x-k8s.io/skip-preflight-checks: ControlPlaneIsStable` annotation.
* To opt out of multiple preflight checks set the `machineset.cluster.x-k8s.io/skip-preflight-checks: ControlPlaneIsStable,KubernetesVersionSkew` annotation.

> [!TIP]
> **Pro-tip: Set annotation through MachineDeployment**
>
> Because of the [metadata propagation](../../../reference/api/metadata-propagation.md#machinedeployment) rules in Cluster API you can set the `machineset.cluster.x-k8s.io/skip-preflight-checks` annotation
> on a MachineDeployment and it will be automatically set on the MachineSets of that MachineDeployment, including any new MachineSets created when the MachineDeployment performs a rollout.
>
> Please note that if the annotation is set both on a MachineDeployment and on MachineSets the MachineDeployment controller
> will overwrite the annotation on the MachineSets and accordingly the annotation on the MachineDeployment has higher priority.
