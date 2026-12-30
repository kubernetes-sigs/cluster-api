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
	"errors"
	"testing"

	"github.com/blang/semver/v4"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/test/builder"
)

func Test_workerVersionSkewSupported(t *testing.T) {
	tests := []struct {
		name         string
		controlPlane string
		worker       string
		want         bool
	}{
		{name: "same version", controlPlane: "v1.32.0", worker: "v1.32.0", want: true},
		{name: "worker one minor older", controlPlane: "v1.32.0", worker: "v1.31.5", want: true},
		{name: "worker three minors older", controlPlane: "v1.32.0", worker: "v1.29.0", want: true},
		{name: "worker four minors older", controlPlane: "v1.32.0", worker: "v1.28.0", want: false},
		{name: "worker newer minor", controlPlane: "v1.32.0", worker: "v1.33.0", want: false},
		// Note: A worker newer than the control plane (also by patch version) is rejected by the version comparison
		// done together with this func (VER-5, VER-16): this func checks only the skew policy.
		{name: "worker newer patch is allowed", controlPlane: "v1.32.0", worker: "v1.32.1", want: true},
		{name: "worker newer major", controlPlane: "v1.32.0", worker: "v2.0.0", want: false},
		{name: "worker older major", controlPlane: "v2.0.0", worker: "v1.32.0", want: false},
		// Control plane minor lower than the tolerated skew must not underflow.
		{name: "low control plane minor", controlPlane: "v1.2.0", worker: "v1.1.0", want: true},
		{name: "low control plane minor, worker at zero", controlPlane: "v1.2.0", worker: "v1.0.0", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			g.Expect(workerVersionSkewSupported(semver.MustParse(tt.controlPlane[1:]), semver.MustParse(tt.worker[1:]))).To(Equal(tt.want))
		})
	}
}

