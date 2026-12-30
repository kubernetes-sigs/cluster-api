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

func TestClusterWebhookAutoscaler(t *testing.T) {
	tests := []clusterWebhookTest{
		{
			name: "AUTOSCALER-1: accept autoscaler annotations without replicas",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
				WithAnnotations(map[string]string{clusterv1.AutoscalerMinSizeAnnotation: "1"}).
				Build())),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			name: "AUTOSCALER-1: reject replicas together with autoscaler annotations",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
				WithReplicas(3).
				WithAnnotations(map[string]string{clusterv1.AutoscalerMinSizeAnnotation: "1"}).
				Build())),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].replicas: Invalid value: 3: cannot be set for cluster "cluster1" in namespace "ns" if the same MachineDeploymentTopology has autoscaler annotations`,
			},
		},
		{
			name: "AUTOSCALER-1: reject replicas only once if both autoscaler annotations are set",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
				WithReplicas(3).
				WithAnnotations(map[string]string{clusterv1.AutoscalerMinSizeAnnotation: "1", clusterv1.AutoscalerMaxSizeAnnotation: "5"}).
				Build())),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].replicas: Invalid value: 3: cannot be set for cluster "cluster1" in namespace "ns" if the same MachineDeploymentTopology has autoscaler annotations`,
			},
		},
		{
			name: "AUTOSCALER-2: reject replicas if the MachineDeploymentClass has autoscaler annotations",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
				WithReplicas(3).
				Build())),
			objects: []client.Object{newClusterClass("class1", func(cc *clusterv1.ClusterClass) {
				cc.Spec.Workers.MachineDeployments[0].Metadata.Annotations = map[string]string{clusterv1.AutoscalerMaxSizeAnnotation: "5"}
			})},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].replicas: Invalid value: 3: cannot be set for cluster "cluster1" in namespace "ns" if the source class "md-class" of this MachineDeploymentTopology has autoscaler annotations`,
			},
		},
		{
			name: "AUTOSCALER-2: accept replicas if only another MachineDeploymentClass has autoscaler annotations",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").
				WithReplicas(3).
				Build())),
			objects: []client.Object{newClusterClass("class1", func(cc *clusterv1.ClusterClass) {
				other := *cc.Spec.Workers.MachineDeployments[0].DeepCopy()
				other.Class = "md-class-autoscaled"
				other.Metadata.Annotations = map[string]string{clusterv1.AutoscalerMaxSizeAnnotation: "5"}
				cc.Spec.Workers.MachineDeployments = append(cc.Spec.Workers.MachineDeployments, other)
			})},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, runClusterWebhookTest(tt))
	}
}
