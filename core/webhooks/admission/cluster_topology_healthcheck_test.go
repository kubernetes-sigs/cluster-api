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
	"testing"

	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/test/builder"
)

func TestClusterWebhookHealthCheck(t *testing.T) {
	tests := []clusterWebhookTest{
		{
			name:    "MHC-1: accept a control plane health check if the ClusterClass defines machineInfrastructure",
			cluster: newTopologyCluster("v1.30.0", withControlPlaneHealthCheck(validControlPlaneHealthCheck())),
			objects: []client.Object{newClusterClass("class1", withControlPlaneMachineInfrastructure)},
		},
		{
			name:     "MHC-1: reject a control plane health check if the ClusterClass doesn't define machineInfrastructure",
			cluster:  newTopologyCluster("v1.30.0", withControlPlaneHealthCheck(validControlPlaneHealthCheck())),
			objects:  []client.Object{newClusterClass("class1")},
			wantErrs: []string{`spec.topology.controlPlane.healthCheck: Forbidden: can be only set if spec.controlPlane.machineInfrastructure is set in ClusterClass`},
		},
		{
			name: "MHC-2: reject invalid control plane health check values",
			cluster: newTopologyCluster("v1.30.0", withControlPlaneHealthCheck(clusterv1.ControlPlaneTopologyHealthCheck{
				Checks: clusterv1.ControlPlaneTopologyHealthCheckChecks{
					NodeStartupTimeoutSeconds: ptr.To[int32](10),
					UnhealthyExpressions:      []clusterv1.UnhealthyExpression{{Expression: "machine.status ="}},
				},
				Remediation: clusterv1.ControlPlaneTopologyHealthCheckRemediation{
					TriggerIf: clusterv1.ControlPlaneTopologyHealthCheckRemediationTriggerIf{
						UnhealthyLessThanOrEqualTo: new(intstr.FromString("one")),
					},
				},
			})),
			objects: []client.Object{newClusterClass("class1", withControlPlaneMachineInfrastructure)},
			wantErrs: []string{
				`spec.topology.controlPlane.healthCheck.checks.nodeStartupTimeoutSeconds: Invalid value: 10: must be at least 30`,
				"spec.topology.controlPlane.healthCheck.checks.unhealthyExpressions[0].expression: Invalid value: \"machine.status =\": must be a valid CEL expression: " +
					"ERROR: <input>:1:16: Syntax error: token recognition error at: '='\n | machine.status =\n | ...............^",
				`spec.topology.controlPlane.healthCheck.remediation.triggerIf.unhealthyLessThanOrEqualTo: Invalid value: "one": must be either an int or a percentage: invalid value for IntOrString: invalid type: string is not a percentage`,
			},
		},
		{
			name: "MHC-2: reject a negative control plane unhealthyLessThanOrEqualTo",
			cluster: newTopologyCluster("v1.30.0", withControlPlaneHealthCheck(clusterv1.ControlPlaneTopologyHealthCheck{
				Remediation: clusterv1.ControlPlaneTopologyHealthCheckRemediation{
					TriggerIf: clusterv1.ControlPlaneTopologyHealthCheckRemediationTriggerIf{
						UnhealthyLessThanOrEqualTo: new(intstr.FromInt32(-1)),
					},
				},
			})),
			objects:  []client.Object{newClusterClass("class1", withControlPlaneMachineInfrastructure)},
			wantErrs: []string{`spec.topology.controlPlane.healthCheck.remediation.triggerIf.unhealthyLessThanOrEqualTo: Invalid value: "-1": must be greater than or equal to 0`},
		},
		{
			name: "MHC-2: accept a control plane unhealthyLessThanOrEqualTo of 0",
			cluster: newTopologyCluster("v1.30.0", withControlPlaneHealthCheck(clusterv1.ControlPlaneTopologyHealthCheck{
				Remediation: clusterv1.ControlPlaneTopologyHealthCheckRemediation{
					TriggerIf: clusterv1.ControlPlaneTopologyHealthCheckRemediationTriggerIf{
						UnhealthyLessThanOrEqualTo: new(intstr.FromInt32(0)),
					},
				},
			})),
			objects: []client.Object{newClusterClass("class1", withControlPlaneMachineInfrastructure)},
		},
		{
			name: "MHC-2, MHC-4: accept valid CEL expressions",
			cluster: newTopologyCluster("v1.30.0",
				withControlPlaneHealthCheck(clusterv1.ControlPlaneTopologyHealthCheck{
					Checks: clusterv1.ControlPlaneTopologyHealthCheckChecks{
						UnhealthyExpressions: []clusterv1.UnhealthyExpression{{Expression: "node.has_condition('Ready','False')"}},
					},
				}),
				withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
					WithMachineHealthCheck(clusterv1.MachineDeploymentTopologyHealthCheck{
						Checks: clusterv1.MachineDeploymentTopologyHealthCheckChecks{
							UnhealthyExpressions: []clusterv1.UnhealthyExpression{{Expression: "node.has_condition('Ready','Unknown')"}},
						},
					}).
					Build()),
			),
			objects: []client.Object{newClusterClass("class1", withControlPlaneMachineInfrastructure)},
		},
		{
			name: "MHC-3, MHC-5: accept enabling health checks defined in the topology",
			cluster: newTopologyCluster("v1.30.0",
				withControlPlaneHealthCheck(clusterv1.ControlPlaneTopologyHealthCheck{
					Enabled: new(true),
					Checks:  clusterv1.ControlPlaneTopologyHealthCheckChecks{NodeStartupTimeoutSeconds: ptr.To[int32](30)},
				}),
				withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
					WithMachineHealthCheck(clusterv1.MachineDeploymentTopologyHealthCheck{
						Enabled: new(true),
						Checks:  clusterv1.MachineDeploymentTopologyHealthCheckChecks{NodeStartupTimeoutSeconds: ptr.To[int32](30)},
					}).
					Build()),
			),
			objects: []client.Object{newClusterClass("class1", withControlPlaneMachineInfrastructure)},
		},
		{
			name:    "MHC-3: reject enabling the control plane health check if neither the topology nor the ClusterClass define it",
			cluster: newTopologyCluster("v1.30.0", withControlPlaneHealthCheck(clusterv1.ControlPlaneTopologyHealthCheck{Enabled: new(true)})),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.controlPlane.healthCheck.enabled: Forbidden: cannot be set to true as healthCheck definition is not available in the Cluster topology or the ClusterClass`,
			},
		},
		{
			name:    "MHC-3: accept enabling the control plane health check if the ClusterClass defines it",
			cluster: newTopologyCluster("v1.30.0", withControlPlaneHealthCheck(clusterv1.ControlPlaneTopologyHealthCheck{Enabled: new(true)})),
			objects: []client.Object{newClusterClass("class1", func(cc *clusterv1.ClusterClass) {
				cc.Spec.ControlPlane.HealthCheck.Checks.NodeStartupTimeoutSeconds = ptr.To[int32](30)
			})},
		},
		{
			name: "MHC-4: reject invalid MachineDeployment health check values",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
				WithMachineHealthCheck(clusterv1.MachineDeploymentTopologyHealthCheck{
					Checks: clusterv1.MachineDeploymentTopologyHealthCheckChecks{
						NodeStartupTimeoutSeconds: ptr.To[int32](10),
						UnhealthyExpressions:      []clusterv1.UnhealthyExpression{{Expression: "node.metadata.name == 'foo'"}},
					},
					Remediation: clusterv1.MachineDeploymentTopologyHealthCheckRemediation{
						MaxInFlight: new(intstr.FromString("one")),
					},
				}).
				Build())),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].healthCheck.checks.nodeStartupTimeoutSeconds: Invalid value: 10: must be at least 30`,
				"spec.topology.workers.machineDeployments[md-0].healthCheck.checks.unhealthyExpressions[0].expression: Invalid value: \"node.metadata.name == 'foo'\": must be a valid CEL expression: " +
					"ERROR: <input>:1:5: undefined field 'metadata'\n | node.metadata.name == 'foo'\n | ....^",
				`spec.topology.workers.machineDeployments[md-0].healthCheck.remediation.maxInFlight: Invalid value: "one": must be either an int or a percentage: invalid value for IntOrString: invalid type: string is not a percentage`,
			},
		},
		{
			name: "MHC-4: reject negative MachineDeployment maxInFlight and unhealthyLessThanOrEqualTo",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
				WithMachineHealthCheck(clusterv1.MachineDeploymentTopologyHealthCheck{
					Remediation: clusterv1.MachineDeploymentTopologyHealthCheckRemediation{
						MaxInFlight: new(intstr.FromInt32(-1)),
						TriggerIf: clusterv1.MachineDeploymentTopologyHealthCheckRemediationTriggerIf{
							UnhealthyLessThanOrEqualTo: new(intstr.FromString("-10%")),
						},
					},
				}).
				Build())),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].healthCheck.remediation.triggerIf.unhealthyLessThanOrEqualTo: Invalid value: "-10%": must be greater than or equal to 0`,
				`spec.topology.workers.machineDeployments[md-0].healthCheck.remediation.maxInFlight: Invalid value: "-1": must be greater than or equal to 0`,
			},
		},
		{
			name: "MHC-4: accept MachineDeployment maxInFlight and unhealthyLessThanOrEqualTo of 0",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
				WithMachineHealthCheck(clusterv1.MachineDeploymentTopologyHealthCheck{
					Remediation: clusterv1.MachineDeploymentTopologyHealthCheckRemediation{
						MaxInFlight: new(intstr.FromInt32(0)),
						TriggerIf: clusterv1.MachineDeploymentTopologyHealthCheckRemediationTriggerIf{
							UnhealthyLessThanOrEqualTo: new(intstr.FromInt32(0)),
						},
					},
				}).
				Build())),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			name: "MHC-5: reject enabling a MachineDeployment health check if neither the topology nor the MachineDeploymentClass define it",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
				WithMachineHealthCheck(clusterv1.MachineDeploymentTopologyHealthCheck{Enabled: new(true)}).
				Build())),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].healthCheck.enabled: Forbidden: cannot be set to true as healthCheck definition is not available in the Cluster topology or the ClusterClass`,
			},
		},
		{
			name: "MHC-5: accept enabling a MachineDeployment health check if the MachineDeploymentClass defines it",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
				WithMachineHealthCheck(clusterv1.MachineDeploymentTopologyHealthCheck{Enabled: new(true)}).
				Build())),
			objects: []client.Object{newClusterClass("class1", func(cc *clusterv1.ClusterClass) {
				cc.Spec.Workers.MachineDeployments[0].HealthCheck.Checks.NodeStartupTimeoutSeconds = ptr.To[int32](30)
			})},
		},
		{
			name: "MHC-6: warn if control plane and MachineDeployment health checks are disabled but have values",
			cluster: newTopologyCluster("v1.30.0",
				withControlPlaneHealthCheck(clusterv1.ControlPlaneTopologyHealthCheck{
					Enabled: new(false),
					Checks:  clusterv1.ControlPlaneTopologyHealthCheckChecks{NodeStartupTimeoutSeconds: ptr.To[int32](30)},
				}),
				withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
					WithMachineHealthCheck(clusterv1.MachineDeploymentTopologyHealthCheck{
						Enabled: new(false),
						Checks:  clusterv1.MachineDeploymentTopologyHealthCheckChecks{NodeStartupTimeoutSeconds: ptr.To[int32](30)},
					}).
					Build()),
			),
			objects: []client.Object{newClusterClass("class1", withControlPlaneMachineInfrastructure)},
			wantWarnings: []string{
				`spec.topology.controlPlane.healthCheck: checks and remediation are ignored while enabled is false`,
				`spec.topology.workers.machineDeployments[md-0].healthCheck: checks and remediation are ignored while enabled is false`,
			},
		},
		{
			name: "MHC-6: don't warn if control plane and MachineDeployment health checks are disabled without values",
			cluster: newTopologyCluster("v1.30.0",
				withControlPlaneHealthCheck(clusterv1.ControlPlaneTopologyHealthCheck{Enabled: new(false)}),
				withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
					WithMachineHealthCheck(clusterv1.MachineDeploymentTopologyHealthCheck{Enabled: new(false)}).
					Build()),
			),
			objects: []client.Object{newClusterClass("class1")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, runClusterWebhookTest(tt))
	}
}
