# Failure Domain Operations

Cluster API does not automatically handle failure domain outages or maintenance.

When a failure domain becomes unavailable or needs maintenance, external automation can ensure that the
infrastructure provider no longer reports it as available. This prevents new or replacement control plane Machines from being placed in that failure domain.

For workers managed by MachineDeployments, the automation should also update
`spec.template.spec.failureDomain` to another available failure domain when a rollout is needed.
