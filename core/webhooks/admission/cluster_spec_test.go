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
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestClusterWebhookSpec(t *testing.T) {
	tests := []clusterWebhookTest{
		{
			name:    "SPEC-1: accept a name with -, _ and . characters",
			cluster: newCluster("this-name_contains.non-alphanumerics", withControlPlaneRef),
		},
		{
			name:    "SPEC-1: reject a name longer than 63 characters",
			cluster: newCluster(strings.Repeat("a", 64), withControlPlaneRef),
			wantErrs: []string{
				`metadata.name: Invalid value: "` + strings.Repeat("a", 64) + `": must be a valid label value must be no more than 63 bytes`,
			},
		},
		{
			name:    "SPEC-1: reject a name that is not a valid label value",
			cluster: newCluster("-starts-with-a-dash", withControlPlaneRef),
			wantErrs: []string{
				`metadata.name: Invalid value: "-starts-with-a-dash": must be a valid label value a valid label must be an empty string or consist of alphanumeric characters, '-', '_' or '.', and must start and end with an alphanumeric character (e.g. 'MyValue',  or 'my_value',  or '12345', regex used for validation is '(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?')`,
			},
		},
		{
			name:     "SPEC-2: reject a Cluster without controlPlaneRef, infrastructureRef and topology",
			cluster:  newCluster("cluster1"),
			wantErrs: []string{`spec: Required value: one of spec.controlPlaneRef, spec.infrastructureRef or spec.topology must be set`},
		},
		{
			name:    "SPEC-2: accept a Cluster with only infrastructureRef",
			cluster: newCluster("cluster1", withInfrastructureRef),
		},
		{
			name:    "SPEC-2: accept a Cluster with only controlPlaneRef",
			cluster: newCluster("cluster1", withControlPlaneRef),
		},
		{
			name:    "SPEC-2: accept a Cluster with only topology",
			cluster: newTopologyCluster("v1.30.0"),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			name:       "SPEC-3: reject removing infrastructureRef",
			oldCluster: newCluster("cluster1", withControlPlaneRef, withInfrastructureRef),
			cluster:    newCluster("cluster1", withControlPlaneRef),
			wantErrs:   []string{`spec.infrastructureRef: Forbidden: cannot be removed`},
		},
		{
			name:       "SPEC-4: reject removing controlPlaneRef",
			oldCluster: newCluster("cluster1", withControlPlaneRef, withInfrastructureRef),
			cluster:    newCluster("cluster1", withInfrastructureRef),
			wantErrs:   []string{`spec.controlPlaneRef: Forbidden: cannot be removed`},
		},
		{
			name:       "SPEC-3, SPEC-4: accept adding infrastructureRef and controlPlaneRef",
			oldCluster: newTopologyCluster("v1.30.0"),
			objects:    []client.Object{newClusterClass("class1")},
			cluster:    newTopologyCluster("v1.30.0", withControlPlaneRef, withInfrastructureRef),
		},
		{
			name: "SPEC-5: accept valid IPv4, IPv6 and dual-stack CIDR blocks",
			cluster: newCluster("cluster1", withControlPlaneRef, withClusterNetwork(
				[]string{"10.10.10.10/24", "2004::1234:abcd:ffff:c0a8:101/64"},
				[]string{"11.11.11.11/24"},
			)),
		},
		{
			name: "SPEC-5: reject invalid pod and service CIDR blocks",
			cluster: newCluster("cluster1", withControlPlaneRef, withClusterNetwork(
				[]string{"10.10.10.10/24", "10.10.10.10"},
				[]string{"11.11.11.11"},
			)),
			wantErrs: []string{
				`spec.clusterNetwork.pods.cidrBlocks[1]: Invalid value: "10.10.10.10": invalid CIDR address: 10.10.10.10`,
				`spec.clusterNetwork.services.cidrBlocks[0]: Invalid value: "11.11.11.11": invalid CIDR address: 11.11.11.11`,
			},
		},
		{
			name:       "SPEC-6: reject removing the topology",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newCluster("cluster1", withControlPlaneRef),
			wantErrs:   []string{`spec.topology: Forbidden: cannot be removed`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, runClusterWebhookTest(tt))
	}
}