func TestClusterWebhookTopologyVersion(t *testing.T) {
	tests := []clusterWebhookTest{
		{
			name:     "VER-1: reject a version without the v prefix",
			cluster:  newTopologyCluster("1.30.0"),
			objects:  []client.Object{newClusterClass("class1")},
			wantErrs: []string{`spec.topology.version: Invalid value: "1.30.0": must start with v`},
		},
		{
			name:     "VER-1: reject a version that is not a strict semantic version",
			cluster:  newTopologyCluster("v1.30"),
			objects:  []client.Object{newClusterClass("class1")},
			wantErrs: []string{`spec.topology.version: Invalid value: "v1.30": version must be a valid semantic version`},
		},
		{
			name:       "VER-1: reject an update to a version that is not a strict semantic version",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.30": version must be a valid semantic version`,
			},
		},
		{
			name:    "VER-2: accept a version defined in the ClusterClass",
			cluster: newTopologyCluster("v1.30.0"),
			objects: []client.Object{newClusterClass("class1", withKubernetesVersions("v1.29.0", "v1.30.0"))},
		},
		{
			name:         "VER-2: reject topology, MachineDeployment and MachinePool versions not defined in the ClusterClass",
			featureGates: withWorkerVersionPinning,
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0")),
				withMachinePools(machinePoolTopology("mp-0", "v1.29.0")),
			),
			objects: []client.Object{newClusterClass("class1", withKubernetesVersions("v1.31.0"))},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.30.0": version must match one of the versions defined in the ClusterClass`,
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.29.0": version must match one of the versions defined in the ClusterClass`,
				`spec.topology.workers.machinePools[mp-0].version: Invalid value: "v1.29.0": version must match one of the versions defined in the ClusterClass`,
			},
		},
		{
			name:       "VER-2: accept changing classRef to a ClusterClass that defines the version",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects:    []client.Object{newClusterClass("class1"), newClusterClass("class2", withKubernetesVersions("v1.30.0", "v1.31.0"))},
		},
		{
			name:       "VER-2: reject changing classRef to a ClusterClass that doesn't define the version",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0", withClassRef("class2")),
			objects:    []client.Object{newClusterClass("class1"), newClusterClass("class2", withKubernetesVersions("v1.31.0", "v1.32.0"))},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.30.0": version must match one of the versions defined in the ClusterClass`,
			},
		},
		{
			// Note: VER-2 validates every MachineDeployment/MachinePool version, also if it doesn't change, to ensure
			// consistency with the ClusterClass.
			name:         "VER-2: reject changing classRef to a ClusterClass that doesn't define an unchanged MachineDeployment version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.30.0", withClassRef("class2"), withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			objects:      []client.Object{newClusterClass("class1"), newClusterClass("class2", withKubernetesVersions("v1.30.0")), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.29.0": version must match one of the versions defined in the ClusterClass`,
			},
		},
		{
			name:       "VER-2: reject an upgrade to a version not defined in the ClusterClass",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.2"),
			objects: []client.Object{
				newClusterClass("class1", withKubernetesVersions("v1.30.0", "v1.30.1", "v1.31.0")),
				newControlPlane("v1.30.0", "v1.30.0"),
			},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.30.2": version must match one of the versions defined in the ClusterClass`,
			},
		},
		{
			// Note: VER-2 is the first of the rules on Cluster.spec.topology.version that are checked in order, so the
			// decrease (VER-10) is not reported.
			name:       "VER-2: reject a downgrade to a version not defined in the ClusterClass with only the VER-2 error",
			oldCluster: newTopologyCluster("v1.30.1"),
			cluster:    newTopologyCluster("v1.29.9"),
			objects: []client.Object{
				newClusterClass("class1", withKubernetesVersions("v1.30.0", "v1.30.1", "v1.31.0")),
				newControlPlane("v1.30.1", "v1.30.1"),
			},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.29.9": version must match one of the versions defined in the ClusterClass`,
			},
		},
		{
			name: "VER-3: reject MachineDeployment and MachinePool versions if the ClusterTopologyWorkerVersionPinning feature gate is disabled",
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0")),
				withMachinePools(machinePoolTopology("mp-0", "v1.30.0")),
			),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: can only be set if the ClusterTopologyWorkerVersionPinning feature gate is enabled`,
				`spec.topology.workers.machinePools[mp-0].version: Forbidden: can only be set if the ClusterTopologyWorkerVersionPinning feature gate is enabled`,
			},
		},
		{
			// Note: VER-3 validates only the MachineDeployment/MachinePool versions that are set or changed, so that a
			// Cluster with a version can still be updated after the feature gate is disabled.
			name:       "VER-3: accept an unchanged MachineDeployment version if the ClusterTopologyWorkerVersionPinning feature gate is disabled",
			oldCluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster:    newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
		},
		{
			name:       "VER-3: accept an unchanged MachinePool version if the ClusterTopologyWorkerVersionPinning feature gate is disabled",
			oldCluster: newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.29.0"))),
			cluster:    newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.29.0"))),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
		},
		{
			name:         "VER-4: reject a MachineDeployment version without the v prefix",
			featureGates: withWorkerVersionPinning,
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "1.30.0"))),
			objects:      []client.Object{newClusterClass("class1")},
			wantErrs:     []string{`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "1.30.0": must start with v`},
		},
		{
			name:         "VER-4: reject a MachinePool version without the v prefix",
			featureGates: withWorkerVersionPinning,
			cluster:      newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "1.30.0"))),
			objects:      []client.Object{newClusterClass("class1")},
			wantErrs:     []string{`spec.topology.workers.machinePools[mp-0].version: Invalid value: "1.30.0": must start with v`},
		},
		{
			name:         "VER-4: reject a MachinePool version that is not a strict semantic version",
			featureGates: withWorkerVersionPinning,
			cluster:      newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.30"))),
			objects:      []client.Object{newClusterClass("class1")},
			wantErrs:     []string{`spec.topology.workers.machinePools[mp-0].version: Invalid value: "v1.30": version must be a valid semantic version`},
		},
		{
			name:         "VER-4: reject a MachineDeployment version that is not a strict semantic version",
			featureGates: withWorkerVersionPinning,
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30"))),
			objects:      []client.Object{newClusterClass("class1")},
			wantErrs:     []string{`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.30": version must be a valid semantic version`},
		},
		{
			// Note: the version change rules are skipped for a version that is not a semantic version at all.
			name:         "VER-4: reject an update to a MachineDeployment version that is not a semantic version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "foo"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "foo": must start with v`,
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "foo": version must be a valid semantic version`,
			},
		},
		{
			// Note: the version change rules are skipped for a version that is not a semantic version at all.
			name:         "VER-4: reject an update to a MachinePool version that is not a semantic version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "foo"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachinePool("mp-0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machinePools[mp-0].version: Invalid value: "foo": must start with v`,
				`spec.topology.workers.machinePools[mp-0].version: Invalid value: "foo": version must be a valid semantic version`,
			},
		},
		{
			name:         "VER-4: skip the version change rules for a MachineDeployment version that is not a strict semantic version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.29": version must be a valid semantic version`,
			},
		},
		{
			name:         "VER-4: skip the version change rules for a MachinePool version that is not a strict semantic version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.29"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachinePool("mp-0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machinePools[mp-0].version: Invalid value: "v1.29": version must be a valid semantic version`,
			},
		},
		{
			name:         "VER-5: accept MachineDeployment and MachinePool versions up to 3 minor versions older than the topology version",
			featureGates: withWorkerVersionPinning,
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.27.0")),
				withMachinePools(machinePoolTopology("mp-0", "v1.30.0")),
			),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			name:         "VER-5: reject MachineDeployment and MachinePool versions newer than the topology version or outside the version skew policy",
			featureGates: withWorkerVersionPinning,
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.31.0")),
				withMachinePools(machinePoolTopology("mp-0", "v1.26.0")),
			),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.31.0": version cannot be greater than Cluster.spec.topology.version "v1.30.0"`,
				`spec.topology.workers.machinePools[mp-0].version: Invalid value: "v1.26.0": version does not conform to the Kubernetes version skew policy: it cannot be more than 3 minor versions older than Cluster.spec.topology.version "v1.30.0"`,
			},
		},
		{
			name:         "VER-5: reject a MachineDeployment version newer than the topology version by patch version",
			featureGates: withWorkerVersionPinning,
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.9"))),
			objects:      []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.30.9": version cannot be greater than Cluster.spec.topology.version "v1.30.0"`,
			},
		},
		{
			// Pre-releases and build tags are compared too, so that a worker never runs a newer version than the control plane.
			name:         "VER-5: accept MachineDeployment and MachinePool versions older than the topology version by pre-release or build tag",
			featureGates: withWorkerVersionPinning,
			cluster: newTopologyCluster("v1.30.0+build.2",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0-rc.1")),
				withMachinePools(machinePoolTopology("mp-0", "v1.30.0+build.1")),
			),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			name:         "VER-5: reject MachineDeployment and MachinePool versions newer than the topology version by pre-release or build tag",
			featureGates: withWorkerVersionPinning,
			cluster: newTopologyCluster("v1.30.0-rc.1+build.2",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0-rc.2")),
				withMachinePools(machinePoolTopology("mp-0", "v1.30.0-rc.1+build.3")),
			),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.30.0-rc.2": version cannot be greater than Cluster.spec.topology.version "v1.30.0-rc.1+build.2"`,
				`spec.topology.workers.machinePools[mp-0].version: Invalid value: "v1.30.0-rc.1+build.3": version cannot be greater than Cluster.spec.topology.version "v1.30.0-rc.1+build.2"`,
			},
		},
		{
			name:         "VER-5: ignore pre-releases and build tags in the version skew policy",
			featureGates: withWorkerVersionPinning,
			cluster:      newTopologyCluster("v1.30.0-rc.1", withMachineDeployments(machineDeploymentTopology("md-0", "v1.27.0+build.1"))),
			objects:      []client.Object{newClusterClass("class1")},
		},
		{
			// An invalid topology version is reported by VER-1.
			name:         "VER-5: skip the version bounds if the topology version is invalid",
			featureGates: withWorkerVersionPinning,
			cluster:      newTopologyCluster("v1.30", withMachineDeployments(machineDeploymentTopology("md-0", "v1.20.0"))),
			objects:      []client.Object{newClusterClass("class1")},
			wantErrs:     []string{`spec.topology.version: Invalid value: "v1.30": version must be a valid semantic version`},
		},
		{
			name:         "VER-5: reject a MachineDeployment version with another major version",
			featureGates: withWorkerVersionPinning,
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v0.30.0"))),
			objects:      []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v0.30.0": version does not conform to the Kubernetes version skew policy: it cannot be more than 3 minor versions older than Cluster.spec.topology.version "v1.30.0"`,
			},
		},
		{
			name:         "VER-6: reject a MachineDeployment version together with the defer-upgrade and hold-upgrade-sequence annotations",
			featureGates: withWorkerVersionPinning,
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(
				builder.MachineDeploymentTopology("md-0").WithClass("md-class").WithVersion("v1.30.0").WithAnnotations(map[string]string{
					clusterv1.ClusterTopologyDeferUpgradeAnnotation:        "",
					clusterv1.ClusterTopologyHoldUpgradeSequenceAnnotation: "",
				}).Build(),
			)),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].metadata.annotations: Forbidden: the topology.cluster.x-k8s.io/defer-upgrade annotation cannot be set if any MachineDeployment or MachinePool has a version`,
				`spec.topology.workers.machineDeployments[md-0].metadata.annotations: Forbidden: the topology.cluster.x-k8s.io/hold-upgrade-sequence annotation cannot be set if any MachineDeployment or MachinePool has a version`,
			},
		},
		{
			name:         "VER-6: reject adding the defer-upgrade annotation to a MachineDeployment with an unchanged version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(func() clusterv1.MachineDeploymentTopology {
				md := machineDeploymentTopology("md-0", "v1.29.0")
				md.Metadata.Annotations = map[string]string{clusterv1.ClusterTopologyDeferUpgradeAnnotation: ""}
				return md
			}())),
			objects: []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].metadata.annotations: Forbidden: the topology.cluster.x-k8s.io/defer-upgrade annotation cannot be set if any MachineDeployment or MachinePool has a version`,
			},
		},
		{
			name:         "VER-6: reject the annotations on MachineDeployments/MachinePools without a version if another one has a version",
			featureGates: withWorkerVersionPinning,
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(builder.MachineDeploymentTopology("md-0").WithClass("md-class").WithAnnotations(map[string]string{
					clusterv1.ClusterTopologyDeferUpgradeAnnotation: "",
				}).Build()),
				withMachinePools(machinePoolTopology("mp-0", "v1.30.0")),
			),
			objects:  []client.Object{newClusterClass("class1")},
			wantErrs: []string{`spec.topology.workers.machineDeployments[md-0].metadata.annotations: Forbidden: the topology.cluster.x-k8s.io/defer-upgrade annotation cannot be set if any MachineDeployment or MachinePool has a version`},
		},
		{
			name: "VER-6: accept the annotations if no MachineDeployment/MachinePool has a version",
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(
				builder.MachineDeploymentTopology("md-0").WithClass("md-class").WithAnnotations(map[string]string{
					clusterv1.ClusterTopologyDeferUpgradeAnnotation:        "",
					clusterv1.ClusterTopologyHoldUpgradeSequenceAnnotation: "",
				}).Build(),
			)),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			name: "VER-7: accept an upgrade-concurrency annotation >= 1",
			cluster: newTopologyCluster("v1.30.0", withAnnotations(map[string]string{
				clusterv1.ClusterTopologyUpgradeConcurrencyAnnotation: "2",
			})),
			objects: []client.Object{newClusterClass("class1")},
		},
		{
			name: "VER-7: reject an upgrade-concurrency annotation that is not an integer",
			cluster: newTopologyCluster("v1.30.0", withAnnotations(map[string]string{
				clusterv1.ClusterTopologyUpgradeConcurrencyAnnotation: "two",
			})),
			objects: []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`metadata.annotations.topology.cluster.x-k8s.io/upgrade-concurrency: Invalid value: "two": could not parse the value of the annotation: strconv.Atoi: parsing "two": invalid syntax`,
			},
		},
		{
			name: "VER-7: reject an upgrade-concurrency annotation < 1",
			cluster: newTopologyCluster("v1.30.0", withAnnotations(map[string]string{
				clusterv1.ClusterTopologyUpgradeConcurrencyAnnotation: "0",
			})),
			objects:  []client.Object{newClusterClass("class1")},
			wantErrs: []string{`metadata.annotations.topology.cluster.x-k8s.io/upgrade-concurrency: Invalid value: "0": value cannot be less than 1`},
		},
		{
			// Note: the version change rules are skipped.
			name:       "VER-8: reject an update from a version that is not a semantic version",
			oldCluster: newTopologyCluster("v1.30."),
			cluster:    newTopologyCluster("v1.30.0"),
			objects:    []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.30.": old version must be a valid semantic version`,
			},
		},
		{
			// The control plane doesn't exist, but VER-15 and VER-16 are not reached: VER-17 compares the versions as written.
			name:         "VER-8: reject a MachineDeployment version change by VER-17 only if the old version is not a semantic version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.30.": old version must be a valid semantic version`,
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: Cluster.spec.topology.version is changed in the same request`,
			},
		},
		{
			// The control plane doesn't exist, but the version change rules are skipped.
			name:       "VER-9: warn and skip the version change rules with the unsafe-update-version annotation",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster: newTopologyCluster("v1.33.0", withAnnotations(map[string]string{
				clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: "",
			})),
			objects:      []client.Object{newClusterClass("class1")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: warn and skip the MachineDeployment version change rules with the unsafe-update-version annotation",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.28.0")),
				withAnnotations(map[string]string{clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: ""}),
			),
			objects:      []client.Object{newClusterClass("class1")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			// Note: the annotation skips only the version change rules, not the feature gate (VER-3).
			name:       "VER-9: reject a MachineDeployment version with the unsafe-update-version annotation if the ClusterTopologyWorkerVersionPinning feature gate is disabled",
			oldCluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0")), withAnnotations(map[string]string{
				clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: "",
			})),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs:     []string{`spec.topology.workers.machineDeployments[md-0].version: Forbidden: can only be set if the ClusterTopologyWorkerVersionPinning feature gate is enabled`},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: accept a MachineDeployment version greater than the topology version with the unsafe-update-version annotation",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.31.0")), withAnnotations(map[string]string{
				clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: "",
			})),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: accept changing a MachineDeployment version together with a change of the topology version with the unsafe-update-version annotation",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster: newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0")), withAnnotations(map[string]string{
				clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: "",
			})),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:       "VER-9: accept unsetting a MachineDeployment version behind the topology version with the unsafe-update-version annotation if the ClusterTopologyWorkerVersionPinning feature gate is disabled",
			oldCluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "")), withAnnotations(map[string]string{
				clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: "",
			})),
			objects:      []client.Object{newClusterClass("class1")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: accept unsetting a MachineDeployment version behind the topology version with the unsafe-update-version annotation",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "")), withAnnotations(map[string]string{
				clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: "",
			})),
			objects:      []client.Object{newClusterClass("class1")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: accept MachineDeployment and MachinePool versions outside the version skew policy of the topology version with the unsafe-update-version annotation (VER-5)",
			featureGates: withWorkerVersionPinning,
			oldCluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "")),
				withMachinePools(machinePoolTopology("mp-0", "")),
			),
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.26.0")),
				withMachinePools(machinePoolTopology("mp-0", "v1.31.0")),
				withAnnotations(map[string]string{clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: ""}),
			),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			// Note: the annotation has effect only on update, so the version bounds are still checked on create.
			name:         "VER-9: reject a MachineDeployment version greater than the topology version on create with the unsafe-update-version annotation (VER-5)",
			featureGates: withWorkerVersionPinning,
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.31.0")),
				withAnnotations(map[string]string{clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: ""}),
			),
			objects:  []client.Object{newClusterClass("class1")},
			wantErrs: []string{`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.31.0": version cannot be greater than Cluster.spec.topology.version "v1.30.0"`},
		},
		{
			name:         "VER-9: accept decreasing the version with the unsafe-update-version annotation (VER-10)",
			oldCluster:   newTopologyCluster("v1.30.0"),
			cluster:      newTopologyCluster("v1.29.0", withAnnotations(map[string]string{clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: ""})),
			objects:      []client.Object{newClusterClass("class1")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: accept increasing the minor version by 2 with the unsafe-update-version annotation (VER-11)",
			oldCluster:   newTopologyCluster("v1.30.0"),
			cluster:      newTopologyCluster("v1.32.0", withAnnotations(map[string]string{clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: ""})),
			objects:      []client.Object{newClusterClass("class1")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: accept an upgrade beyond the version skew policy of the MachineDeployment and MachinePool versions with the unsafe-update-version annotation (VER-12)",
			featureGates: withWorkerVersionPinning,
			oldCluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.27.0")),
				withMachinePools(machinePoolTopology("mp-0", "v1.27.0")),
			),
			cluster: newTopologyCluster("v1.31.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.27.0")),
				withMachinePools(machinePoolTopology("mp-0", "v1.27.0")),
				withAnnotations(map[string]string{clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: ""}),
			),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: accept an upgrade while the AfterClusterUpgrade hook is pending with the unsafe-update-version annotation (VER-13)",
			oldCluster:   newTopologyCluster("v1.30.0"),
			cluster:      newTopologyCluster("v1.31.0", withPendingAfterClusterUpgradeHook, withAnnotations(map[string]string{clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: ""})),
			objects:      []client.Object{newClusterClass("class1")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: accept an upgrade while the control plane is provisioning with the unsafe-update-version annotation (VER-14)",
			oldCluster:   newTopologyCluster("v1.30.0"),
			cluster:      newTopologyCluster("v1.31.0", withAnnotations(map[string]string{clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: ""})),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: accept setting a MachineDeployment version while the AfterClusterUpgrade hook is pending with the unsafe-update-version annotation (VER-15)",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0")), withPendingAfterClusterUpgradeHook, withAnnotations(map[string]string{clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: ""})),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:         "VER-9: accept decreasing a MachineDeployment version with the unsafe-update-version annotation (VER-16)",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0")), withAnnotations(map[string]string{clusterv1.ClusterTopologyUnsafeUpdateVersionAnnotation: ""})),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0")},
			wantWarnings: []string{unsafeUpdateVersionWarning},
		},
		{
			name:       "VER-10: reject decreasing the version",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.29.0"),
			objects:    []client.Object{newClusterClass("class1")},
			wantErrs:   []string{`spec.topology.version: Invalid value: "v1.29.0": version cannot be decreased from "v1.30.0" to "v1.29.0"`},
		},
		{
			name:       "VER-10: reject decreasing the major version",
			oldCluster: newTopologyCluster("v2.2.3"),
			cluster:    newTopologyCluster("v1.2.3"),
			objects:    []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.2.3": version cannot be decreased from "v2.2.3" to "v1.2.3"`,
			},
		},
		{
			name:       "VER-10: reject decreasing the patch version",
			oldCluster: newTopologyCluster("v1.30.1"),
			cluster:    newTopologyCluster("v1.30.0"),
			objects:    []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.30.0": version cannot be decreased from "v1.30.1" to "v1.30.0"`,
			},
		},
		{
			name:       "VER-10: reject decreasing the pre-release",
			oldCluster: newTopologyCluster("v1.30.0-rc.2"),
			cluster:    newTopologyCluster("v1.30.0-rc.1"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0-rc.2", "v1.30.0-rc.2")},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.30.0-rc.1": version cannot be decreased from "v1.30.0-rc.2" to "v1.30.0-rc.1"`,
			},
		},
		{
			name:       "VER-10: reject decreasing the build tag",
			oldCluster: newTopologyCluster("v1.30.0+build.2"),
			cluster:    newTopologyCluster("v1.30.0+build.1"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0+build.2", "v1.30.0+build.2")},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.30.0+build.1": version cannot be decreased from "v1.30.0+build.2" to "v1.30.0+build.1"`,
			},
		},
		{
			name:       "VER-10: accept changing to a build tag that can't be compared",
			oldCluster: newTopologyCluster("v1.30.0+ANCBG0"),
			cluster:    newTopologyCluster("v1.30.0+ANCBG1"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0+ANCBG0", "v1.30.0+ANCBG0")},
		},
		{
			name:       "VER-10: reject changing the version to a pre-release of the same version",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.30.0-rc.1"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.30.0-rc.1": version cannot be decreased from "v1.30.0" to "v1.30.0-rc.1"`,
			},
		},
		{
			name:       "VER-10: accept increasing the pre-release",
			oldCluster: newTopologyCluster("v1.30.0-rc.1"),
			cluster:    newTopologyCluster("v1.30.0-rc.2"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0-rc.1", "v1.30.0-rc.1")},
		},
		{
			name:       "VER-11: reject increasing the minor version by 2",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.32.0"),
			objects:    []client.Object{newClusterClass("class1")},
			wantErrs:   []string{`spec.topology.version: Invalid value: "v1.32.0": version cannot be increased from "v1.30.0" to "v1.32.0"`},
		},
		{
			name:       "VER-11: accept increasing the minor version by 2 if the ClusterClass defines Kubernetes versions",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.32.0"),
			objects: []client.Object{
				newClusterClass("class1", withKubernetesVersions("v1.30.0", "v1.31.0", "v1.32.0")),
				newControlPlane("v1.30.0", "v1.30.0"),
			},
		},
		{
			name:       "VER-11: accept increasing the minor version by 2 if the ClusterClass defines Kubernetes versions with build tags",
			oldCluster: newTopologyCluster("v1.30.0+ANCBG0"),
			cluster:    newTopologyCluster("v1.32.0+BXCBG0"),
			objects: []client.Object{
				newClusterClass("class1", withKubernetesVersions("v1.30.0+ANCBG0", "v1.31.1+QPAVG0", "v1.32.0+BXCBG0")),
				newControlPlane("v1.30.0+ANCBG0", "v1.30.0+ANCBG0"),
			},
		},
		{
			name:       "VER-11: accept increasing the minor version by 2 if the ClusterClass defines a generateUpgradePlan extension",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.32.0"),
			objects: []client.Object{
				newClusterClass("class1", func(cc *clusterv1.ClusterClass) {
					cc.Spec.Upgrade.External.GenerateUpgradePlanExtension = "generate-upgrade-plan"
				}),
				newControlPlane("v1.30.0", "v1.30.0"),
			},
		},
		{
			// The versions of the old Cluster are checked, because they are the versions the
			// MachineDeployments/MachinePools run while the control plane is upgraded.
			name:         "VER-12: reject an upgrade beyond the version skew policy of the MachineDeployment and MachinePool versions",
			featureGates: withWorkerVersionPinning,
			oldCluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.27.0")),
				withMachinePools(machinePoolTopology("mp-0", "v1.27.0")),
			),
			cluster: newTopologyCluster("v1.31.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.27.0")),
				withMachinePools(machinePoolTopology("mp-0", "v1.27.0")),
			),
			objects: []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.31.0": version does not conform to the Kubernetes version skew policy: it cannot be more than 3 minor versions newer than the version of MachineDeployment md-0 (v1.27.0), MachinePool mp-0 (v1.27.0)`,
			},
		},
		{
			// Note: the versions of the old Cluster are used, also for a MachineDeployment removed from the topology:
			// it still runs while the control plane is upgraded.
			name:         "VER-12: reject an upgrade beyond the version skew policy of a MachineDeployment removed from the topology",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.27.0"))),
			cluster:      newTopologyCluster("v1.31.0"),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.version: Invalid value: "v1.31.0": version does not conform to the Kubernetes version skew policy: it cannot be more than 3 minor versions newer than the version of MachineDeployment md-0 (v1.27.0)`,
			},
		},
		{
			name:         "VER-12: accept an upgrade to exactly 3 minor versions newer than a MachineDeployment version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.28.0"))),
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.28.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
		},
		{
			name:       "VER-13: reject an upgrade while the AfterClusterUpgrade hook is pending",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0", withPendingAfterClusterUpgradeHook),
			objects:    []client.Object{newClusterClass("class1")},
			wantErrs:   []string{`spec.topology.version: Forbidden: version cannot be changed: the "AfterClusterUpgrade" hook is still blocking`},
		},
		{
			name:       "VER-14: accept an upgrade if the previous upgrade completed",
			oldCluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "")), withMachinePools(machinePoolTopology("mp-0", ""))),
			cluster:    newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "")), withMachinePools(machinePoolTopology("mp-0", ""))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.30.0"),
				newMachineDeploymentMachine("md-0", "v1.30.0"),
				newMachinePool("mp-0", "v1.30.0", "mp-node"),
			},
			workloadObjects: []client.Object{newNode("mp-node", "v1.30.0")},
		},
		{
			name:       "VER-14: reject an upgrade if the control plane can't be read",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0"),
			objects:    []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: failed to check if control plane is upgrading: failed to retrieve GenericControlPlane ns/cluster1-cp: genericcontrolplanes.controlplane.cluster.x-k8s.io "cluster1-cp" not found`,
			},
		},
		{
			name:       "VER-14: reject an upgrade if the control plane doesn't have the current version yet",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.29.0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: Cluster.spec.topology.version v1.30.0 was not propagated to control plane yet (control plane version v1.29.0)`,
			},
		},
		{
			name:       "VER-14: reject an upgrade if the control plane is provisioning",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "")},
			wantErrs:   []string{`spec.topology.version: Forbidden: version cannot be changed: control plane is currently provisioning`},
		},
		{
			name:       "VER-14: reject an upgrade if the control plane is upgrading",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.29.0")},
			wantErrs:   []string{`spec.topology.version: Forbidden: version cannot be changed: control plane is completing a previous upgrade`},
		},
		{
			// Note: the control plane of the old Cluster is checked, because it is the one that runs today.
			name:       "VER-14: reject an upgrade if the control plane of the old Cluster is upgrading, also if controlPlaneRef changes",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster: newTopologyCluster("v1.31.0", func(c *clusterv1.Cluster) {
				c.Spec.ControlPlaneRef.Name = "other-cp"
			}),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.29.0"),
				builder.ControlPlane("ns", "other-cp").WithVersion("v1.30.0").WithStatusFields(map[string]any{"status.version": "v1.30.0"}).Build(),
			},
			wantErrs: []string{`spec.topology.version: Forbidden: version cannot be changed: control plane is completing a previous upgrade`},
		},
		{
			// Note: controlPlaneRef is not set until the topology controller creates the control plane.
			name:       "VER-14: accept an upgrade if the control plane doesn't exist yet",
			oldCluster: newTopologyCluster("v1.30.0", func(c *clusterv1.Cluster) { c.Spec.ControlPlaneRef = clusterv1.ContractVersionedObjectReference{} }),
			cluster:    newTopologyCluster("v1.31.0", func(c *clusterv1.Cluster) { c.Spec.ControlPlaneRef = clusterv1.ContractVersionedObjectReference{} }),
			objects:    []client.Object{newClusterClass("class1")},
		},
		{
			name:       "VER-14: reject an upgrade if a MachineDeployment doesn't have the current version yet",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: MachineDeployments are completing a previous upgrade: [cluster1-md-0]`,
			},
		},
		{
			name:       "VER-14: reject an upgrade if a MachineDeployment is upgrading",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0"),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.30.0"),
				newMachineDeploymentMachine("md-0", "v1.29.0"),
			},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: MachineDeployments are completing a previous upgrade: [cluster1-md-0]`,
			},
		},
		{
			// A MachineDeployment with its own version is compared to its own version.
			name:         "VER-14: accept an upgrade if a MachineDeployment has its own version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.29.0")},
		},
		{
			name:         "VER-14: reject an upgrade if a MachineDeployment with its own version doesn't have it yet",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.28.0")},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: MachineDeployments are completing a previous upgrade: [cluster1-md-0]`,
			},
		},
		{
			name:         "VER-14: reject an upgrade if a MachineDeployment with its own version is upgrading",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.29.0"),
				newMachineDeploymentMachine("md-0", "v1.28.0"),
			},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: MachineDeployments are completing a previous upgrade: [cluster1-md-0]`,
			},
		},
		{
			name:       "VER-14: reject an upgrade if a Machine of a MachineDeployment has no version",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0"),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.30.0"),
				newMachineDeploymentMachine("md-0", ""),
			},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: failed to check if MachineDeployment cluster1-md-0 is upgrading: Machine cluster1-md-0-machine has no version`,
			},
		},
		{
			name:             "VER-14: reject an upgrade if the MachineDeployments can't be read",
			oldCluster:       newTopologyCluster("v1.30.0"),
			cluster:          newTopologyCluster("v1.31.0"),
			objects:          []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			interceptorFuncs: failList[*clusterv1.MachineDeploymentList](),
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: failed to check if MachineDeployments are upgrading: failed to get MachineDeployments: connection error`,
			},
		},
		{
			name:       "VER-14: reject an upgrade if a MachinePool doesn't have the current version yet",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachinePool("mp-0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: MachinePools are completing a previous upgrade: [cluster1-mp-0]`,
			},
		},
		{
			name:            "VER-14: reject an upgrade if a MachinePool is upgrading",
			oldCluster:      newTopologyCluster("v1.30.0"),
			cluster:         newTopologyCluster("v1.31.0"),
			objects:         []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachinePool("mp-0", "v1.30.0", "mp-node")},
			workloadObjects: []client.Object{newNode("mp-node", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: MachinePools are completing a previous upgrade: [cluster1-mp-0]`,
			},
		},
		{
			// A MachinePool with its own version is compared to its own version.
			name:         "VER-14: accept an upgrade if a MachinePool has its own version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.31.0", withMachinePools(machinePoolTopology("mp-0", "v1.29.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachinePool("mp-0", "v1.29.0")},
		},
		{
			name:         "VER-14: reject an upgrade if a MachinePool with its own version doesn't have it yet",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.31.0", withMachinePools(machinePoolTopology("mp-0", "v1.29.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachinePool("mp-0", "v1.28.0")},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: MachinePools are completing a previous upgrade: [cluster1-mp-0]`,
			},
		},
		{
			name:            "VER-14: reject an upgrade if a MachinePool with its own version is upgrading",
			featureGates:    withWorkerVersionPinning,
			oldCluster:      newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.29.0"))),
			cluster:         newTopologyCluster("v1.31.0", withMachinePools(machinePoolTopology("mp-0", "v1.29.0"))),
			objects:         []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachinePool("mp-0", "v1.29.0", "mp-node")},
			workloadObjects: []client.Object{newNode("mp-node", "v1.28.0")},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: MachinePools are completing a previous upgrade: [cluster1-mp-0]`,
			},
		},
		{
			name:       "VER-14: reject an upgrade if the Node of a MachinePool can't be read",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachinePool("mp-0", "v1.30.0", "mp-node")},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: failed to check if MachinePool cluster1-mp-0 is upgrading: failed to get Node mp-node`,
			},
		},
		{
			name:        "VER-14: reject an upgrade if the workload cluster can't be reached",
			oldCluster:  newTopologyCluster("v1.30.0"),
			cluster:     newTopologyCluster("v1.31.0"),
			objects:     []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachinePool("mp-0", "v1.30.0")},
			workloadErr: errors.New("connection error"),
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: failed to check if MachinePools are upgrading: unable to get client for workload cluster: connection error`,
			},
		},
		{
			name:             "VER-14: reject an upgrade if the MachinePools can't be read",
			oldCluster:       newTopologyCluster("v1.30.0"),
			cluster:          newTopologyCluster("v1.31.0"),
			objects:          []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			interceptorFuncs: failList[*clusterv1.MachinePoolList](),
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: failed to check if MachinePools are upgrading: failed to get MachinePools: connection error`,
			},
		},
		{
			name:       "VER-14: reject an upgrade with all the reasons why the previous upgrade didn't complete",
			oldCluster: newTopologyCluster("v1.30.0"),
			cluster:    newTopologyCluster("v1.31.0"),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.29.0"), newMachineDeployment("md-0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.version: Forbidden: version cannot be changed: [control plane is completing a previous upgrade, MachineDeployments are completing a previous upgrade: [cluster1-md-0]]`,
			},
		},
		{
			name:         "VER-15: accept setting MachineDeployment and MachinePool versions equal to the control plane version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "")), withMachinePools(machinePoolTopology("mp-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0")), withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.30.0"),
				newMachinePool("mp-0", "v1.30.0"),
			},
		},
		{
			// Note: The workers that follow the topology version are checked too, so that the upgrade of a pinned worker and the
			// upgrade of the topology are mutually exclusive also without the AfterClusterUpgrade hook (RuntimeSDK feature gate).
			name:         "VER-15: reject setting a MachineDeployment version while a MachinePool that follows the topology is upgrading",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "")), withMachinePools(machinePoolTopology("mp-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0")), withMachinePools(machinePoolTopology("mp-0", ""))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.30.0"),
				newMachinePool("mp-0", "v1.30.0", "node-0"),
			},
			workloadObjects: []client.Object{newNode("node-0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: MachinePools are completing a previous upgrade: [cluster1-mp-0]`,
			},
		},
		{
			// Note: The AfterClusterUpgrade hook is not pending here, as with the RuntimeSDK feature gate disabled.
			name:         "VER-15: reject setting a MachineDeployment version while a MachineDeployment that follows the topology is upgrading",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""), machineDeploymentTopology("md-1", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""), machineDeploymentTopology("md-1", "v1.30.0"))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.29.0"),
				newMachineDeployment("md-1", "v1.29.0"),
			},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-1].version: Forbidden: version cannot be changed: MachineDeployments are completing a previous upgrade: [cluster1-md-0]`,
			},
		},
		{
			// Note: Only the workers that follow the topology version matter: a worker with its own version is upgraded on its own.
			name:         "VER-15: accept setting a MachineDeployment version while a MachinePool with its own version is upgrading",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "")), withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0")), withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.30.0"),
				newMachinePool("mp-0", "v1.30.0", "node-0"),
			},
			workloadObjects: []client.Object{newNode("node-0", "v1.29.0")},
		},
		{
			name:         "VER-15: reject setting a MachinePool version while a MachineDeployment that follows the topology is upgrading",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "")), withMachinePools(machinePoolTopology("mp-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "")), withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.29.0"),
				newMachinePool("mp-0", "v1.30.0"),
			},
			wantErrs: []string{
				`spec.topology.workers.machinePools[mp-0].version: Forbidden: version cannot be changed: MachineDeployments are completing a previous upgrade: [cluster1-md-0]`,
			},
		},
		{
			// Note: The MachineDeployment of a topology removed by the request is being deleted, it doesn't follow the topology version.
			name:         "VER-15: accept setting a MachineDeployment version while a MachineDeployment that follows the topology is removed",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""), machineDeploymentTopology("md-1", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.30.0"),
				newMachineDeployment("md-1", "v1.29.0"),
			},
		},
		{
			name:             "VER-15: reject setting a MachineDeployment version if the MachineDeployments can't be read",
			featureGates:     withWorkerVersionPinning,
			oldCluster:       newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:          newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:          []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			interceptorFuncs: failList[*clusterv1.MachineDeploymentList](),
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Internal error: failed to get MachineDeployments: connection error`,
			},
		},
		{
			name:             "VER-15: reject setting a MachineDeployment version if its Machines can't be read",
			featureGates:     withWorkerVersionPinning,
			oldCluster:       newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:          newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:          []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0")},
			interceptorFuncs: failList[*clusterv1.MachineList](),
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Internal error: failed to check if MachineDeployment cluster1-md-0 is upgrading: failed to list Machines: connection error`,
			},
		},
		{
			// Note: the version change rules consider only the MachineDeployments/MachinePools of the new topology.
			name:         "VER-15: accept setting a MachineDeployment version while another MachineDeployment with a version is removed",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""), machineDeploymentTopology("md-1", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0")},
		},
		{
			// Note: the version change rules run only on update, so nothing is read on create.
			name:             "VER-15: accept MachineDeployment versions on create without reading the MachineDeployments",
			featureGates:     withWorkerVersionPinning,
			cluster:          newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:          []client.Object{newClusterClass("class1")},
			interceptorFuncs: failList[*clusterv1.MachineDeploymentList](),
		},
		{
			// Note: the version change rules run only on update.
			name:         "VER-15: accept MachineDeployment versions on create while the AfterClusterUpgrade hook is pending",
			featureGates: withWorkerVersionPinning,
			cluster:      newTopologyCluster("v1.30.0", withPendingAfterClusterUpgradeHook, withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1")},
		},
		{
			name:         "VER-15: accept raising MachineDeployment and MachinePool versions to the control plane version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0")), withMachinePools(machinePoolTopology("mp-0", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0")), withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.29.0"),
				newMachineDeploymentMachine("md-0", "v1.29.0"),
				newMachinePool("mp-0", "v1.29.0", "mp-node"),
			},
			workloadObjects: []client.Object{newNode("mp-node", "v1.29.0")},
		},
		{
			name:         "VER-15: accept adding a MachineDeployment and a MachinePool with versions within the control plane version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0"),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0")), withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
		},
		{
			name:         "VER-15: reject setting a MachineDeployment version while the control plane is upgrading",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: control plane is completing a previous upgrade`,
			},
		},
		{
			name:         "VER-15: reject changing a MachineDeployment version if the control plane doesn't have the topology version yet",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.28.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.29.0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: Cluster.spec.topology.version v1.30.0 was not propagated to control plane yet (control plane version v1.29.0)`,
			},
		},
		{
			name:         "VER-15: reject setting a MachineDeployment version if the control plane can't be read",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: failed to check if control plane is upgrading: failed to retrieve GenericControlPlane ns/cluster1-cp: genericcontrolplanes.controlplane.cluster.x-k8s.io "cluster1-cp" not found`,
			},
		},
		{
			// Note: the hook is checked on the new Cluster, like VER-13.
			name:         "VER-15: reject setting a MachineDeployment version while the AfterClusterUpgrade hook is pending",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0")), withPendingAfterClusterUpgradeHook),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: the "AfterClusterUpgrade" hook is still blocking`,
			},
		},
		{
			name:         "VER-15: reject setting a MachineDeployment version while MachineDeployments and MachinePools are upgrading",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.29.0"),
				newMachinePool("mp-0", "v1.29.0"),
			},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: MachineDeployment cluster1-md-0 is completing a previous upgrade`,
			},
		},
		{
			name:         "VER-15: reject changing a MachineDeployment version while the MachineDeployment is upgrading",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects: []client.Object{
				newClusterClass("class1"),
				newControlPlane("v1.30.0", "v1.30.0"),
				newMachineDeployment("md-0", "v1.29.0"),
				newMachineDeploymentMachine("md-0", "v1.28.0"),
			},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: MachineDeployment cluster1-md-0 is completing a previous upgrade`,
			},
		},
		{
			name:            "VER-15: reject changing a MachinePool version while the MachinePool is upgrading",
			featureGates:    withWorkerVersionPinning,
			oldCluster:      newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.29.0"))),
			cluster:         newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			objects:         []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachinePool("mp-0", "v1.29.0", "mp-node")},
			workloadObjects: []client.Object{newNode("mp-node", "v1.28.0")},
			wantErrs: []string{
				`spec.topology.workers.machinePools[mp-0].version: Forbidden: version cannot be changed: MachinePool cluster1-mp-0 is completing a previous upgrade`,
			},
		},
		{
			// The topology version is upgraded in the same request, so the control plane version is the ceiling.
			// Note: The MachineDeployment is added, otherwise VER-17 rejects the change.
			name:         "VER-16: reject adding a MachineDeployment with a version greater than the control plane version by pre-release",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0-alpha.0"),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0-beta.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0-alpha.0", "v1.30.0-alpha.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.30.0-beta.0": version cannot be greater than the control plane version "v1.30.0-alpha.0"`,
			},
		},
		{
			// The topology version is upgraded in the same request, so the control plane version is the ceiling.
			// Note: The MachineDeployment is added, otherwise VER-17 rejects the change.
			name:         "VER-16: reject adding a MachineDeployment with a version greater than the control plane version by build tag",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0+build.1"),
			cluster:      newTopologyCluster("v1.30.0+build.2", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0+build.2"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0+build.1", "v1.30.0+build.1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.30.0+build.2": version cannot be greater than the control plane version "v1.30.0+build.1"`,
			},
		},
		{
			// The topology version is upgraded in the same request, so the control plane version is the ceiling.
			name:         "VER-16: reject adding a MachineDeployment and a MachinePool with versions greater than the control plane version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0"),
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.31.0")), withMachinePools(machinePoolTopology("mp-0", "v1.31.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.31.0": version cannot be greater than the control plane version "v1.30.0"`,
				`spec.topology.workers.machinePools[mp-0].version: Invalid value: "v1.31.0": version cannot be greater than the control plane version "v1.30.0"`,
			},
		},
		{
			name:         "VER-16: reject a MachineDeployment version outside the version skew policy of the control plane",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.26.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs: []string{
				// Note: the same version is also outside the version skew policy of the topology version (VER-5).
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.26.0": version does not conform to the Kubernetes version skew policy: it cannot be more than 3 minor versions older than Cluster.spec.topology.version "v1.30.0"`,
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.26.0": version does not conform to the Kubernetes version skew policy: it cannot be more than 3 minor versions older than the control plane version "v1.30.0"`,
			},
		},
		{
			name:         "VER-16: accept replacing an old MachineDeployment version that can't be parsed",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "not-a-version"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0")},
		},
		{
			name:         "VER-16: reject decreasing a MachineDeployment version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.29.0": version cannot be decreased from "v1.30.0" to "v1.29.0"`,
			},
		},
		{
			name:         "VER-16: reject decreasing a MachineDeployment version to a pre-release",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0-rc.1"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.30.0-rc.1": version cannot be decreased from "v1.30.0" to "v1.30.0-rc.1"`,
			},
		},
		{
			name:         "VER-16: reject decreasing a MachineDeployment version to an older build tag",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0+build.2", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0+build.2"))),
			cluster:      newTopologyCluster("v1.30.0+build.2", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0+build.1"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0+build.2", "v1.30.0+build.2"), newMachineDeployment("md-0", "v1.30.0+build.2")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.30.0+build.1": version cannot be decreased from "v1.30.0+build.2" to "v1.30.0+build.1"`,
			},
		},
		{
			name:         "VER-16: reject setting a MachineDeployment version lower than the version it runs",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Invalid value: "v1.29.0": version cannot be lower than the version currently running "v1.30.0"`,
			},
		},
		{
			name:         "VER-16: accept unsetting a MachineDeployment version equal to the topology version once it runs it",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:      []client.Object{newClusterClass("class1"), newMachineDeployment("md-0", "v1.30.0")},
		},
		{
			// Unsetting a version doesn't depend on the control plane.
			name:         "VER-16: accept unsetting a MachineDeployment version while the control plane is upgrading",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.29.0"), newMachineDeployment("md-0", "v1.30.0")},
		},
		{
			name:         "VER-16: reject unsetting a MachineDeployment version while the MachineDeployment is upgrading",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:      []client.Object{newClusterClass("class1"), newMachineDeployment("md-0", "v1.30.0"), newMachineDeploymentMachine("md-0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: MachineDeployment cluster1-md-0 is completing a previous upgrade`,
			},
		},
		{
			name:         "VER-16: reject unsetting a MachineDeployment version not equal to the topology version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:      []client.Object{newClusterClass("class1"), newMachineDeployment("md-0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version can be unset only if it is equal to Cluster.spec.topology.version "v1.30.0", current version is "v1.29.0"`,
			},
		},
		{
			name:         "VER-16: reject unsetting a MachineDeployment version before the MachineDeployment runs it",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:      []client.Object{newClusterClass("class1"), newMachineDeployment("md-0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version can be unset only once MachineDeployment cluster1-md-0 runs version "v1.30.0", current version is "v1.29.0"`,
			},
		},
		{
			name:            "VER-16: reject unsetting a MachinePool version while the MachinePool is upgrading",
			featureGates:    withWorkerVersionPinning,
			oldCluster:      newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			cluster:         newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", ""))),
			objects:         []client.Object{newClusterClass("class1"), newMachinePool("mp-0", "v1.30.0", "mp-node")},
			workloadObjects: []client.Object{newNode("mp-node", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.workers.machinePools[mp-0].version: Forbidden: version cannot be changed: MachinePool cluster1-mp-0 is completing a previous upgrade`,
			},
		},
		{
			// md-1 is upgrading, but its version doesn't change.
			name:         "VER-16: check only the MachineDeployments and MachinePools whose version changes",
			featureGates: withWorkerVersionPinning,
			oldCluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"), machineDeploymentTopology("md-1", "")),
				withMachinePools(machinePoolTopology("mp-0", "")),
			),
			cluster: newTopologyCluster("v1.30.0",
				withMachineDeployments(machineDeploymentTopology("md-0", ""), machineDeploymentTopology("md-1", "")),
				withMachinePools(machinePoolTopology("mp-0", "")),
			),
			objects: []client.Object{
				newClusterClass("class1"),
				newMachineDeployment("md-0", "v1.30.0"),
				newMachineDeployment("md-1", "v1.30.0"),
				newMachineDeploymentMachine("md-1", "v1.29.0"),
			},
		},
		{
			name:         "VER-16: reject unsetting a MachinePool version if the workload cluster can't be reached",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", ""))),
			objects:      []client.Object{newClusterClass("class1"), newMachinePool("mp-0", "v1.30.0")},
			workloadErr:  errors.New("connection error"),
			wantErrs: []string{
				`spec.topology.workers.machinePools[mp-0].version: Internal error: unable to get client for workload cluster: connection error`,
			},
		},
		{
			name:             "VER-16: reject unsetting a MachineDeployment version if the MachineDeployments can't be read",
			featureGates:     withWorkerVersionPinning,
			oldCluster:       newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:          newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:          []client.Object{newClusterClass("class1")},
			interceptorFuncs: failList[*clusterv1.MachineDeploymentList](),
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Internal error: failed to get MachineDeployments: connection error`,
			},
		},
		{
			name:             "VER-16: reject unsetting a MachineDeployment version if its Machines can't be read",
			featureGates:     withWorkerVersionPinning,
			oldCluster:       newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:          newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:          []client.Object{newClusterClass("class1"), newMachineDeployment("md-0", "v1.30.0")},
			interceptorFuncs: failList[*clusterv1.MachineList](),
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Internal error: failed to check if MachineDeployment cluster1-md-0 is upgrading: failed to list Machines: connection error`,
			},
		},
		{
			name:             "VER-16: reject unsetting a MachinePool version if the MachinePools can't be read",
			featureGates:     withWorkerVersionPinning,
			oldCluster:       newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			cluster:          newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", ""))),
			objects:          []client.Object{newClusterClass("class1")},
			interceptorFuncs: failList[*clusterv1.MachinePoolList](),
			wantErrs: []string{
				`spec.topology.workers.machinePools[mp-0].version: Internal error: failed to get MachinePools: connection error`,
			},
		},
		{
			name:         "VER-16: reject unsetting a MachinePool version if its Nodes can't be read",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.30.0", withMachinePools(machinePoolTopology("mp-0", ""))),
			objects:      []client.Object{newClusterClass("class1"), newMachinePool("mp-0", "v1.30.0", "node-0")},
			wantErrs: []string{
				`spec.topology.workers.machinePools[mp-0].version: Internal error: failed to check if MachinePool cluster1-mp-0 is upgrading: failed to get Node node-0`,
			},
		},
		{
			// Unsetting a version is the only change accepted while the feature gate is disabled (VER-3).
			name:       "VER-16: accept unsetting a MachineDeployment version if the ClusterTopologyWorkerVersionPinning feature gate is disabled",
			oldCluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:    newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:    []client.Object{newClusterClass("class1")},
		},
		{
			// Unsetting a version must be safe also if the feature gate is disabled.
			name:       "VER-16: reject unsetting a MachineDeployment version behind the topology version if the ClusterTopologyWorkerVersionPinning feature gate is disabled",
			oldCluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster:    newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:    []client.Object{newClusterClass("class1")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version can be unset only if it is equal to Cluster.spec.topology.version "v1.30.0", current version is "v1.29.0"`,
			},
		},
		{
			// Note: VER-17 stops VER-15 and VER-16 for the MachineDeployment/MachinePool, e.g. "greater than the control plane version" is not reported.
			name:         "VER-17: reject setting MachineDeployment and MachinePool versions together with a change of the topology version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "")), withMachinePools(machinePoolTopology("mp-0", ""))),
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.31.0")), withMachinePools(machinePoolTopology("mp-0", "v1.31.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: Cluster.spec.topology.version is changed in the same request`,
				`spec.topology.workers.machinePools[mp-0].version: Forbidden: version cannot be changed: Cluster.spec.topology.version is changed in the same request`,
			},
		},
		{
			name:         "VER-17: reject changing a MachineDeployment version together with a change of the topology version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.29.0"))),
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.29.0"), newMachineDeploymentMachine("md-0", "v1.29.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: Cluster.spec.topology.version is changed in the same request`,
			},
		},
		{
			// Note: Also if the MachineDeployment already runs the version.
			name:         "VER-17: reject setting a MachineDeployment version equal to the version it runs together with a change of the topology version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0"), newMachineDeploymentMachine("md-0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: Cluster.spec.topology.version is changed in the same request`,
			},
		},
		{
			name:         "VER-17: reject unsetting a MachineDeployment version together with a change of the topology version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0"), newMachineDeploymentMachine("md-0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: Cluster.spec.topology.version is changed in the same request`,
			},
		},
		{
			name:       "VER-17: reject unsetting a MachineDeployment version together with a change of the topology version if the ClusterTopologyWorkerVersionPinning feature gate is disabled",
			oldCluster: newTopologyCluster("v1.30.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			cluster:    newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", ""))),
			objects:    []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0"), newMachineDeployment("md-0", "v1.30.0"), newMachineDeploymentMachine("md-0", "v1.30.0")},
			wantErrs: []string{
				`spec.topology.workers.machineDeployments[md-0].version: Forbidden: version cannot be changed: Cluster.spec.topology.version is changed in the same request`,
			},
		},
		{
			name:         "VER-17: accept adding a MachineDeployment with a version together with a change of the topology version",
			featureGates: withWorkerVersionPinning,
			oldCluster:   newTopologyCluster("v1.30.0"),
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1"), newControlPlane("v1.30.0", "v1.30.0")},
		},
		{
			name:         "VER-17: accept a MachineDeployment version on create",
			featureGates: withWorkerVersionPinning,
			cluster:      newTopologyCluster("v1.31.0", withMachineDeployments(machineDeploymentTopology("md-0", "v1.30.0"))),
			objects:      []client.Object{newClusterClass("class1")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, runClusterWebhookTest(tt))
	}
}
