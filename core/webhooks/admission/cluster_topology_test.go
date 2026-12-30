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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/pkg/features"
	"sigs.k8s.io/cluster-api/util/test/builder"
)

func TestClusterWebhookTopology(t *testing.T) {
	tests := []clusterWebhookTest{
		{
			// The ClusterClass doesn't exist, but the ClusterTopology feature gate stops all topology rules.
			name:         "TOPO-1: reject a topology if the ClusterTopology feature gate is disabled",
			featureGates: map[featuregate.Feature]bool{features.ClusterTopology: false},
			cluster:      newTopologyCluster("v1.30.0"),
			wantErrs:     []string{`spec.topology: Forbidden: can only be set if the ClusterTopology feature gate is enabled`},
		},
		{
			name:         "TOPO-2: reject MachinePools if the MachinePool feature gate is disabled",
			featureGates: map[featuregate.Feature]bool{features.MachinePool: false},
			cluster:      newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", ""))),
			objects:      []client.Object{newClusterClass("class1")},
			wantErrs:     []string{`spec.topology.workers.machinePools: Forbidden: can only be set if the MachinePool feature gate is enabled`},
		},
		{
			name: "TOPO-3: reject invalid control plane, MachineDeployment and MachinePool metadata",
			cluster: newTopologyCluster("v1.30.0",
				func(c *clusterv1.Cluster) {
					c.Spec.Topology.ControlPlane.Metadata.Labels = map[string]string{"/invalid-key": "foo"}
				},
				withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
					WithAnnotations(map[string]string{"/invalid-key": "foo"}).
					Build()),
				withMachinePools(machinePoolTopology("mp-0", "")),
				func(c *clusterv1.Cluster) {
					c.Spec.Topology.Workers.MachinePools[0].Metadata.Labels = map[string]string{"foo": "$invalid-value"}
				},
			),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.controlPlane.metadata.labels: Invalid value: "/invalid-key": prefix part must be non-empty`,
				`spec.topology.workers.machineDeployments[md-0].metadata.annotations: Invalid value: "/invalid-key": prefix part must be non-empty`,
				`spec.topology.workers.machinePools[mp-0].metadata.labels: Invalid value: "$invalid-value": a valid label must be an empty string or consist of alphanumeric characters, '-', '_' or '.', and must start and end with an alphanumeric character (e.g. 'MyValue',  or 'my_value',  or '12345', regex used for validation is '(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?')`,
			},
		},
		{
			name: "TOPO-4: reject invalid MachineDeployment rollout values",
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "")),
				func(c *clusterv1.Cluster) {
					c.Spec.Topology.Workers.MachineDeployments[0].Rollout.Strategy.RollingUpdate.MaxSurge = new(intstr.FromString("one"))
				},
			),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].rollout.strategy.rollingUpdate.maxSurge: Invalid value: "one": must be either an int or a percentage: invalid value for IntOrString: invalid type: string is not a percentage`,
			},
		},
		{
			name: "TOPO-4: reject a MachineDeployment rollout with both maxUnavailable and maxSurge 0",
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "")),
				func(c *clusterv1.Cluster) {
					c.Spec.Topology.Workers.MachineDeployments[0].Rollout.Strategy.RollingUpdate.MaxUnavailable = new(intstr.FromInt32(0))
					c.Spec.Topology.Workers.MachineDeployments[0].Rollout.Strategy.RollingUpdate.MaxSurge = new(intstr.FromInt32(0))
				},
			),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].rollout.strategy.rollingUpdate: Invalid value: "0": maxUnavailable and maxSurge cannot both be 0`,
			},
		},
		{
			name: "TOPO-4: reject negative MachineDeployment rollout values",
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "")),
				func(c *clusterv1.Cluster) {
					c.Spec.Topology.Workers.MachineDeployments[0].Rollout.Strategy.RollingUpdate.MaxUnavailable = new(intstr.FromInt32(-1))
					c.Spec.Topology.Workers.MachineDeployments[0].Rollout.Strategy.RollingUpdate.MaxSurge = new(intstr.FromString("-10%"))
				},
			),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].rollout.strategy.rollingUpdate.maxUnavailable: Invalid value: "-1": must be greater than or equal to 0`,
				`spec.topology.workers.machineDeployments[md-0].rollout.strategy.rollingUpdate.maxSurge: Invalid value: "-10%": must be greater than or equal to 0`,
			},
		},
		{
			name: "TOPO-4: accept a MachineDeployment rollout with maxUnavailable 0 and maxSurge 1",
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "")),
				func(c *clusterv1.Cluster) {
					c.Spec.Topology.Workers.MachineDeployments[0].Rollout.Strategy.RollingUpdate.MaxUnavailable = new(intstr.FromInt32(0))
					c.Spec.Topology.Workers.MachineDeployments[0].Rollout.Strategy.RollingUpdate.MaxSurge = new(intstr.FromInt32(1))
				},
			),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			name: "TOPO-5: reject a reserved control plane taint and the control plane taint on a MachineDeployment",
			cluster: newTopologyCluster("v1.30.0",
				func(c *clusterv1.Cluster) {
					c.Spec.Topology.ControlPlane.Taints = []clusterv1.MachineTaint{{Key: "node.kubernetes.io/foo", Effect: corev1.TaintEffectNoSchedule}}
				},
				withMachineDeployments(machineDeploymentTopology("md-0", "")),
				func(c *clusterv1.Cluster) {
					c.Spec.Topology.Workers.MachineDeployments[0].Taints = []clusterv1.MachineTaint{{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}}
				},
			),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.controlPlane.taints[0].key: Invalid value: "node.kubernetes.io/foo": taint key must not have the prefix node.kubernetes.io/, except for node.kubernetes.io/out-of-service`,
				`spec.topology.workers.machineDeployments[md-0].taints[0].key: Invalid value: "node-role.kubernetes.io/control-plane": taint is not allowed for worker Machines`,
			},
		},
		{
			name:         "TOPO-5: reject taints if the MachineTaintPropagation feature gate is disabled",
			featureGates: map[featuregate.Feature]bool{features.MachineTaintPropagation: false},
			cluster: newTopologyCluster("v1.30.0", func(c *clusterv1.Cluster) {
				c.Spec.Topology.ControlPlane.Taints = []clusterv1.MachineTaint{{Key: "example.com/foo", Effect: corev1.TaintEffectNoSchedule}}
			}),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.controlPlane.taints: Forbidden: can only be set if the MachineTaintPropagation feature gate is enabled`,
			},
		},
		{
			name: "TOPO-6: reject MachinePool taints",
			cluster: newTopologyCluster("v1.30.0",
				withMachinePools(machinePoolTopology("mp-0", "")),
				func(c *clusterv1.Cluster) {
					c.Spec.Topology.Workers.MachinePools[0].Taints = []clusterv1.MachineTaint{{Key: "example.com/foo", Effect: corev1.TaintEffectNoSchedule}}
				},
			),
			objects:  []client.Object{newClusterClass("class1")},
			wantErrs: []string{`spec.topology.workers.machinePools[mp-0].taints: Forbidden: taints feature for MachinePools is not yet implemented`},
		},
		{
			name: "TOPO-7: reject a MachineDeployment machineNaming template without the random variable",
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "")),
				withMachineNamingTemplate("{{ .cluster.name }}"),
			),
			objects:  []client.Object{newClusterClass("class1")},
			wantErrs: []string{`spec.topology.workers.machineDeployments[md-0].machineNaming.template: Invalid value: "{{ .cluster.name }}": invalid template, {{ .random }} is missing`},
		},
		{
			name: "TOPO-7: reject a MachineDeployment machineNaming template that generates an invalid DNS name",
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "")),
				withMachineNamingTemplate("Invalid-{{ .random }}"),
			),
			objects:  []client.Object{newClusterClass("class1")},
			wantErrs: []string{`spec.topology.workers.machineDeployments[md-0].machineNaming.template: Invalid value: "Invalid-{{ .random }}": invalid template, generated names would not be valid Kubernetes object names: a lowercase RFC 1123 subdomain must consist of lower case alphanumeric characters, '-' or '.', and must start and end with an alphanumeric character (e.g. 'example.com', regex used for validation is '[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*')`},
		},
		{
			name: "TOPO-7: reject a malformed MachineDeployment machineNaming template",
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "")),
				withMachineNamingTemplate("{{ .cluster.name"),
			),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].machineNaming.template: Invalid value: "{{ .cluster.name": invalid template, {{ .random }} is missing`,
				`spec.topology.workers.machineDeployments[md-0].machineNaming.template: Invalid value: "{{ .cluster.name": invalid template: parsing template "{{ .cluster.name": template: template name generator:1: unclosed action`,
			},
		},
		{
			name: "TOPO-7: accept a MachineDeployment machineNaming template with the random variable",
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "")),
				withMachineNamingTemplate("{{ .cluster.name }}-{{ .random }}"),
			),
			objects: []client.Object{newClusterClass("class1")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, runClusterWebhookTest(tt))
	}
}

func withMachineNamingTemplate(template string) func(*clusterv1.Cluster) {
	return func(c *clusterv1.Cluster) {
		c.Spec.Topology.Workers.MachineDeployments[0].MachineNaming = clusterv1.MachineNamingSpec{Template: template}
	}
}
