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

	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/test/builder"
)

func TestClusterWebhookClusterClass(t *testing.T) {
	tests := []clusterWebhookTest{
		{
			// The version is invalid, but an empty classRef.name stops all other topology rules.
			name: "CLASS-1: reject an empty classRef.name",
			cluster: newTopologyCluster("not-a-version", func(c *clusterv1.Cluster) {
				c.Spec.Topology.ClassRef.Name = ""
			}),
			wantErrs: []string{`spec.topology.classRef.name: Required value: classRef.name cannot be empty`},
		},
		{
			name:    "CLASS-2: accept a Cluster using a reconciled ClusterClass",
			cluster: newTopologyCluster("v1.30.0"),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			// Note: The rules that need the ClusterClass are skipped, e.g. the class of md-0 is not checked.
			name: "CLASS-2: warn on create if the ClusterClass doesn't exist and skip the rules that need it",
			cluster: newTopologyCluster("v1.30.0",
				withControlPlaneHealthCheck(clusterv1.ControlPlaneTopologyHealthCheck{Enabled: new(true)}),
				withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("does-not-exist").
					WithReplicas(3).
					WithMachineHealthCheck(clusterv1.MachineDeploymentTopologyHealthCheck{Enabled: new(true)}).
					Build()),
			),
			wantWarnings: []string{clusterClassNotFoundWarning},
		},
		{
			name: "CLASS-2: warn if the ClusterClass generation is not observed yet, and use it",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(
				builder.MachineDeploymentTopology("md-0").WithClass("does-not-exist").Build(),
			)),
			objects: []client.Object{newClusterClass("class1", func(cc *clusterv1.ClusterClass) {
				cc.Generation = 2
			})},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[0].class: Invalid value: "does-not-exist": MachineDeploymentClass with name "does-not-exist" does not exist in ClusterClass "class1"`,
			},
			wantWarnings: []string{clusterClassNotReconciledWarning},
		},
		{
			name:    "CLASS-2: warn if the ClusterClass variables are not reconciled",
			cluster: newTopologyCluster("v1.30.0"),
			objects: []client.Object{newClusterClass("class1", func(cc *clusterv1.ClusterClass) {
				cc.Status.Conditions = nil
			})},
			wantWarnings: []string{clusterClassNotReconciledWarning},
		},
		{
			// The version is invalid, but the topology is not validated if the ClusterClass can't be read.
			name:             "CLASS-2: reject if the ClusterClass can't be read",
			cluster:          newTopologyCluster("not-a-version"),
			objects:          []client.Object{newClusterClass("class1")},
			interceptorFuncs: failGet("class1"),
			wantErrs:         []string{`spec.topology.classRef: Internal error: connection error`},
		},
		{
			name:             "CLASS-2: reject an update if the new ClusterClass can't be read, without a warning",
			oldCluster:       newTopologyCluster("v1.30.0"),
			cluster:          newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects:          []client.Object{newClusterClass("class1"), newClusterClass("class2")},
			interceptorFuncs: failGet("class2"),
			wantErrs: []string{
				`spec.topology.classRef: Internal error: connection error`,
			},
		},
		{
			name: "CLASS-3: reject MachineDeployment topologies with a class not in the ClusterClass, or with duplicate names",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(
				builder.MachineDeploymentTopology("md-0").WithClass("does-not-exist").Build(),
				builder.MachineDeploymentTopology("md-0").WithClass("md-class").Build(),
			)),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[0].class: Invalid value: "does-not-exist": MachineDeploymentClass with name "does-not-exist" does not exist in ClusterClass "class1"`,
				`spec.topology.workers.machineDeployments[1].name: Invalid value: "md-0": name must be unique. MachineDeployment with name "md-0" is defined more than once`,
			},
		},
		{
			name: "CLASS-4: reject MachinePool topologies with a class not in the ClusterClass, or with duplicate names",
			cluster: newTopologyCluster("v1.30.0", withMachinePools(
				builder.MachinePoolTopology("mp-0").WithClass("does-not-exist").Build(),
				builder.MachinePoolTopology("mp-0").WithClass("mp-class").Build(),
			)),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machinePools[0].class: Invalid value: "does-not-exist": MachinePoolClass with name "does-not-exist" does not exist in ClusterClass "class1"`,
				`spec.topology.workers.machinePools[1].name: Invalid value: "mp-0": name must be unique. MachinePool with name "mp-0" is defined more than once`,
			},
		},
		{
			name: "CLASS-3, CLASS-4: accept MachineDeployment and MachinePool topologies with unique names",
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", ""), machineDeploymentTopology("md-1", "")),
				withMachinePools(machinePoolTopology("mp-0", ""), machinePoolTopology("mp-1", "")),
			),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			name:       "CLASS-3, CLASS-4: accept a MachineDeployment and a MachinePool topology with the same name",
			oldCluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("workers", "")), withMachinePools(machinePoolTopology("workers", ""))),
			cluster:    newTopologyCluster("v1.30.1", withMachineDeployments(machineDeploymentTopology("workers", "")), withMachinePools(machinePoolTopology("workers", ""))),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
		},
		{
			name:         "CLASS-5: reject an update if the ClusterClass doesn't exist",
			oldCluster:   newTopologyCluster("v1.30.0"),
			cluster:      newTopologyCluster("v1.30.0"),
			wantErrs:     []string{`spec.topology.classRef: Internal error: ClusterClass ns/class1 not found`},
			wantWarnings: []string{clusterClassNotFoundWarning},
		},
		{
			// Note: the version change rules are skipped, so that the error is reported once.
			name:         "CLASS-5: reject an upgrade if the ClusterClass doesn't exist, without version errors",
			oldCluster:   newTopologyCluster("v1.30.0"),
			cluster:      newTopologyCluster("v1.31.0"),
			objects:      []client.Object{newControlPlane("v1.30.0", "v1.29.0")},
			wantErrs:     []string{`spec.topology.classRef: Internal error: ClusterClass ns/class1 not found`},
			wantWarnings: []string{clusterClassNotFoundWarning},
		},
		{
			name:       "CLASS-6: reject setting classRef on an existing Cluster",
			oldCluster: newCluster("cluster1", withControlPlaneRef),
			cluster:    newTopologyCluster("v1.30.0"),
			objects:    []client.Object{newClusterClass("class1")},
			wantErrs:   []string{`spec.topology.classRef: Forbidden: classRef cannot be set on an existing Cluster`},
		},
		{
			name:       "CLASS-6: accept setting classRef on an existing Cluster with the unsafe-update-class-name annotation",
			oldCluster: newCluster("cluster1", withControlPlaneRef),
			cluster: newTopologyCluster("v1.30.0", withAnnotations(map[string]string{
				clusterv1.ClusterTopologyUnsafeUpdateClassNameAnnotation: "",
			})),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			name:       "CLASS-7: accept changing classRef to a compatible ClusterClass",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects:    []client.Object{newClusterClass("class1"), newClusterClass("class2")},
		},
		{
			name:       "CLASS-7: reject changing classRef to an incompatible ClusterClass",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", withInfrastructureClusterTemplateKind("OtherInfrastructureClusterTemplate")),
			},
			wantErrs: []string{
				`spec.infrastructure: Forbidden: kind cannot be changed from "GenericInfrastructureClusterTemplate" to "OtherInfrastructureClusterTemplate" to prevent incompatible changes in the Clusters`,
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: accept changing classRef to a ClusterClass with another name and version of the InfrastructureCluster template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Infrastructure.TemplateRef.Name = "other-template"
					cc.Spec.Infrastructure.TemplateRef.APIVersion = builder.InfrastructureGroupVersion.Group + "/v1alpha1"
				}),
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: reject changing classRef to a ClusterClass with another API group of the InfrastructureCluster template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Infrastructure.TemplateRef.APIVersion = "other.example.com/v1beta2"
				}),
			},
			wantErrs: []string{
				`spec.infrastructure: Forbidden: group of apiVersion cannot be changed from "infrastructure.cluster.x-k8s.io" to "other.example.com" to prevent incompatible changes in the Clusters`,
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: accept changing classRef to a ClusterClass with another name and version of the control plane template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.ControlPlane.TemplateRef.Name = "other-template"
					cc.Spec.ControlPlane.TemplateRef.APIVersion = builder.ControlPlaneGroupVersion.Group + "/v1alpha1"
				}),
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: reject changing classRef to a ClusterClass with another API group of the control plane template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.ControlPlane.TemplateRef.APIVersion = "other.example.com/v1beta2"
				}),
			},
			wantErrs: []string{
				`spec.controlPlane: Forbidden: group of apiVersion cannot be changed from "controlplane.cluster.x-k8s.io" to "other.example.com" to prevent incompatible changes in the Clusters`,
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: reject changing classRef to a ClusterClass with another Kind of the control plane template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.ControlPlane.TemplateRef.Kind = "OtherControlPlaneTemplate"
				}),
			},
			wantErrs: []string{
				`spec.controlPlane: Forbidden: kind cannot be changed from "GenericControlPlaneTemplate" to "OtherControlPlaneTemplate" to prevent incompatible changes in the Clusters`,
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: accept changing classRef to a ClusterClass with another name and version of the control plane machineInfrastructure template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1", withControlPlaneMachineInfrastructure),
				newClusterClass("class2", withControlPlaneMachineInfrastructure, func(cc *clusterv1.ClusterClass) {
					cc.Spec.ControlPlane.MachineInfrastructure.TemplateRef.Name = "other-template"
					cc.Spec.ControlPlane.MachineInfrastructure.TemplateRef.APIVersion = builder.InfrastructureGroupVersion.Group + "/v1alpha1"
				}),
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: reject changing classRef to a ClusterClass with another Kind of the control plane machineInfrastructure template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1", withControlPlaneMachineInfrastructure),
				newClusterClass("class2", withControlPlaneMachineInfrastructure, func(cc *clusterv1.ClusterClass) {
					cc.Spec.ControlPlane.MachineInfrastructure.TemplateRef.Kind = "OtherInfrastructureMachineTemplate"
				}),
			},
			wantErrs: []string{
				`spec.controlPlane.machineInfrastructure: Forbidden: kind cannot be changed from "GenericInfrastructureMachineTemplate" to "OtherInfrastructureMachineTemplate" to prevent incompatible changes in the Clusters`,
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: reject changing classRef to a ClusterClass with another API group of the control plane machineInfrastructure template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1", withControlPlaneMachineInfrastructure),
				newClusterClass("class2", withControlPlaneMachineInfrastructure, func(cc *clusterv1.ClusterClass) {
					cc.Spec.ControlPlane.MachineInfrastructure.TemplateRef.APIVersion = "other.example.com/v1beta2"
				}),
			},
			wantErrs: []string{
				`spec.controlPlane.machineInfrastructure: Forbidden: group of apiVersion cannot be changed from "infrastructure.cluster.x-k8s.io" to "other.example.com" to prevent incompatible changes in the Clusters`,
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: accept changing classRef to a ClusterClass with another name of the MachineDeploymentClass and MachinePoolClass infrastructure templates",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Workers.MachineDeployments[0].Infrastructure.TemplateRef.Name = "other-template"
					cc.Spec.Workers.MachinePools[0].Infrastructure.TemplateRef.Name = "other-template"
				}),
			},
		},
		{
			// Bootstrap templates are not checked for compatibility.
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: accept changing classRef to a ClusterClass with another Kind of the MachineDeploymentClass and MachinePoolClass bootstrap templates",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Workers.MachineDeployments[0].Bootstrap.TemplateRef.Kind = "OtherBootstrapTemplate"
					cc.Spec.Workers.MachinePools[0].Bootstrap.TemplateRef.Kind = "OtherBootstrapTemplate"
				}),
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: accept changing classRef to a ClusterClass without the MachineDeploymentClass and MachinePoolClass",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Workers = clusterv1.WorkersClass{}
				}),
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: accept changing classRef to a ClusterClass with an additional MachineDeploymentClass and MachinePoolClass",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Workers = clusterv1.WorkersClass{}
				}),
				newClusterClass("class2"),
			},
		},
		{
			name: "CLASS-7: reject changing classRef to a ClusterClass with an incompatible MachineDeploymentClass",
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Workers.MachineDeployments[0].Infrastructure.TemplateRef.Kind = "OtherInfrastructureMachineTemplate"
				}),
			},
			wantErrs: []string{
				`spec.workers.machineDeployments[0].infrastructure: Forbidden: kind cannot be changed from "GenericInfrastructureMachineTemplate" to "OtherInfrastructureMachineTemplate" to prevent incompatible changes in the Clusters`,
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: reject changing classRef to a ClusterClass with another API group of the MachineDeploymentClass infrastructure template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Workers.MachineDeployments[0].Infrastructure.TemplateRef.APIVersion = "other.example.com/v1beta2"
				}),
			},
			wantErrs: []string{
				`spec.workers.machineDeployments[0].infrastructure: Forbidden: group of apiVersion cannot be changed from "infrastructure.cluster.x-k8s.io" to "other.example.com" to prevent incompatible changes in the Clusters`,
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: reject changing classRef to a ClusterClass with another Kind of the MachinePoolClass infrastructure template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Workers.MachinePools[0].Infrastructure.TemplateRef.Kind = "OtherInfrastructureMachinePoolTemplate"
				}),
			},
			wantErrs: []string{
				`spec.workers.machinePools[0].infrastructure: Forbidden: kind cannot be changed from "GenericInfrastructureMachinePoolTemplate" to "OtherInfrastructureMachinePoolTemplate" to prevent incompatible changes in the Clusters`,
			},
		},
		{
			// Note: Ported from the old tests; it can be dropped once check.ClusterClassesAreCompatible is tested for it in internal/topology/check.
			name:       "CLASS-7: reject changing classRef to a ClusterClass with another API group of the MachinePoolClass infrastructure template",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1"),
				newClusterClass("class2", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Workers.MachinePools[0].Infrastructure.TemplateRef.APIVersion = "other.example.com/v1beta2"
				}),
			},
			wantErrs: []string{
				`spec.workers.machinePools[0].infrastructure: Forbidden: group of apiVersion cannot be changed from "infrastructure.cluster.x-k8s.io" to "other.example.com" to prevent incompatible changes in the Clusters`,
			},
		},
		{
			// The old ClusterClass doesn't need to be reconciled, so that a Cluster can be rebased away from a broken ClusterClass.
			name:       "CLASS-7: accept changing classRef away from a ClusterClass that is not reconciled",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects: []client.Object{
				newClusterClass("class1", func(cc *clusterv1.ClusterClass) { cc.Generation = 2 }),
				newClusterClass("class2"),
			},
		},
		{
			name:       "CLASS-7: reject changing classRef if the old ClusterClass doesn't exist",
			oldCluster: newTopologyCluster("v1.30.0", withClassRef("old-class")),
			cluster:    newTopologyCluster("v1.30.0"),
			objects:    []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.classRef: Forbidden: valid ClusterClass with name "ns/old-class" could not be retrieved, change from class "ns/old-class" to class "ns/class1" cannot be validated. Error: clusterclasses.cluster.x-k8s.io "old-class" not found`,
			},
		},
		{
			name:             "CLASS-7: reject changing classRef if the old ClusterClass can't be read",
			oldCluster:       newTopologyCluster("v1.30.0", withClassRef("old-class")),
			cluster:          newTopologyCluster("v1.30.0"),
			objects:          []client.Object{newClusterClass("class1"), newClusterClass("old-class")},
			interceptorFuncs: failGet("old-class"),
			wantErrs: []string{
				`spec.topology.classRef: Forbidden: valid ClusterClass with name "ns/old-class" could not be retrieved, change from class "ns/old-class" to class "ns/class1" cannot be validated. Error: connection error`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, runClusterWebhookTest(tt))
	}
}
