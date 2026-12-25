/*
Copyright 2023 The Kubernetes Authors.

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

package machineset

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/component-base/featuregate/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	"sigs.k8s.io/cluster-api/internal/contract"
	"sigs.k8s.io/cluster-api/pkg/features"
	"sigs.k8s.io/cluster-api/pkg/runtimesdk/hooks"
	"sigs.k8s.io/cluster-api/util/test/builder"
)

func TestMachineSetReconciler_runPreflightChecks(t *testing.T) {
	ns := "ns1"

	controlPlaneWithNoVersion := builder.ControlPlane(ns, "cp1").Build()

	controlPlaneWithInvalidVersion := builder.ControlPlane(ns, "cp1").
		WithVersion("v1.25.6.0").Build()

	controlPlaneProvisioning := builder.ControlPlane(ns, "cp1").
		WithVersion("v1.25.6").Build()

	controlPlaneUpgrading := builder.ControlPlane(ns, "cp1").
		WithVersion("v1.26.2").
		WithStatusFields(map[string]any{
			"status.version": "v1.25.2",
		}).
		Build()

	controlPlaneStable := builder.ControlPlane(ns, "cp1").
		WithVersion("v1.26.2").
		WithStatusFields(map[string]any{
			"status.version": "v1.26.2",
		}).
		Build()

	controlPlaneStable128 := builder.ControlPlane(ns, "cp1").
		WithVersion("v1.28.0").
		WithStatusFields(map[string]any{
			"status.version": "v1.28.0",
		}).
		Build()

	t.Run("should run preflight checks if the feature gate is enabled", func(t *testing.T) {
		tests := []struct {
			name                  string
			cluster               *clusterv1.Cluster
			controlPlane          *unstructured.Unstructured
			machineSet            *clusterv1.MachineSet
			kubeadmConfigTemplate *bootstrapv1.KubeadmConfigTemplate
			wantMessages          []string
			wantErr               bool
		}{
			{
				name:         "should pass if cluster has no control plane",
				cluster:      &clusterv1.Cluster{},
				machineSet:   &clusterv1.MachineSet{},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "should pass if the control plane version is not defined",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneWithNoVersion),
					},
				},
				controlPlane: controlPlaneWithNoVersion,
				machineSet:   &clusterv1.MachineSet{},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "should error if the control plane version is invalid",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneWithInvalidVersion),
					},
				},
				controlPlane: controlPlaneWithInvalidVersion,
				machineSet:   &clusterv1.MachineSet{},
				wantMessages: nil,
				wantErr:      true,
			},
			{
				name: "should pass if all preflight checks are skipped",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneUpgrading),
					},
				},
				controlPlane: controlPlaneUpgrading,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Annotations: map[string]string{
							clusterv1.MachineSetSkipPreflightChecksAnnotation: string(clusterv1.MachineSetPreflightCheckAll),
						},
					},
				},
				kubeadmConfigTemplate: &bootstrapv1.KubeadmConfigTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      "kubeadmconfigtemplate-1",
						Annotations: map[string]string{
							// Note: Disabling this check is not enough, so this test verifies that this annotation is overwritten
							// by the one from the MachineSet.
							clusterv1.MachineSetSkipPreflightChecksAnnotation: string(clusterv1.MachineSetPreflightCheckKubeadmVersionSkew),
						},
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "should pass if all preflight checks are skipped via KubeadmConfigTemplate",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneUpgrading),
					},
				},
				controlPlane: controlPlaneUpgrading,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.26.2",
								Bootstrap: clusterv1.Bootstrap{
									ConfigRef: clusterv1.ContractVersionedObjectReference{
										APIGroup: bootstrapv1.GroupVersion.Group,
										Kind:     "KubeadmConfigTemplate",
										Name:     "kubeadmconfigtemplate-1",
									},
								},
							},
						},
					},
				},
				kubeadmConfigTemplate: &bootstrapv1.KubeadmConfigTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      "kubeadmconfigtemplate-1",
						Annotations: map[string]string{
							clusterv1.MachineSetSkipPreflightChecksAnnotation: string(clusterv1.MachineSetPreflightCheckAll),
						},
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "control plane preflight check: should fail if the control plane is provisioning",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneProvisioning),
					},
				},
				controlPlane: controlPlaneProvisioning,
				machineSet:   &clusterv1.MachineSet{},
				wantMessages: []string{
					"GenericControlPlane cp1 is provisioning (\"ControlPlaneIsStable\" preflight check failed)",
				},
				wantErr: false,
			},
			{
				name: "control plane preflight check: should fail if the control plane is upgrading",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneUpgrading),
					},
				},
				controlPlane: controlPlaneUpgrading,
				machineSet:   &clusterv1.MachineSet{},
				wantMessages: []string{
					"GenericControlPlane cp1 is upgrading (\"ControlPlaneIsStable\" preflight check failed)",
				},
				wantErr: false,
			},
			{
				name: "control plane preflight check: should fail if the cluster defines a different version than the control plane",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
						Topology: clusterv1.Topology{
							Version: "v1.27.2",
						},
					},
				},
				controlPlane: controlPlaneStable,
				machineSet:   &clusterv1.MachineSet{},
				wantMessages: []string{
					"GenericControlPlane cp1 has a pending version upgrade to v1.27.2 (\"ControlPlaneIsStable\" preflight check failed)",
				},
				wantErr: false,
			},
			{
				name: "control plane preflight check: should fail if the cluster defines a different version than the control plane, and the control plane is not yet at the current step of the upgrade plan",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Annotations: map[string]string{
							clusterv1.ClusterTopologyUpgradeStepAnnotation: "v1.27.0",
						},
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
						Topology: clusterv1.Topology{
							Version: "v1.27.2",
						},
					},
				},
				controlPlane: controlPlaneStable,
				machineSet:   &clusterv1.MachineSet{},
				wantMessages: []string{
					"GenericControlPlane cp1 has a pending version upgrade to v1.27.0 (\"ControlPlaneIsStable\" preflight check failed)",
				},
				wantErr: false,
			},
			{
				name: "control plane preflight check: should pass if the control plane is upgrading but the preflight check is skipped",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneUpgrading),
					},
				},
				controlPlane: controlPlaneUpgrading,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Annotations: map[string]string{
							clusterv1.MachineSetSkipPreflightChecksAnnotation: string(clusterv1.MachineSetPreflightCheckControlPlaneIsStable),
						},
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.26.2",
								Bootstrap: clusterv1.Bootstrap{
									ConfigRef: clusterv1.ContractVersionedObjectReference{
										APIGroup: bootstrapv1.GroupVersion.Group,
										Kind:     "KubeadmConfigTemplate",
										Name:     "kubeadmconfigtemplate-1",
									},
								},
							},
						},
					},
				},
				kubeadmConfigTemplate: &bootstrapv1.KubeadmConfigTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      "kubeadmconfigtemplate-1",
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "control plane preflight check: should pass if the control plane is stable",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet:   &clusterv1.MachineSet{},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "control plane preflight check: should pass if the control plane is stable, and the control plane is at the current step of the upgrade plan",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Annotations: map[string]string{
							clusterv1.ClusterTopologyUpgradeStepAnnotation: "v1.28.0",
						},
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable128),
						Topology: clusterv1.Topology{
							Version: "v1.27.2",
						},
					},
				},
				controlPlane: controlPlaneStable128,
				machineSet:   &clusterv1.MachineSet{},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "should pass if the machine set version is not defined",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.MachineSetSpec{},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "should error if the machine set version is invalid",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.27.0.0",
							},
						},
					},
				},
				wantMessages: nil,
				wantErr:      true,
			},
			{
				name: "kubernetes version preflight check: should fail if the machine set minor version is greater than control plane minor version",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.27.0",
							},
						},
					},
				},
				wantMessages: []string{
					"MachineSet version (1.27.0) and ControlPlane version (1.26.2) do not conform to the kubernetes version skew policy as MachineSet version is higher than ControlPlane version (\"KubernetesVersionSkew\" preflight check failed)",
				},
				wantErr: false,
			},
			{
				name: "kubernetes version preflight check: should fail if the machine set minor version is 4 older than control plane minor version",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable128),
					},
				},
				controlPlane: controlPlaneStable128,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.24.0",
							},
						},
					},
				},
				wantMessages: []string{
					"MachineSet version (1.24.0) and ControlPlane version (1.28.0) do not conform to the kubernetes version skew policy as MachineSet version is more than 3 minor versions older than the ControlPlane version (\"KubernetesVersionSkew\" preflight check failed)",
				},
				wantErr: false,
			},
			{
				name: "kubernetes version preflight check: should pass if the machine set minor version is greater than control plane minor version but the preflight check is skipped",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Annotations: map[string]string{
							clusterv1.MachineSetSkipPreflightChecksAnnotation: string(clusterv1.MachineSetPreflightCheckKubernetesVersionSkew),
						},
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.27.0",
							},
						},
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "kubernetes version preflight check: should pass if the machine set minor version and control plane version conform to kubernetes version skew policy",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable128),
					},
				},
				controlPlane: controlPlaneStable128,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.25.0",
							},
						},
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "kubeadm version preflight check: should fail if the machine set version is not equal (major+minor) to control plane version when using kubeadm bootstrap provider",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.25.5",
								Bootstrap: clusterv1.Bootstrap{
									ConfigRef: clusterv1.ContractVersionedObjectReference{
										APIGroup: bootstrapv1.GroupVersion.Group,
										Kind:     "KubeadmConfigTemplate",
										Name:     "kubeadmconfigtemplate-1",
									},
								},
							},
						},
					},
				},
				kubeadmConfigTemplate: &bootstrapv1.KubeadmConfigTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      "kubeadmconfigtemplate-1",
					},
				},
				wantMessages: []string{
					"MachineSet version (1.25.5) and ControlPlane version (1.26.2) do not conform to kubeadm version skew policy as kubeadm only supports joining with the same major+minor version as the control plane (\"KubeadmVersionSkew\" preflight check failed)",
				},
				wantErr: false,
			},
			{
				name: "kubeadm version preflight check: should pass if the machine set is not using kubeadm bootstrap provider",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.25.0",
							},
						},
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "kubeadm version preflight check: should pass if the machine set version and control plane version do not conform to kubeadm version skew policy but the preflight check is skipped",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Annotations: map[string]string{
							clusterv1.MachineSetSkipPreflightChecksAnnotation: "foobar," + string(clusterv1.MachineSetPreflightCheckKubeadmVersionSkew),
						},
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.25.0",
								Bootstrap: clusterv1.Bootstrap{
									ConfigRef: clusterv1.ContractVersionedObjectReference{
										APIGroup: bootstrapv1.GroupVersion.Group,
										Kind:     "KubeadmConfigTemplate",
										Name:     "kubeadmconfigtemplate-1",
									},
								},
							},
						},
					},
				},
				kubeadmConfigTemplate: &bootstrapv1.KubeadmConfigTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      "kubeadmconfigtemplate-1",
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "kubeadm version preflight check: should pass if the machine set version and control plane version conform to kubeadm version skew when using kubeadm bootstrap provider",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.26.2",
								Bootstrap: clusterv1.Bootstrap{
									ConfigRef: clusterv1.ContractVersionedObjectReference{
										APIGroup: bootstrapv1.GroupVersion.Group,
										Kind:     "KubeadmConfigTemplate",
										Name:     "kubeadmconfigtemplate-1",
									},
								},
							},
						},
					},
				},
				kubeadmConfigTemplate: &bootstrapv1.KubeadmConfigTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      "kubeadmconfigtemplate-1",
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "control plane version preflight check: should pass if the machine set version and control plane version are not the same but the preflight check is skipped",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						Topology: clusterv1.Topology{
							ClassRef: clusterv1.ClusterClassRef{
								Name: "class",
							},
						},
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Annotations: map[string]string{
							clusterv1.MachineSetSkipPreflightChecksAnnotation: "foobar," + string(clusterv1.MachineSetPreflightCheckControlPlaneVersionSkew) + "," + string(clusterv1.MachineSetPreflightCheckControlPlaneIsStable),
						},
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.26.0",
							},
						},
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "control plane version preflight check: should pass if the machine set version and control plane version are not the same but the Cluster does not have a managed topology",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						// No Topology
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Annotations: map[string]string{
							clusterv1.MachineSetSkipPreflightChecksAnnotation: string(clusterv1.MachineSetPreflightCheckControlPlaneIsStable),
						},
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.26.0",
							},
						},
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
			{
				name: "control plane version preflight check: should fail if the machine set version and control plane version are not the same",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						Topology: clusterv1.Topology{
							ClassRef: clusterv1.ClusterClassRef{
								Name: "class",
							},
						},
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Annotations: map[string]string{
							clusterv1.MachineSetSkipPreflightChecksAnnotation: string(clusterv1.MachineSetPreflightCheckControlPlaneIsStable),
						},
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.26.0",
							},
						},
					},
				},
				wantMessages: []string{"MachineSet version (v1.26.0) is not yet the same as the ControlPlane version (v1.26.2), waiting for version to be propagated to the MachineSet (\"ControlPlaneVersionSkew\" preflight check failed)"},
				wantErr:      false,
			},
			{
				name: "control plane version preflight check: should pass if the machine set version and control plane version are the same",
				cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
					},
					Spec: clusterv1.ClusterSpec{
						Topology: clusterv1.Topology{
							ClassRef: clusterv1.ClusterClassRef{
								Name: "class",
							},
						},
						ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneStable),
					},
				},
				controlPlane: controlPlaneStable,
				machineSet: &clusterv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Annotations: map[string]string{
							clusterv1.MachineSetSkipPreflightChecksAnnotation: string(clusterv1.MachineSetPreflightCheckControlPlaneIsStable),
						},
					},
					Spec: clusterv1.MachineSetSpec{
						Template: clusterv1.MachineTemplateSpec{
							Spec: clusterv1.MachineSpec{
								Version: "v1.26.2",
							},
						},
					},
				},
				wantMessages: nil,
				wantErr:      false,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				g := NewWithT(t)
				objs := []client.Object{}
				if tt.controlPlane != nil {
					objs = append(objs, tt.controlPlane, builder.GenericControlPlaneCRD)
				}
				if tt.kubeadmConfigTemplate != nil {
					objs = append(objs, tt.kubeadmConfigTemplate, &apiextensionsv1.CustomResourceDefinition{
						ObjectMeta: metav1.ObjectMeta{
							Name: "kubeadmconfigtemplates.bootstrap.cluster.x-k8s.io",
							Labels: map[string]string{
								clusterv1.GroupVersion.String(): bootstrapv1.GroupVersion.Version,
							},
						},
					})
				}
				fakeClient := fake.NewClientBuilder().WithObjects(objs...).Build()
				r := &Reconciler{
					Client:          fakeClient,
					PreflightChecks: sets.Set[clusterv1.MachineSetPreflightCheck]{}.Insert(clusterv1.MachineSetPreflightCheckAll),
				}
				preflightCheckErrMessage, err := r.runPreflightChecks(ctx, tt.cluster, tt.machineSet, "")
				if tt.wantErr {
					g.Expect(err).To(HaveOccurred())
				} else {
					g.Expect(err).ToNot(HaveOccurred())
				}
				g.Expect(preflightCheckErrMessage).To(BeComparableTo(tt.wantMessages))
			})
		}
	})

	t.Run("should not run the preflight checks if the feature gate is disabled", func(t *testing.T) {
		utilfeature.SetFeatureGateDuringTest(t, features.Gates, features.MachineSetPreflightChecks, false)

		g := NewWithT(t)
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns,
			},
			Spec: clusterv1.ClusterSpec{
				ControlPlaneRef: contract.ObjToContractVersionedObjectReference(controlPlaneUpgrading),
			},
		}
		controlPlane := controlPlaneUpgrading
		machineSet := &clusterv1.MachineSet{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns,
			},
			Spec: clusterv1.MachineSetSpec{
				Template: clusterv1.MachineTemplateSpec{
					Spec: clusterv1.MachineSpec{
						Version: "v1.26.0",
						Bootstrap: clusterv1.Bootstrap{ConfigRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: bootstrapv1.GroupVersion.Group,
							Kind:     "KubeadmConfigTemplate",
						}},
					},
				},
			},
		}
		fakeClient := fake.NewClientBuilder().WithObjects(controlPlane).Build()
		r := &Reconciler{Client: fakeClient}
		messages, err := r.runPreflightChecks(ctx, cluster, machineSet, "")
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(messages).To(BeNil())
	})
}

func TestMachineSetReconciler_shouldRun(t *testing.T) {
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

func TestControlPlaneStablePreflightCheckInPlaceUpdate(t *testing.T) {
	utilfeature.SetFeatureGateDuringTest(t, features.Gates, features.RuntimeSDK, true)
	const target = "v1.31.0"
	for _, tt := range []struct {
		name             string
		worker           bool
		otherCluster     bool
		otherNamespace   bool
		pendingHook      bool
		updateAnnotation bool
		disabled         bool
		wantBlocked      bool
	}{
		{name: "pending UpdateMachine", pendingHook: true, wantBlocked: true},
		{name: "update in progress annotation", updateAnnotation: true, wantBlocked: true},
		{name: "control plane update complete"},
		{name: "worker update", worker: true, pendingHook: true},
		{name: "another cluster", otherCluster: true, pendingHook: true},
		{name: "another namespace", otherNamespace: true, pendingHook: true},
		{name: "in-place updates disabled", disabled: true, pendingHook: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			utilfeature.SetFeatureGateDuringTest(t, features.Gates, features.InPlaceUpdates, !tt.disabled)
			cp := builder.ControlPlane("ns", "cp").WithVersion(target).Build()
			g.Expect(contract.ControlPlane().StatusVersion().Set(cp, target)).To(Succeed())
			cluster := builder.Cluster("ns", "c").WithControlPlane(cp).Build()
			namespace, clusterName := cluster.Namespace, cluster.Name
			if tt.otherNamespace {
				namespace = "other"
			}
			if tt.otherCluster {
				clusterName = "other"
			}
			labels := map[string]string{}
			if !tt.worker {
				labels[clusterv1.MachineControlPlaneLabel] = ""
			}
			machine := builder.Machine(namespace, "machine").WithClusterName(clusterName).WithLabels(labels).WithVersion(target).Build()
			if tt.pendingHook {
				hooks.MarkObjectAsPending(machine, runtimehooksv1.UpdateMachine)
			}
			if tt.updateAnnotation {
				machine.Annotations = map[string]string{clusterv1.UpdateInProgressAnnotation: "{}"}
			}
			r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(fakeScheme).WithObjects(machine).Build()}
			msg, err := r.controlPlaneStablePreflightCheck(ctx, cp, cluster, target)
			g.Expect(err).NotTo(HaveOccurred())
			if tt.wantBlocked {
				g.Expect(msg).NotTo(BeNil())
				g.Expect(*msg).To(ContainSubstring("is upgrading"))
			} else {
				g.Expect(msg).To(BeNil())
			}
		})
	}
}

func TestControlPlaneStablePreflightCheckCanceledList(t *testing.T) {
	g := NewWithT(t)
	utilfeature.SetFeatureGateDuringTest(t, features.Gates, features.RuntimeSDK, true)
	utilfeature.SetFeatureGateDuringTest(t, features.Gates, features.InPlaceUpdates, true)
	const target = "v1.31.0"
	cp := builder.ControlPlane("ns", "cp").WithVersion(target).Build()
	g.Expect(contract.ControlPlane().StatusVersion().Set(cp, target)).To(Succeed())
	cluster := builder.Cluster("ns", "c").WithControlPlane(cp).Build()
	c := fake.NewClientBuilder().WithScheme(fakeScheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return ctx.Err()
		},
	}).Build()
	r := &Reconciler{Client: c}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	msg, err := r.controlPlaneStablePreflightCheck(canceled, cp, cluster, target)
	g.Expect(err).To(MatchError(context.Canceled))
	g.Expect(msg).To(BeNil())
}
