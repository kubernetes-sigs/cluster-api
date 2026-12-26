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

package preflight

import (
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/util/sets"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

func Test_shouldRun(t *testing.T) {
	tests := []struct {
		name                   string
		preflightChecks        sets.Set[clusterv1.MachineSetPreflightCheck]
		skippedPreflightChecks sets.Set[clusterv1.MachineSetPreflightCheck]
		preflightCheck         clusterv1.MachineSetPreflightCheck
		expected               bool
	}{
		{
			name: "Should run all",
			preflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(
				clusterv1.MachineSetPreflightCheckAll,
			),
			skippedPreflightChecks: nil,
			preflightCheck:         clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			expected:               true,
		},
		{
			name: "Should run ControlPlaneIsStable",
			preflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(
				clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			),
			skippedPreflightChecks: nil,
			preflightCheck:         clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			expected:               true,
		},
		{
			name: "Should skip all",
			preflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(
				clusterv1.MachineSetPreflightCheckAll,
			),
			skippedPreflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(
				clusterv1.MachineSetPreflightCheckAll,
			),
			preflightCheck: clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			expected:       false,
		},
		{
			name: "Should skip all",
			preflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(
				clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			),
			skippedPreflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(
				clusterv1.MachineSetPreflightCheckAll,
			),
			preflightCheck: clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			expected:       false,
		},
		{
			name: "Should skip ControlPlaneIsStable",
			preflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(
				clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			),
			skippedPreflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(
				clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			),
			preflightCheck: clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			expected:       false,
		},
		{
			name: "Should skip ControlPlaneIsStable",
			preflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(
				clusterv1.MachineSetPreflightCheckAll,
			),
			skippedPreflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(
				clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			),
			preflightCheck: clusterv1.MachineSetPreflightCheckControlPlaneIsStable,
			expected:       false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			actual := shouldRun(tt.preflightChecks, tt.skippedPreflightChecks, tt.preflightCheck)
			g.Expect(actual).To(Equal(tt.expected))
		})
	}
}
