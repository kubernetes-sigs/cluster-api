/*
Copyright 2019 The Kubernetes Authors.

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

package machine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/core/setup"
	contractapi "sigs.k8s.io/cluster-api/internal/contract/api"
	contractv1 "sigs.k8s.io/cluster-api/internal/contract/api/v1beta2"
	"sigs.k8s.io/cluster-api/pkg/dynamiccache"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	capicontrollerutil "sigs.k8s.io/cluster-api/util/controller"
	"sigs.k8s.io/cluster-api/util/index"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/test/builder"
)

func TestWatches(t *testing.T) {
	g := NewWithT(t)
	ns, err := env.CreateNamespace(ctx, "test-machine-watches")
	g.Expect(err).ToNot(HaveOccurred())

	infraMachine := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericInfrastructureMachine",
			"apiVersion": clusterv1.GroupVersionInfrastructure.String(),
			"metadata": map[string]any{
				"name":      "infra-config1",
				"namespace": ns.Name,
			},
			"spec": map[string]any{
				"providerID": "test://id-1",
			},
			"status": map[string]any{
				"ready": true,
				"addresses": []any{
					map[string]any{
						"type":    "InternalIP",
						"address": "10.0.0.1",
					},
				},
			},
		},
	}

	defaultBootstrap := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericBootstrapConfig",
			"apiVersion": clusterv1.GroupVersionBootstrap.String(),
			"metadata": map[string]any{
				"name":      "bootstrap-config-machinereconcile",
				"namespace": ns.Name,
			},
			"spec":   map[string]any{},
			"status": map[string]any{},
		},
	}

	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "machine-reconcile-",
			Namespace:    ns.Name,
		},
		Spec: clusterv1.ClusterSpec{
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: builder.ControlPlaneGroupVersion.Group,
				Kind:     builder.GenericControlPlaneKind,
				Name:     "cp1",
			},
		},
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "node-1",
			Namespace: ns.Name,
		},
		Spec: corev1.NodeSpec{
			ProviderID: "test://id-1",
		},
	}

	g.Expect(env.Create(ctx, testCluster)).To(Succeed())
	g.Expect(env.CreateKubeconfigSecret(ctx, testCluster)).To(Succeed())
	// Set InfrastructureReady to true so ClusterCache creates the clusterAccessor.
	testClusterOriginal := client.MergeFrom(testCluster.DeepCopy())
	testCluster.Status.Initialization.InfrastructureProvisioned = new(true)
	g.Expect(env.Status().Patch(ctx, testCluster, testClusterOriginal)).To(Succeed())

	g.Expect(env.Create(ctx, defaultBootstrap)).To(Succeed())
	g.Expect(env.Create(ctx, node)).To(Succeed())
	g.Expect(env.Create(ctx, infraMachine)).To(Succeed())

	defer func(do ...client.Object) {
		g.Expect(env.Cleanup(ctx, do...)).To(Succeed())
	}(ns, testCluster, defaultBootstrap)

	// Patch infra machine ready
	patchHelper, err := patch.NewHelper(infraMachine, env)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(unstructured.SetNestedField(infraMachine.Object, true, "status", "initialization", "provisioned")).To(Succeed())
	g.Expect(patchHelper.Patch(ctx, infraMachine, patch.WithStatusObservedGeneration{})).To(Succeed())

	// Patch bootstrap ready
	patchHelper, err = patch.NewHelper(defaultBootstrap, env)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(unstructured.SetNestedField(defaultBootstrap.Object, true, "status", "initialization", "dataSecretCreated")).To(Succeed())
	g.Expect(unstructured.SetNestedField(defaultBootstrap.Object, "secretData", "status", "dataSecretName")).To(Succeed())
	g.Expect(patchHelper.Patch(ctx, defaultBootstrap, patch.WithStatusObservedGeneration{})).To(Succeed())

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "machine-created-",
			Namespace:    ns.Name,
			Labels: map[string]string{
				clusterv1.MachineControlPlaneLabel: "",
			},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: testCluster.Name,
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config1",
			},
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: clusterv1.GroupVersionBootstrap.Group,
					Kind:     "GenericBootstrapConfig",
					Name:     "bootstrap-config-machinereconcile",
				},
			},
		},
	}

	g.Expect(env.Create(ctx, machine)).To(Succeed())
	defer func() {
		g.Expect(env.Cleanup(ctx, machine)).To(Succeed())
	}()

	// Wait for reconciliation to happen.
	// Since infra and bootstrap objects are ready, a nodeRef will be assigned during node reconciliation.
	key := client.ObjectKey{Name: machine.Name, Namespace: machine.Namespace}
	g.Eventually(func() bool {
		if err := env.Get(ctx, key, machine); err != nil {
			return false
		}
		return machine.Status.NodeRef.IsDefined()
	}, timeout).Should(BeTrue())

	// Node deletion will trigger node watchers and a request will be added to the queue.
	g.Expect(env.Delete(ctx, node)).To(Succeed())
	// TODO: Once conditions are in place, check if node deletion triggered a reconcile.

	// Delete infra machine, external tracker will trigger reconcile
	// and machine Status.FailureReason should be non-nil after reconcileInfrastructure
	g.Expect(env.Delete(ctx, infraMachine)).To(Succeed())
	g.Eventually(func() bool {
		if err := env.Get(ctx, key, machine); err != nil {
			return false
		}
		if machine.Status.Deprecated == nil || machine.Status.Deprecated.V1Beta1 == nil {
			return false
		}
		return machine.Status.Deprecated.V1Beta1.FailureMessage != nil
	}, timeout).Should(BeTrue())
}

func TestWatchesDelete(t *testing.T) {
	g := NewWithT(t)
	ns, err := env.CreateNamespace(ctx, "test-machine-watches-delete")
	g.Expect(err).ToNot(HaveOccurred())

	infraMachine := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericInfrastructureMachine",
			"apiVersion": clusterv1.GroupVersionInfrastructure.String(),
			"metadata": map[string]any{
				"name":      "infra-config1",
				"namespace": ns.Name,
			},
			"spec": map[string]any{
				"providerID": "test://id-1",
			},
			"status": map[string]any{
				"ready": true,
				"addresses": []any{
					map[string]any{
						"type":    "InternalIP",
						"address": "10.0.0.1",
					},
				},
			},
		},
	}
	infraMachineFinalizer := "test.infrastructure.cluster.x-k8s.io"
	controllerutil.AddFinalizer(infraMachine, infraMachineFinalizer)

	defaultBootstrap := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericBootstrapConfig",
			"apiVersion": clusterv1.GroupVersionBootstrap.String(),
			"metadata": map[string]any{
				"name":      "bootstrap-config-machinereconcile",
				"namespace": ns.Name,
			},
			"spec":   map[string]any{},
			"status": map[string]any{},
		},
	}
	bootstrapFinalizer := "test.bootstrap.cluster.x-k8s.io"
	controllerutil.AddFinalizer(defaultBootstrap, bootstrapFinalizer)

	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "machine-reconcile-",
			Namespace:    ns.Name,
		},
		Spec: clusterv1.ClusterSpec{
			// we create the cluster in paused state so we don't reconcile
			// the machine immediately after creation.
			// This avoids going through reconcileExternal, which adds watches
			// for the provider machine and the bootstrap config objects.
			Paused: new(true),
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: builder.InfrastructureGroupVersion.Group,
				Kind:     builder.GenericInfrastructureClusterKind,
				Name:     "infracluster1",
			},
		},
	}

	g.Expect(env.CreateAndWait(ctx, testCluster)).To(Succeed())
	g.Expect(env.CreateKubeconfigSecret(ctx, testCluster)).To(Succeed())
	g.Expect(env.CreateAndWait(ctx, defaultBootstrap)).To(Succeed())
	g.Expect(env.CreateAndWait(ctx, infraMachine)).To(Succeed())

	defer func(do ...client.Object) {
		g.Expect(env.Cleanup(ctx, do...)).To(Succeed())
	}(ns, testCluster, defaultBootstrap)

	// Patch infra machine ready
	patchHelper, err := patch.NewHelper(infraMachine, env)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(unstructured.SetNestedField(infraMachine.Object, true, "status", "initialization", "provisioned")).To(Succeed())
	g.Expect(patchHelper.Patch(ctx, infraMachine, patch.WithStatusObservedGeneration{})).To(Succeed())

	// Patch bootstrap ready
	patchHelper, err = patch.NewHelper(defaultBootstrap, env)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(unstructured.SetNestedField(defaultBootstrap.Object, true, "status", "initialization", "dataSecretCreated")).To(Succeed())
	g.Expect(unstructured.SetNestedField(defaultBootstrap.Object, "secretData", "status", "dataSecretName")).To(Succeed())
	g.Expect(patchHelper.Patch(ctx, defaultBootstrap, patch.WithStatusObservedGeneration{})).To(Succeed())

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "machine-created-",
			Namespace:    ns.Name,
			Labels: map[string]string{
				clusterv1.MachineControlPlaneLabel: "",
			},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: testCluster.Name,
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config1",
			},
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: clusterv1.GroupVersionBootstrap.Group,
					Kind:     "GenericBootstrapConfig",
					Name:     "bootstrap-config-machinereconcile",
				},
			},
		},
	}
	// We create the machine with a finalizer so the machine is not deleted immediately.
	controllerutil.AddFinalizer(machine, clusterv1.MachineFinalizer)

	g.Expect(env.Create(ctx, machine)).To(Succeed())
	defer func() {
		g.Expect(env.Cleanup(ctx, machine)).To(Succeed())
	}()

	// We mark the machine for deletion
	g.Expect(env.Delete(ctx, machine)).To(Succeed())

	// We unpause the cluster so the machine can be reconciled.
	testCluster.Spec.Paused = new(false)
	g.Expect(env.Update(ctx, testCluster)).To(Succeed())

	// Wait for reconciliation to happen.
	// The first reconciliation should add the cluster name label.
	key := client.ObjectKey{Name: machine.Name, Namespace: machine.Namespace}
	g.Eventually(func() bool {
		if err := env.Get(ctx, key, machine); err != nil {
			return false
		}
		return machine.Labels[clusterv1.ClusterNameLabel] == testCluster.Name
	}, timeout).Should(BeTrue())

	// Deleting the machine should mark the infra machine for deletion
	infraMachineKey := client.ObjectKey{Name: infraMachine.GetName(), Namespace: infraMachine.GetNamespace()}
	g.Eventually(func() bool {
		if err := env.Get(ctx, infraMachineKey, infraMachine); err != nil {
			return false
		}
		return infraMachine.GetDeletionTimestamp() != nil
	}, timeout).Should(BeTrue(), "infra machine should be marked for deletion")

	// We wait a bit and remove the finalizer, simulating the infra machine controller.
	time.Sleep(2 * time.Second)
	infraMachine.SetFinalizers([]string{})
	g.Expect(env.Update(ctx, infraMachine)).To(Succeed())

	// This should delete the infra machine
	g.Eventually(func() bool {
		err := env.Get(ctx, infraMachineKey, infraMachine)
		return apierrors.IsNotFound(err)
	}, timeout).Should(BeTrue(), "infra machine should be deleted")

	// If the watch on infra machine works, deleting of the infra machine will trigger another
	// reconcile, which will mark the bootstrap config for deletion
	bootstrapKey := client.ObjectKey{Name: defaultBootstrap.GetName(), Namespace: defaultBootstrap.GetNamespace()}
	g.Eventually(func() bool {
		if err := env.Get(ctx, bootstrapKey, defaultBootstrap); err != nil {
			return false
		}
		return defaultBootstrap.GetDeletionTimestamp() != nil
	}, timeout).Should(BeTrue(), "bootstrap config should be marked for deletion")

	// We wait a bit a remove the finalizer, simulating the bootstrap config controller.
	time.Sleep(2 * time.Second)
	defaultBootstrap.SetFinalizers([]string{})
	g.Expect(env.Update(ctx, defaultBootstrap)).To(Succeed())

	// This should delete the bootstrap config.
	g.Eventually(func() bool {
		err := env.Get(ctx, bootstrapKey, defaultBootstrap)
		return apierrors.IsNotFound(err)
	}, timeout).Should(BeTrue(), "bootstrap config should be deleted")

	// If the watch on bootstrap config works, the deleting of the bootstrap config will trigger another
	// reconcile, which will remove the finalizer and delete the machine
	g.Eventually(func() bool {
		err := env.Get(ctx, key, machine)
		return apierrors.IsNotFound(err)
	}, timeout).Should(BeTrue(), "machine should be deleted")
}

func TestMachine_Reconcile(t *testing.T) {
	g := NewWithT(t)

	ns, err := env.CreateNamespace(ctx, "test-machine-reconcile")
	g.Expect(err).ToNot(HaveOccurred())

	infraMachine := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericInfrastructureMachine",
			"apiVersion": clusterv1.GroupVersionInfrastructure.String(),
			"metadata": map[string]any{
				"name":      "infra-config1",
				"namespace": ns.Name,
			},
			"spec": map[string]any{
				"providerID": "test://id-1",
			},
		},
	}

	defaultBootstrap := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericBootstrapConfig",
			"apiVersion": clusterv1.GroupVersionBootstrap.String(),
			"metadata": map[string]any{
				"name":      "bootstrap-config-machinereconcile",
				"namespace": ns.Name,
			},
			"spec":   map[string]any{},
			"status": map[string]any{},
		},
	}

	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "machine-reconcile-",
			Namespace:    ns.Name,
		},
		Spec: clusterv1.ClusterSpec{
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: builder.ControlPlaneGroupVersion.Group,
				Kind:     builder.GenericControlPlaneKind,
				Name:     "cp1",
			},
		},
	}

	g.Expect(env.Create(ctx, testCluster)).To(Succeed())
	g.Expect(env.CreateKubeconfigSecret(ctx, testCluster)).To(Succeed())
	// Set InfrastructureReady to true so ClusterCache creates the clusterAccessor.
	testClusterOriginal := client.MergeFrom(testCluster.DeepCopy())
	testCluster.Status.Initialization.InfrastructureProvisioned = new(true)
	g.Expect(env.Status().Patch(ctx, testCluster, testClusterOriginal)).To(Succeed())

	g.Expect(env.Create(ctx, infraMachine)).To(Succeed())
	g.Expect(env.Create(ctx, defaultBootstrap)).To(Succeed())

	defer func(do ...client.Object) {
		g.Expect(env.Cleanup(ctx, do...)).To(Succeed())
	}(ns, testCluster, defaultBootstrap)

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "machine-created-",
			Namespace:    ns.Name,
			Finalizers:   []string{clusterv1.MachineFinalizer},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: testCluster.Name,
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config1",
			},
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: clusterv1.GroupVersionBootstrap.Group,
					Kind:     "GenericBootstrapConfig",
					Name:     "bootstrap-config-machinereconcile",
				},
			},
		},
		Status: clusterv1.MachineStatus{
			NodeRef: clusterv1.MachineNodeReference{
				Name: "test",
			},
		},
	}
	g.Expect(env.Create(ctx, machine)).To(Succeed())

	key := client.ObjectKey{Name: machine.Name, Namespace: machine.Namespace}

	// Wait for reconciliation to happen when infra and bootstrap objects are not ready.
	g.Eventually(func() bool {
		if err := env.Get(ctx, key, machine); err != nil {
			return false
		}
		return len(machine.Finalizers) > 0
	}, timeout).Should(BeTrue())

	// Set bootstrap ready.
	bootstrapPatch := client.MergeFrom(defaultBootstrap.DeepCopy())
	g.Expect(unstructured.SetNestedField(defaultBootstrap.Object, true, "status", "initialization", "dataSecretCreated")).To(Succeed())
	g.Expect(env.Status().Patch(ctx, defaultBootstrap, bootstrapPatch)).To(Succeed())

	// Set infrastructure ready.
	infraMachinePatch := client.MergeFrom(infraMachine.DeepCopy())
	g.Expect(unstructured.SetNestedField(infraMachine.Object, true, "status", "initialization", "provisioned")).To(Succeed())
	g.Expect(env.Status().Patch(ctx, infraMachine, infraMachinePatch)).To(Succeed())

	// Wait for Machine Ready Condition to become True.
	g.Eventually(func() bool {
		if err := env.Get(ctx, key, machine); err != nil {
			return false
		}
		if !conditions.Has(machine, clusterv1.MachineInfrastructureReadyCondition) {
			return false
		}
		readyCondition := conditions.Get(machine, clusterv1.MachineInfrastructureReadyCondition)
		return readyCondition.Status == metav1.ConditionTrue
	}, timeout).Should(BeTrue())

	g.Expect(env.Delete(ctx, machine)).To(Succeed())
	// Wait for Machine to be deleted.
	g.Eventually(func() bool {
		if err := env.Get(ctx, key, machine); err != nil {
			if apierrors.IsNotFound(err) {
				return true
			}
		}
		return false
	}, timeout).Should(BeTrue())

	// Check if Machine deletion successfully deleted infrastructure external reference.
	keyInfra := client.ObjectKey{Name: infraMachine.GetName(), Namespace: infraMachine.GetNamespace()}
	g.Eventually(func() bool {
		if err := env.Get(ctx, keyInfra, infraMachine); err != nil {
			if apierrors.IsNotFound(err) {
				return true
			}
		}
		return false
	}, timeout).Should(BeTrue())

	// Check if Machine deletion successfully deleted bootstrap external reference.
	keyBootstrap := client.ObjectKey{Name: defaultBootstrap.GetName(), Namespace: defaultBootstrap.GetNamespace()}
	g.Eventually(func() bool {
		if err := env.Get(ctx, keyBootstrap, defaultBootstrap); err != nil {
			if apierrors.IsNotFound(err) {
				return true
			}
		}
		return false
	}, timeout).Should(BeTrue())
}

func TestMachineFinalizer(t *testing.T) {
	bootstrapData := "some valid data"
	clusterCorrectMeta := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "valid-cluster",
			Namespace: metav1.NamespaceDefault,
		},
	}

	machineValidCluster := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine1",
			Namespace: metav1.NamespaceDefault,
		},
		Spec: clusterv1.MachineSpec{
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: &bootstrapData,
			},
			ClusterName: "valid-cluster",
		},
	}

	machineWithFinalizer := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "machine2",
			Namespace:  metav1.NamespaceDefault,
			Finalizers: []string{"some-other-finalizer"},
		},
		Spec: clusterv1.MachineSpec{
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: &bootstrapData,
			},
			ClusterName: "valid-cluster",
		},
	}

	testCases := []struct {
		name               string
		request            reconcile.Request
		m                  *clusterv1.Machine
		expectedFinalizers []string
	}{
		{
			name: "should add a machine finalizer to the machine if it doesn't have one",
			request: reconcile.Request{
				NamespacedName: util.ObjectKey(machineValidCluster),
			},
			m:                  machineValidCluster,
			expectedFinalizers: []string{clusterv1.MachineFinalizer},
		},
		{
			name: "should append the machine finalizer to the machine if it already has a finalizer",
			request: reconcile.Request{
				NamespacedName: util.ObjectKey(machineWithFinalizer),
			},
			m:                  machineWithFinalizer,
			expectedFinalizers: []string{"some-other-finalizer", clusterv1.MachineFinalizer},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			c := fake.NewClientBuilder().WithObjects(
				clusterCorrectMeta,
				machineValidCluster,
				machineWithFinalizer,
			).Build()
			mr := &Reconciler{
				Client: c,
			}

			_, _ = mr.Reconcile(ctx, tc.request)

			key := client.ObjectKey{Namespace: tc.m.Namespace, Name: tc.m.Name}
			var actual clusterv1.Machine
			if len(tc.expectedFinalizers) > 0 {
				g.Expect(mr.Client.Get(ctx, key, &actual)).To(Succeed())
				g.Expect(actual.Finalizers).ToNot(BeEmpty())
				g.Expect(actual.Finalizers).To(Equal(tc.expectedFinalizers))
			} else {
				g.Expect(actual.Finalizers).To(BeEmpty())
			}
		})
	}
}

func TestMachineOwnerReference(t *testing.T) {
	bootstrapData := "some valid data"
	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceDefault, Name: "test-cluster"},
	}

	machineInvalidCluster := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine1",
			Namespace: metav1.NamespaceDefault,
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "invalid",
		},
	}

	machineValidCluster := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine2",
			Namespace: metav1.NamespaceDefault,
		},
		Spec: clusterv1.MachineSpec{
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: &bootstrapData,
			},
			ClusterName: "test-cluster",
		},
		Status: clusterv1.MachineStatus{
			Conditions: []metav1.Condition{{
				Type:   clusterv1.PausedCondition,
				Status: metav1.ConditionFalse,
				Reason: clusterv1.NotPausedReason,
			}},
		},
	}

	machineValidMachine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine3",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: "valid-cluster",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: clusterv1.GroupVersion.String(),
					Kind:       "MachineSet",
					Name:       "valid-machineset",
					Controller: new(true),
				},
			},
		},
		Spec: clusterv1.MachineSpec{
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: &bootstrapData,
			},
			ClusterName: "test-cluster",
		},
		Status: clusterv1.MachineStatus{
			Conditions: []metav1.Condition{{
				Type:   clusterv1.PausedCondition,
				Status: metav1.ConditionFalse,
				Reason: clusterv1.NotPausedReason,
			}},
		},
	}

	machineValidControlled := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine4",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel:         "valid-cluster",
				clusterv1.MachineControlPlaneLabel: "",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "test.group",
					Kind:       "KubeadmControlPlane",
					Name:       "valid-controlplane",
					Controller: new(true),
				},
			},
		},
		Spec: clusterv1.MachineSpec{
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: &bootstrapData,
			},
			ClusterName: "test-cluster",
		},
	}

	testCases := []struct {
		name       string
		request    reconcile.Request
		m          *clusterv1.Machine
		expectedOR []metav1.OwnerReference
	}{
		{
			name: "should add owner reference to machine referencing a cluster with correct type meta",
			request: reconcile.Request{
				NamespacedName: util.ObjectKey(machineValidCluster),
			},
			m: machineValidCluster,
			expectedOR: []metav1.OwnerReference{
				{
					APIVersion: clusterv1.GroupVersion.String(),
					Kind:       "Cluster",
					Name:       testCluster.Name,
					UID:        testCluster.UID,
				},
			},
		},
		{
			name: "should not add cluster owner reference if machine is owned by a machine set",
			request: reconcile.Request{
				NamespacedName: util.ObjectKey(machineValidMachine),
			},
			m: machineValidMachine,
			expectedOR: []metav1.OwnerReference{
				{
					APIVersion: clusterv1.GroupVersion.String(),
					Kind:       "MachineSet",
					Name:       "valid-machineset",
					Controller: new(true),
				},
			},
		},
		{
			name: "should not add cluster owner reference if machine has a controller owner",
			request: reconcile.Request{
				NamespacedName: util.ObjectKey(machineValidControlled),
			},
			m: machineValidControlled,
			expectedOR: []metav1.OwnerReference{
				{
					APIVersion: "test.group",
					Kind:       "KubeadmControlPlane",
					Name:       "valid-controlplane",
					Controller: new(true),
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			c := fake.NewClientBuilder().WithObjects(
				testCluster,
				machineInvalidCluster,
				machineValidCluster,
				machineValidMachine,
				machineValidControlled,
			).WithStatusSubresource(&clusterv1.Machine{}).Build()
			mr := &Reconciler{
				Client:       c,
				APIReader:    c,
				DynamicCache: dynamiccache.NewFakeDynamicCache(c, setup.DynamicCacheOptions()),
				ClusterCache: clustercache.NewFakeClusterCache(c, client.ObjectKeyFromObject(testCluster)),
			}

			key := client.ObjectKey{Namespace: tc.m.Namespace, Name: tc.m.Name}
			var actual clusterv1.Machine

			// this first requeue is to add finalizer
			result, err := mr.Reconcile(ctx, tc.request)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(BeComparableTo(ctrl.Result{}))
			g.Expect(mr.Client.Get(ctx, key, &actual)).To(Succeed())
			g.Expect(actual.Finalizers).To(ContainElement(clusterv1.MachineFinalizer))

			_, _ = mr.Reconcile(ctx, tc.request)

			if len(tc.expectedOR) > 0 {
				g.Expect(mr.Client.Get(ctx, key, &actual)).To(Succeed())
				g.Expect(actual.OwnerReferences).To(BeComparableTo(tc.expectedOR))
			} else {
				g.Expect(actual.OwnerReferences).To(BeEmpty())
			}
		})
	}
}

func TestReconcileRequest(t *testing.T) {
	infraConfig := unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericInfrastructureMachine",
			"apiVersion": clusterv1.GroupVersionInfrastructure.String(),
			"metadata": map[string]any{
				"name":      "infra-config1",
				"namespace": metav1.NamespaceDefault,
			},
			"spec": map[string]any{
				"providerID": "test://id-1",
			},
			"status": map[string]any{
				"ready": true,
				"addresses": []any{
					map[string]any{
						"type":    "InternalIP",
						"address": "10.0.0.1",
					},
				},
			},
		},
	}

	testCluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: metav1.NamespaceDefault,
		},
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: corev1.NodeSpec{ProviderID: "test://id-1"},
	}

	type expected struct {
		result reconcile.Result
		err    bool
	}
	testCases := []struct {
		name     string
		machine  clusterv1.Machine
		expected expected
	}{
		{
			name: "Machine should be created",
			machine: clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "created",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: clusterv1.GroupVersionInfrastructure.Group,
						Kind:     "GenericInfrastructureMachine",
						Name:     "infra-config1",
					},
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					NodeRef: clusterv1.MachineNodeReference{
						Name: "test",
					},
					ObservedGeneration: 1,
				},
			},
			expected: expected{
				result: reconcile.Result{},
				err:    false,
			},
		},
		{
			name: "Machine should be updated",
			machine: clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "updated",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: clusterv1.GroupVersionInfrastructure.Group,
						Kind:     "GenericInfrastructureMachine",
						Name:     "infra-config1",
					},
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					NodeRef: clusterv1.MachineNodeReference{
						Name: "test",
					},
					ObservedGeneration: 1,
				},
			},
			expected: expected{
				result: reconcile.Result{},
				err:    false,
			},
		},
		{
			name: "Machine should be deleted",
			machine: clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "deleted",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						clusterv1.MachineControlPlaneLabel: "",
					},
					Finalizers:        []string{clusterv1.MachineFinalizer},
					DeletionTimestamp: new(metav1.Now()),
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: clusterv1.GroupVersionInfrastructure.Group,
						Kind:     "GenericInfrastructureMachine",
						Name:     "infra-config1",
					},
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
			},
			expected: expected{
				result: reconcile.Result{},
				err:    false,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			clientFake := fake.NewClientBuilder().WithObjects(
				node,
				&testCluster,
				&tc.machine,
				builder.GenericInfrastructureMachineCRD.DeepCopy(),
				&infraConfig,
			).WithStatusSubresource(&clusterv1.Machine{}).WithIndex(&corev1.Node{}, index.NodeProviderIDField, index.NodeByProviderID).Build()

			r := &Reconciler{
				Client:       clientFake,
				ClusterCache: clustercache.NewFakeClusterCache(clientFake, client.ObjectKey{Name: testCluster.Name, Namespace: testCluster.Namespace}),
				recorder:     record.NewFakeRecorder(10),
				DynamicCache: dynamiccache.NewFakeDynamicCache(clientFake, setup.DynamicCacheOptions()),
			}

			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: util.ObjectKey(&tc.machine)})
			if tc.expected.err {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			g.Expect(result).To(BeComparableTo(tc.expected.result))
		})
	}
}

func TestMachineV1Beta1Conditions(t *testing.T) {
	g := NewWithT(t)

	infraConfig := func(provisioned bool) *unstructured.Unstructured {
		return &unstructured.Unstructured{
			Object: map[string]any{
				"kind":       "GenericInfrastructureMachine",
				"apiVersion": clusterv1.GroupVersionInfrastructure.String(),
				"metadata": map[string]any{
					"name":      "infra-config1",
					"namespace": metav1.NamespaceDefault,
				},
				"spec": map[string]any{
					"providerID": "test://id-1",
				},
				"status": map[string]any{
					"initialization": map[string]any{
						"provisioned": provisioned,
					},
					"addresses": []any{
						map[string]any{
							"type":    "InternalIP",
							"address": "10.0.0.1",
						},
					},
				},
			},
		}
	}

	boostrapConfig := func(dataSecretCreated bool) *unstructured.Unstructured {
		status := map[string]any{
			"initialization": map[string]any{
				"dataSecretCreated": dataSecretCreated,
			},
		}
		if dataSecretCreated {
			status["dataSecretName"] = "data"
		}
		return &unstructured.Unstructured{
			Object: map[string]any{
				"kind":       "GenericBootstrapConfig",
				"apiVersion": clusterv1.GroupVersionBootstrap.String(),
				"metadata": map[string]any{
					"name":      "bootstrap-config1",
					"namespace": metav1.NamespaceDefault,
				},
				"status": status,
			},
		}
	}

	testCluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: metav1.NamespaceDefault,
		},
		Status: clusterv1.ClusterStatus{
			Initialization: clusterv1.ClusterInitializationStatus{
				InfrastructureProvisioned: new(true),
			},
			Conditions: []metav1.Condition{
				{
					Type:   clusterv1.ClusterControlPlaneInitializedCondition,
					Status: metav1.ConditionTrue,
				},
			},
		},
	}

	machine := clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "blah",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.MachineControlPlaneLabel: "",
			},
			Finalizers: []string{clusterv1.MachineFinalizer},
		},
		Spec: clusterv1.MachineSpec{
			ProviderID:  "test://id-1",
			ClusterName: "test-cluster",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config1",
			},
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: clusterv1.GroupVersionBootstrap.Group,
					Kind:     "GenericBootstrapConfig",
					Name:     "bootstrap-config1",
				},
			},
		},
		Status: clusterv1.MachineStatus{
			NodeRef: clusterv1.MachineNodeReference{
				Name: "test",
			},
			ObservedGeneration: 1,
			Conditions: []metav1.Condition{{
				Type:   clusterv1.PausedCondition,
				Status: metav1.ConditionFalse,
				Reason: clusterv1.NotPausedReason,
			}},
		},
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: corev1.NodeSpec{ProviderID: "test://id-1"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
				{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse},
				{Type: corev1.NodePIDPressure, Status: corev1.ConditionFalse},
			},
		},
	}

	testcases := []struct {
		name                       string
		infraProvisioned           bool
		bootstrapDataSecretCreated bool
		beforeFunc                 func(bootstrap, infra *unstructured.Unstructured, m *clusterv1.Machine)
		additionalObjects          []client.Object
		conditionsToAssert         []metav1.Condition
		v1beta1ConditionsToAssert  []*clusterv1.Condition
		wantErr                    bool
	}{
		{
			name:                       "all conditions true",
			infraProvisioned:           true,
			bootstrapDataSecretCreated: true,
			beforeFunc: func(_, _ *unstructured.Unstructured, m *clusterv1.Machine) {
				// since these conditions are set by an external controller
				v1beta1conditions.MarkTrue(m, clusterv1.MachineHealthCheckSucceededV1Beta1Condition)
				v1beta1conditions.MarkTrue(m, clusterv1.MachineOwnerRemediatedV1Beta1Condition)
			},
			conditionsToAssert: []metav1.Condition{
				{Type: clusterv1.MachineReadyCondition, Status: metav1.ConditionTrue, Reason: clusterv1.MachineReadyReason, Message: ""},
				{Type: clusterv1.MachineBootstrapConfigReadyCondition, Status: metav1.ConditionTrue, Reason: clusterv1.MachineBootstrapConfigReadyReason, Message: ""},
				{Type: clusterv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue, Reason: clusterv1.MachineInfrastructureReadyReason, Message: ""},
			},
			v1beta1ConditionsToAssert: []*clusterv1.Condition{
				v1beta1conditions.TrueCondition(clusterv1.InfrastructureReadyV1Beta1Condition),
				v1beta1conditions.TrueCondition(clusterv1.BootstrapReadyV1Beta1Condition),
				v1beta1conditions.TrueCondition(clusterv1.MachineOwnerRemediatedV1Beta1Condition),
				v1beta1conditions.TrueCondition(clusterv1.MachineHealthCheckSucceededV1Beta1Condition),
				v1beta1conditions.TrueCondition(clusterv1.ReadyV1Beta1Condition),
			},
		},
		{
			name:                       "infra condition consumes reason from the infra config",
			infraProvisioned:           false,
			bootstrapDataSecretCreated: true,
			beforeFunc: func(_, infra *unstructured.Unstructured, _ *clusterv1.Machine) {
				addConditionToExternal(infra, metav1.Condition{
					Type:   "Ready",
					Status: metav1.ConditionFalse,
					Reason: "Custom reason",
				})
				addV1Beta1ConditionToExternal(infra, clusterv1.Condition{
					Type:     "Ready",
					Status:   corev1.ConditionFalse,
					Severity: clusterv1.ConditionSeverityWarning,
					Reason:   "Custom reason",
				})
			},
			conditionsToAssert: []metav1.Condition{
				{Type: clusterv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionFalse, Reason: "Custom reason", Message: ""},
			},
			v1beta1ConditionsToAssert: []*clusterv1.Condition{
				v1beta1conditions.FalseCondition(clusterv1.InfrastructureReadyV1Beta1Condition, "Custom reason", clusterv1.ConditionSeverityWarning, ""),
			},
		},
		{
			name:                       "infra condition consumes the fallback reason",
			infraProvisioned:           false,
			bootstrapDataSecretCreated: true,
			conditionsToAssert: []metav1.Condition{
				{Type: clusterv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionFalse, Reason: clusterv1.MachineInfrastructureNotReadyReason, Message: "GenericInfrastructureMachine status.initialization.provisioned is false"},
				{Type: clusterv1.MachineReadyCondition, Status: metav1.ConditionFalse, Reason: clusterv1.MachineNotReadyReason, Message: "* InfrastructureReady: GenericInfrastructureMachine status.initialization.provisioned is false"},
			},
			v1beta1ConditionsToAssert: []*clusterv1.Condition{
				v1beta1conditions.FalseCondition(clusterv1.InfrastructureReadyV1Beta1Condition, clusterv1.WaitingForInfrastructureFallbackV1Beta1Reason, clusterv1.ConditionSeverityInfo, ""),
				v1beta1conditions.FalseCondition(clusterv1.ReadyV1Beta1Condition, clusterv1.WaitingForInfrastructureFallbackV1Beta1Reason, clusterv1.ConditionSeverityInfo, ""),
			},
		},
		{
			name:                       "bootstrap condition consumes reason from the bootstrap config",
			infraProvisioned:           true,
			bootstrapDataSecretCreated: false,
			beforeFunc: func(bootstrap, _ *unstructured.Unstructured, _ *clusterv1.Machine) {
				addConditionToExternal(bootstrap, metav1.Condition{
					Type:   "Ready",
					Status: metav1.ConditionFalse,
					Reason: "Custom reason",
				})
				addV1Beta1ConditionToExternal(bootstrap, clusterv1.Condition{
					Type:     "Ready",
					Status:   corev1.ConditionFalse,
					Severity: clusterv1.ConditionSeverityWarning,
					Reason:   "Custom reason",
				})
			},
			conditionsToAssert: []metav1.Condition{
				{Type: clusterv1.MachineBootstrapConfigReadyCondition, Status: metav1.ConditionFalse, Reason: "Custom reason", Message: ""},
			},
			v1beta1ConditionsToAssert: []*clusterv1.Condition{
				v1beta1conditions.FalseCondition(clusterv1.BootstrapReadyV1Beta1Condition, "Custom reason", clusterv1.ConditionSeverityWarning, ""),
			},
		},
		{
			name:                       "bootstrap condition consumes the fallback reason",
			infraProvisioned:           true,
			bootstrapDataSecretCreated: false,
			conditionsToAssert: []metav1.Condition{
				{Type: clusterv1.MachineBootstrapConfigReadyCondition, Status: metav1.ConditionFalse, Reason: clusterv1.MachineBootstrapConfigNotReadyReason, Message: "GenericBootstrapConfig status.initialization.dataSecretCreated is false"},
				{Type: clusterv1.MachineReadyCondition, Status: metav1.ConditionFalse, Reason: clusterv1.MachineNotReadyReason, Message: "* BootstrapConfigReady: GenericBootstrapConfig status.initialization.dataSecretCreated is false"},
			},
			v1beta1ConditionsToAssert: []*clusterv1.Condition{
				v1beta1conditions.FalseCondition(clusterv1.BootstrapReadyV1Beta1Condition, clusterv1.WaitingForDataSecretFallbackV1Beta1Reason, clusterv1.ConditionSeverityInfo, ""),
				v1beta1conditions.FalseCondition(clusterv1.ReadyV1Beta1Condition, clusterv1.WaitingForDataSecretFallbackV1Beta1Reason, clusterv1.ConditionSeverityInfo, ""),
			},
		},
		// Assert summary conditions
		// infra condition takes precedence over bootstrap condition in generating summary
		{
			name:                       "ready condition summary use a generic reason in case of multiple issues",
			infraProvisioned:           false,
			bootstrapDataSecretCreated: false,
			conditionsToAssert: []metav1.Condition{
				{Type: clusterv1.MachineReadyCondition, Status: metav1.ConditionFalse, Reason: clusterv1.MachineNotReadyReason, Message: "* BootstrapConfigReady: GenericBootstrapConfig status.initialization.dataSecretCreated is false\n* InfrastructureReady: GenericInfrastructureMachine status.initialization.provisioned is false"},
			},
			v1beta1ConditionsToAssert: []*clusterv1.Condition{
				// in V1beta1 ready condition summary consumes reason from the infra condition
				v1beta1conditions.FalseCondition(clusterv1.ReadyV1Beta1Condition, clusterv1.WaitingForInfrastructureFallbackV1Beta1Reason, clusterv1.ConditionSeverityInfo, ""),
			},
		},
		{
			name:                       "ready condition summary consumes reason from the machine owner remediated condition",
			infraProvisioned:           true,
			bootstrapDataSecretCreated: true,
			beforeFunc: func(_, _ *unstructured.Unstructured, m *clusterv1.Machine) {
				v1beta1conditions.MarkFalse(m, clusterv1.MachineOwnerRemediatedV1Beta1Condition, clusterv1.WaitingForRemediationV1Beta1Reason, clusterv1.ConditionSeverityWarning, "MHC failed")
			},
			v1beta1ConditionsToAssert: []*clusterv1.Condition{
				v1beta1conditions.FalseCondition(clusterv1.ReadyV1Beta1Condition, clusterv1.WaitingForRemediationV1Beta1Reason, clusterv1.ConditionSeverityWarning, "MHC failed"),
			},
		},
		{
			name:                       "ready condition summary consumes reason from the MHC succeeded condition",
			infraProvisioned:           true,
			bootstrapDataSecretCreated: true,
			beforeFunc: func(_, _ *unstructured.Unstructured, m *clusterv1.Machine) {
				v1beta1conditions.MarkFalse(m, clusterv1.MachineHealthCheckSucceededV1Beta1Condition, clusterv1.NodeNotFoundV1Beta1Reason, clusterv1.ConditionSeverityWarning, "")
			},
			v1beta1ConditionsToAssert: []*clusterv1.Condition{
				v1beta1conditions.FalseCondition(clusterv1.ReadyV1Beta1Condition, clusterv1.NodeNotFoundV1Beta1Reason, clusterv1.ConditionSeverityWarning, ""),
			},
		},
		{
			name:                       "machine ready and MachineNodeHealthy unknown",
			infraProvisioned:           true,
			bootstrapDataSecretCreated: true,
			additionalObjects: []client.Object{&corev1.Node{
				// This is a duplicate node with the same providerID
				// This should lead to an error when trying to get the Node for a Machine.
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-duplicate",
				},
				Spec: corev1.NodeSpec{ProviderID: "test://id-1"},
			}},
			wantErr: true,
			conditionsToAssert: []metav1.Condition{
				{Type: clusterv1.MachineReadyCondition, Status: metav1.ConditionUnknown, Reason: clusterv1.MachineReadyUnknownReason, Message: "* NodeHealthy: Please check controller logs for errors"},
				{Type: clusterv1.MachineBootstrapConfigReadyCondition, Status: metav1.ConditionTrue, Reason: clusterv1.MachineBootstrapConfigReadyReason, Message: ""},
				{Type: clusterv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue, Reason: clusterv1.MachineInfrastructureReadyReason, Message: ""},
				{Type: clusterv1.MachineNodeHealthyCondition, Status: metav1.ConditionUnknown, Reason: clusterv1.MachineNodeInternalErrorReason, Message: "Please check controller logs for errors"},
			},
			v1beta1ConditionsToAssert: []*clusterv1.Condition{
				v1beta1conditions.TrueCondition(clusterv1.InfrastructureReadyV1Beta1Condition),
				v1beta1conditions.TrueCondition(clusterv1.BootstrapReadyV1Beta1Condition),
				v1beta1conditions.TrueCondition(clusterv1.ReadyV1Beta1Condition),
				v1beta1conditions.UnknownCondition(clusterv1.MachineNodeHealthyV1Beta1Condition, clusterv1.NodeInspectionFailedV1Beta1Reason, "Failed to get the Node for this Machine by ProviderID"),
			},
		},
		{
			name:                       "ready condition summary consumes reason from the draining succeeded condition",
			infraProvisioned:           true,
			bootstrapDataSecretCreated: true,
			beforeFunc: func(_, _ *unstructured.Unstructured, m *clusterv1.Machine) {
				v1beta1conditions.MarkFalse(m, clusterv1.DrainingSucceededV1Beta1Condition, clusterv1.DrainingFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, "")
			},
			// conditionsToAssert: in v1beta1  clusterv1.DrainingSucceededV1Beta1Condition has been merged into Deleting.
			v1beta1ConditionsToAssert: []*clusterv1.Condition{
				v1beta1conditions.FalseCondition(clusterv1.ReadyV1Beta1Condition, clusterv1.DrainingFailedV1Beta1Reason, clusterv1.ConditionSeverityWarning, ""),
			},
		},
	}

	scheme := runtime.NewScheme()
	g.Expect(apiextensionsv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(clusterv1.AddToScheme(scheme)).To(Succeed())
	scheme.AddKnownTypeWithName(builder.BootstrapGroupVersion.WithKind(builder.GenericBootstrapConfigKind), &contractv1.BootstrapConfig{})
	scheme.AddKnownTypeWithName(builder.InfrastructureGroupVersion.WithKind(builder.GenericInfrastructureMachineKind), &contractv1.InfraMachine{})

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			// setup objects
			bootstrap := boostrapConfig(tt.bootstrapDataSecretCreated)
			infra := infraConfig(tt.infraProvisioned)
			m := machine.DeepCopy()
			if tt.beforeFunc != nil {
				tt.beforeFunc(bootstrap, infra, m)
			}

			objs := []client.Object{
				&testCluster, m, node,
				builder.GenericInfrastructureMachineCRD.DeepCopy(), infra,
				builder.GenericBootstrapConfigCRD.DeepCopy(), bootstrap,
			}
			objs = append(objs, tt.additionalObjects...)

			clientFake := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
				WithIndex(&corev1.Node{}, index.NodeProviderIDField, index.NodeByProviderID).
				WithStatusSubresource(&clusterv1.Machine{}).
				Build()

			r := &Reconciler{
				Client:                      clientFake,
				recorder:                    record.NewFakeRecorder(10),
				ClusterCache:                clustercache.NewFakeClusterCache(clientFake, client.ObjectKey{Name: testCluster.Name, Namespace: testCluster.Namespace}),
				DynamicCache:                dynamiccache.NewFakeDynamicCache(clientFake, setup.DynamicCacheOptions()),
				controller:                  &fakeController{},
				predicateLog:                new(logr.New(log.NullLogSink{})),
				RemoteConditionsGracePeriod: 50 * time.Second,
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: util.ObjectKey(&machine)})
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}

			m = &clusterv1.Machine{}
			g.Expect(r.Client.Get(ctx, client.ObjectKeyFromObject(&machine), m)).To(Succeed())

			assertConditions(t, m, tt.conditionsToAssert...)
			assertV1Beta1Conditions(t, m, tt.v1beta1ConditionsToAssert...)
		})
	}
}

type fakeController struct{}

func (f fakeController) DeferNextReconcile(_ reconcile.Request, _ time.Time) {}

func (f fakeController) DeferNextReconcileForObject(_ metav1.Object, _ time.Time) {}

func (f fakeController) DeferNextReconcileUntilCacheUpToDate(_ metav1.Object, _ capicontrollerutil.GroupVersionKindType, _ string) {
}

func (f fakeController) ClearConsistencyStore(_ client.ObjectKey, _ types.UID) {}

func (f fakeController) Reconcile(_ context.Context, _ reconcile.Request) (reconcile.Result, error) {
	panic("implement me")
}

func (f fakeController) Watch(_ source.TypedSource[reconcile.Request]) error {
	return nil
}

func (f fakeController) Start(_ context.Context) error {
	panic("implement me")
}

func (f fakeController) GetLogger() logr.Logger {
	panic("implement me")
}

func TestRemoveMachineFinalizerAfterDeleteReconcile(t *testing.T) {
	g := NewWithT(t)

	dt := metav1.Now()

	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceDefault, Name: "test-cluster"},
	}

	m := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "delete123",
			Namespace:         metav1.NamespaceDefault,
			Finalizers:        []string{clusterv1.MachineFinalizer, "test"},
			DeletionTimestamp: &dt,
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "test-cluster",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config1",
			},
			Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
		},
		Status: clusterv1.MachineStatus{
			Conditions: []metav1.Condition{{
				Type:   clusterv1.PausedCondition,
				Status: metav1.ConditionFalse,
				Reason: clusterv1.NotPausedReason,
			}},
		},
	}
	key := client.ObjectKey{Namespace: m.Namespace, Name: m.Name}
	scheme := runtime.NewScheme()
	g.Expect(apiextensionsv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(clusterv1.AddToScheme(scheme)).To(Succeed())
	scheme.AddKnownTypeWithName(builder.InfrastructureGroupVersion.WithKind(builder.GenericInfrastructureMachineKind), &contractv1.InfraMachine{})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(testCluster, m, builder.GenericInfrastructureMachineCRD.DeepCopy()).WithStatusSubresource(&clusterv1.Machine{}).Build()
	mr := &Reconciler{
		Client:       c,
		ClusterCache: clustercache.NewFakeClusterCache(c, client.ObjectKeyFromObject(testCluster)),
		DynamicCache: dynamiccache.NewFakeDynamicCache(c, setup.DynamicCacheOptions()),
	}
	_, err := mr.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	g.Expect(err).ToNot(HaveOccurred())

	var actual clusterv1.Machine
	g.Expect(mr.Client.Get(ctx, key, &actual)).To(Succeed())
	g.Expect(actual.ObjectMeta.Finalizers).To(Equal([]string{"test"}))
}

func TestIsNodeDrainedAllowed(t *testing.T) {
	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceDefault, Name: "test-cluster"},
	}

	tests := []struct {
		name         string
		machine      *clusterv1.Machine
		infraMachine contractapi.InfraMachine
		expected     bool
	}{
		{
			name: "Exclude node draining annotation exists",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-machine",
					Namespace:   metav1.NamespaceDefault,
					Finalizers:  []string{clusterv1.MachineFinalizer},
					Annotations: map[string]string{clusterv1.ExcludeNodeDrainingAnnotation: "existed!!"},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     false,
		},
		{
			name: "Machine without exclude draining annotaion should drain",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName:       "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{},
					Bootstrap:         clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     true,
		},
		{
			name: "Machine without infra machine should not drain",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName:       "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{},
					Bootstrap:         clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{},
			},
			expected: false,
		},
		{
			name: "Machine with infra machine in deletion should not drain",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName:       "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{},
					Bootstrap:         clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{},
			},
			infraMachine: &contractv1.InfraMachine{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
			},
			expected: false,
		},
		{
			name: "Machine in the pre-terminate hook phase should not drain",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName:       "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{},
					Bootstrap:         clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					Deletion: &clusterv1.MachineDeletionStatus{
						WaitForPreTerminateHookStartTime: metav1.Time{Time: time.Now()},
					},
				},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     false,
		},
		{
			name: "Node draining timeout is over",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
					Deletion: clusterv1.MachineDeletionSpec{
						NodeDrainTimeoutSeconds: new(int32(60)),
					},
				},

				Status: clusterv1.MachineStatus{
					Deletion: &clusterv1.MachineDeletionStatus{
						NodeDrainStartTime: metav1.Time{Time: time.Now().Add(-(time.Second * 70)).UTC()},
					},
				},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     false,
		},
		{
			name: "Node draining timeout is not yet over",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
					Deletion: clusterv1.MachineDeletionSpec{
						NodeDrainTimeoutSeconds: new(int32(60)),
					},
				},
				Status: clusterv1.MachineStatus{
					Deletion: &clusterv1.MachineDeletionStatus{
						NodeDrainStartTime: metav1.Time{Time: time.Now().Add(-(time.Second * 30)).UTC()},
					},
				},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     true,
		},
		{
			name: "NodeDrainTimeoutSeconds option is set to its default value 0",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					Deletion: &clusterv1.MachineDeletionStatus{
						NodeDrainStartTime: metav1.Time{Time: time.Now().Add(-(time.Second * 1000)).UTC()},
					},
				},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			var objs []client.Object
			objs = append(objs, testCluster, tt.machine)

			c := fake.NewClientBuilder().WithObjects(objs...).Build()
			r := &Reconciler{
				Client: c,
			}

			got := r.isNodeDrainAllowed(tt.machine, tt.infraMachine)
			g.Expect(got).To(Equal(tt.expected))
		})
	}
}

func TestDrainNode(t *testing.T) {
	g := NewWithT(t)

	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: metav1.NamespaceDefault,
			Name:      "test-cluster",
		},
	}
	testMachine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: metav1.NamespaceDefault,
			Name:      "test-machine",
		},
	}
	nodeDrainStartTime, err := time.Parse(time.RFC3339, "2024-10-09T16:13:59Z")
	g.Expect(err).ToNot(HaveOccurred())

	tests := []struct {
		name                     string
		nodeName                 string
		node                     *corev1.Node
		pods                     []*corev1.Pod
		nodeDrainStartTime       metav1.Time
		wantV1Beta1Condition     *clusterv1.Condition
		wantResult               ctrl.Result
		wantErr                  string
		wantDeletingReason       string
		wantDeletingMessage      string
		expectDeferNextReconcile time.Duration
	}{
		{
			name:     "Node does not exist, no-op",
			nodeName: "node-does-not-exist",
		},
		{
			name:     "Node does exist, should be cordoned",
			nodeName: "node-1",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-1",
				},
			},
		},
		{
			name:     "Node does exist, should stay cordoned",
			nodeName: "node-1",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-1",
				},
				Spec: corev1.NodeSpec{
					Unschedulable: true,
				},
			},
		},
		{
			name:     "Node does exist, only Pods that don't have to be drained",
			nodeName: "node-1",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-1",
				},
				Spec: corev1.NodeSpec{
					Unschedulable: true,
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pod-1-skip-mirror-pod",
						Namespace: "test-namespace",
						Annotations: map[string]string{
							corev1.MirrorPodAnnotationKey: "some-value",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pod-4-skip-daemonset-pod",
						Namespace: "test-namespace",
						OwnerReferences: []metav1.OwnerReference{
							{
								Kind:       "DaemonSet",
								Name:       "daemonset-does-exist",
								Controller: new(true),
							},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
					},
				},
			},
		},
		{
			name:     "Node does exist, some Pods have to be drained",
			nodeName: "node-1",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-1",
				},
				Spec: corev1.NodeSpec{
					Unschedulable: true,
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pod-1-skip-mirror-pod",
						Namespace: "test-namespace",
						Annotations: map[string]string{
							corev1.MirrorPodAnnotationKey: "some-value",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pod-2-delete-running-deployment-pod",
						Namespace: "test-namespace",
						OwnerReferences: []metav1.OwnerReference{
							{
								Kind:       "Deployment",
								Controller: new(true),
							},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
					},
				},
			},
			nodeDrainStartTime: metav1.Time{Time: nodeDrainStartTime},
			wantResult:         ctrl.Result{RequeueAfter: 20 * time.Second},
			wantV1Beta1Condition: &clusterv1.Condition{
				Type:     clusterv1.DrainingSucceededV1Beta1Condition,
				Status:   corev1.ConditionFalse,
				Severity: clusterv1.ConditionSeverityInfo,
				Reason:   clusterv1.DrainingV1Beta1Reason,
				Message: `Drain not completed yet (started at 2024-10-09T16:13:59Z):
* Pod test-namespace/pod-2-delete-running-deployment-pod: deletionTimestamp set, but still not removed from the Node`,
			},
			wantDeletingReason: clusterv1.MachineDeletingDrainingNodeReason,
			wantDeletingMessage: `Drain not completed yet (started at 2024-10-09T16:13:59Z):
* Pod test-namespace/pod-2-delete-running-deployment-pod: deletionTimestamp set, but still not removed from the Node`,
			expectDeferNextReconcile: drainRetryInterval,
		},
		{
			name:     "Node does exist but is unreachable, no Pods have to be drained because they all have old deletionTimestamps",
			nodeName: "node-1",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-1",
				},
				Spec: corev1.NodeSpec{
					Unschedulable: true,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{ // unreachable.
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionUnknown,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "pod-1-skip-pod-old-deletionTimestamp",
						Namespace:         "test-namespace",
						DeletionTimestamp: &metav1.Time{Time: time.Now().Add(time.Duration(1) * time.Hour * -1)},
						Finalizers:        []string{"block-deletion"},
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			// Setting NodeName here to avoid noise in the table above.
			for i := range tt.pods {
				tt.pods[i].Spec.NodeName = tt.nodeName
			}

			// Making a copy because drainNode will modify the Machine.
			testMachine := testMachine.DeepCopy()

			var objs []client.Object
			objs = append(objs, testCluster, testMachine)
			c := fake.NewClientBuilder().
				WithObjects(objs...).
				Build()

			var remoteObjs []client.Object
			if tt.node != nil {
				remoteObjs = append(remoteObjs, tt.node)
			}
			for _, p := range tt.pods {
				remoteObjs = append(remoteObjs, p)
			}
			remoteObjs = append(remoteObjs, &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "daemonset-does-exist",
					Namespace: "test-namespace",
				},
			}, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-namespace",
					Labels: map[string]string{
						"kubernetes.io/metadata.name": "test-namespace",
					},
				},
			})
			remoteClient := fake.NewClientBuilder().
				WithIndex(&corev1.Pod{}, "spec.nodeName", podByNodeName).
				WithObjects(remoteObjs...).
				Build()

			fc := capicontrollerutil.NewFakeController()

			r := &Reconciler{
				Client:       c,
				controller:   fc,
				ClusterCache: clustercache.NewFakeClusterCache(remoteClient, client.ObjectKeyFromObject(testCluster)),
			}

			testMachine.Status.NodeRef = clusterv1.MachineNodeReference{
				Name: tt.nodeName,
			}
			// Note: reconcileDelete always sets NodeDrainStartTime before calling drainNode.
			testMachine.Status.Deletion = &clusterv1.MachineDeletionStatus{
				NodeDrainStartTime: tt.nodeDrainStartTime,
			}
			if tt.nodeDrainStartTime.IsZero() {
				testMachine.Status.Deletion.NodeDrainStartTime = metav1.Now()
			}

			s := &scope{
				cluster: testCluster,
				machine: testMachine,
			}

			res, err := r.drainNode(ctx, s)
			g.Expect(res).To(BeComparableTo(tt.wantResult))
			if tt.wantErr == "" {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(BeComparableTo(tt.wantErr))
			}

			gotCondition := v1beta1conditions.Get(testMachine, clusterv1.DrainingSucceededV1Beta1Condition)
			if tt.wantV1Beta1Condition == nil {
				g.Expect(gotCondition).To(BeNil())
			} else {
				g.Expect(gotCondition).ToNot(BeNil())
				// Cleanup for easier comparison
				gotCondition.LastTransitionTime = metav1.Time{}
				g.Expect(gotCondition).To(BeComparableTo(tt.wantV1Beta1Condition))
			}

			g.Expect(s.deletingReason).To(Equal(tt.wantDeletingReason))
			g.Expect(s.deletingMessage).To(Equal(tt.wantDeletingMessage))

			// If there is a Node it should be cordoned.
			if tt.node != nil {
				gotNode := &corev1.Node{}
				g.Expect(remoteClient.Get(ctx, client.ObjectKeyFromObject(tt.node), gotNode)).To(Succeed())
				g.Expect(gotNode.Spec.Unschedulable).To(BeTrue())
			}

			if tt.expectDeferNextReconcile == 0 {
				g.Expect(fc.Deferrals).To(BeEmpty())
			} else {
				g.Expect(fc.Deferrals).To(HaveKeyWithValue(
					reconcile.Request{NamespacedName: client.ObjectKeyFromObject(s.machine)},
					BeTemporally("~", time.Now().Add(tt.expectDeferNextReconcile), 1*time.Second)),
				)
			}
		})
	}
}

func TestDrainNode_withCaching(t *testing.T) {
	g := NewWithT(t)

	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: metav1.NamespaceDefault,
			Name:      "test-cluster",
		},
	}
	nodeDrainStartTime, err := time.Parse(time.RFC3339, "2024-10-09T16:13:59Z")
	g.Expect(err).ToNot(HaveOccurred())
	testMachine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: metav1.NamespaceDefault,
			Name:      "test-machine",
		},
		Status: clusterv1.MachineStatus{
			NodeRef: clusterv1.MachineNodeReference{
				Name: "node-1",
			},
			Deletion: &clusterv1.MachineDeletionStatus{
				NodeDrainStartTime: metav1.Time{Time: nodeDrainStartTime},
			},
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
		},
		Spec: corev1.NodeSpec{
			Unschedulable: true,
		},
	}

	pods := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod-delete-running-deployment-pod",
				Namespace: "test-namespace",
				Finalizers: []string{
					// Add a finalizer so the Pod doesn't go away after eviction.
					"cluster.x-k8s.io/block",
				},
				OwnerReferences: []metav1.OwnerReference{
					{
						Kind:       "Deployment",
						Controller: new(true),
					},
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "node-1",
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-namespace",
			Labels: map[string]string{
				"kubernetes.io/metadata.name": "test-namespace",
			},
		},
	}

	var objs []client.Object
	objs = append(objs, testCluster, testMachine)
	c := fake.NewClientBuilder().
		WithObjects(objs...).
		Build()

	remoteObjs := []client.Object{node, ns}
	for _, p := range pods {
		remoteObjs = append(remoteObjs, p)
	}
	remoteClient := fake.NewClientBuilder().
		WithIndex(&corev1.Pod{}, "spec.nodeName", podByNodeName).
		WithObjects(remoteObjs...).
		Build()

	fc := capicontrollerutil.NewFakeController()

	r := &Reconciler{
		Client:       c,
		ClusterCache: clustercache.NewFakeClusterCache(remoteClient, client.ObjectKeyFromObject(testCluster)),
		controller:   fc,
	}

	s := &scope{
		cluster: testCluster,
		machine: testMachine,
	}

	// The first reconcile will cordon the Node, evict the one Pod running on the Node and then requeue.
	res, err := r.drainNode(ctx, s)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(res).To(BeComparableTo(ctrl.Result{RequeueAfter: drainRetryInterval}))
	// Condition should report the one Pod that has been evicted.
	gotCondition := v1beta1conditions.Get(testMachine, clusterv1.DrainingSucceededV1Beta1Condition)
	g.Expect(gotCondition).ToNot(BeNil())
	// Cleanup for easier comparison
	gotCondition.LastTransitionTime = metav1.Time{}
	g.Expect(gotCondition).To(BeComparableTo(&clusterv1.Condition{
		Type:     clusterv1.DrainingSucceededV1Beta1Condition,
		Status:   corev1.ConditionFalse,
		Severity: clusterv1.ConditionSeverityInfo,
		Reason:   clusterv1.DrainingV1Beta1Reason,
		Message: `Drain not completed yet (started at 2024-10-09T16:13:59Z):
* Pod test-namespace/pod-delete-running-deployment-pod: deletionTimestamp set, but still not removed from the Node`,
	}))
	g.Expect(s.deletingReason).To(Equal(clusterv1.MachineDeletingDrainingNodeReason))
	g.Expect(s.deletingMessage).To(Equal(`Drain not completed yet (started at 2024-10-09T16:13:59Z):
* Pod test-namespace/pod-delete-running-deployment-pod: deletionTimestamp set, but still not removed from the Node`))

	// Node should be cordoned.
	gotNode := &corev1.Node{}
	g.Expect(remoteClient.Get(ctx, client.ObjectKeyFromObject(node), gotNode)).To(Succeed())
	g.Expect(gotNode.Spec.Unschedulable).To(BeTrue())

	// Drain cache should have an entry for the Machine
	g.Expect(fc.Deferrals).To(HaveKeyWithValue(
		reconcile.Request{NamespacedName: client.ObjectKeyFromObject(s.machine)},
		BeTemporally("~", time.Now().Add(drainRetryInterval), 1*time.Second)),
	)
}

func TestIsNodeVolumeDetachingAllowed(t *testing.T) {
	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceDefault, Name: "test-cluster"},
	}

	tests := []struct {
		name         string
		machine      *clusterv1.Machine
		infraMachine contractapi.InfraMachine
		expected     bool
	}{
		{
			name: "Exclude wait node volume detaching annotation exists",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-machine",
					Namespace:   metav1.NamespaceDefault,
					Finalizers:  []string{clusterv1.MachineFinalizer},
					Annotations: map[string]string{clusterv1.ExcludeWaitForNodeVolumeDetachAnnotation: "existed!!"},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     false,
		},
		{
			name: "Machine without volume detaching annotaion should detach",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName:       "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{},
					Bootstrap:         clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     true,
		},
		{
			name: "Machine in the pre-terminate hook phase should not detach",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName:       "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{},
					Bootstrap:         clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					Deletion: &clusterv1.MachineDeletionStatus{
						WaitForPreTerminateHookStartTime: metav1.Time{Time: time.Now()},
					},
				},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     false,
		},
		{
			name: "Machine without infra machine should not detach",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName:       "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{},
					Bootstrap:         clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{},
			},
			expected: false,
		},
		{
			name: "Machine with infra machine in deletion should not detach",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName:       "test-cluster",
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{},
					Bootstrap:         clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{},
			},
			infraMachine: &contractv1.InfraMachine{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
			},
			expected: false,
		},
		{
			name: "Volume detach timeout is over",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
					Deletion: clusterv1.MachineDeletionSpec{
						NodeVolumeDetachTimeoutSeconds: new(int32(30)),
					},
				},

				Status: clusterv1.MachineStatus{
					Deletion: &clusterv1.MachineDeletionStatus{
						WaitForNodeVolumeDetachStartTime: metav1.Time{Time: time.Now().Add(-(time.Second * 60)).UTC()},
					},
				},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     false,
		},
		{
			name: "Volume detach timeout is not yet over",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
					Deletion: clusterv1.MachineDeletionSpec{
						NodeVolumeDetachTimeoutSeconds: new(int32(60)),
					},
				},
				Status: clusterv1.MachineStatus{
					Deletion: &clusterv1.MachineDeletionStatus{
						WaitForNodeVolumeDetachStartTime: metav1.Time{Time: time.Now().Add(-(time.Second * 30)).UTC()},
					},
				},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     true,
		},
		{
			name: "Volume detach timeout option is set to it's default value 0",
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-machine",
					Namespace:  metav1.NamespaceDefault,
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					Deletion: &clusterv1.MachineDeletionStatus{
						WaitForNodeVolumeDetachStartTime: metav1.Time{Time: time.Now().Add(-(time.Second * 1000)).UTC()},
					},
				},
			},
			infraMachine: &contractv1.InfraMachine{},
			expected:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			var objs []client.Object
			objs = append(objs, testCluster, tt.machine)

			c := fake.NewClientBuilder().WithObjects(objs...).Build()
			r := &Reconciler{
				Client: c,
			}

			got := r.isNodeVolumeDetachingAllowed(tt.machine, tt.infraMachine)
			g.Expect(got).To(Equal(tt.expected))
		})
	}
}

func TestShouldWaitForNodeVolumes(t *testing.T) {
	g := NewWithT(t)

	waitForNodeVolumeDetachStartTime, err := time.Parse(time.RFC3339, "2024-10-09T16:13:59Z")
	g.Expect(err).ToNot(HaveOccurred())

	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceDefault, Name: "test-cluster"},
	}

	nodeName := "test-node"

	persistentVolume := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-pv",
		},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{
				Kind:      "PersistentVolumeClaim",
				Namespace: "default",
				Name:      "test-pvc",
			},
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					VolumeHandle: "foo",
					Driver:       "dummy",
				},
			},
		},
	}

	persistentVolumeWithoutClaim := persistentVolume.DeepCopy()
	persistentVolumeWithoutClaim.Spec.ClaimRef.Kind = "NotAPVC"

	volumeAttachment := &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-va",
		},
		Spec: storagev1.VolumeAttachmentSpec{
			NodeName: nodeName,
			Source: storagev1.VolumeAttachmentSource{
				PersistentVolumeName: &persistentVolume.Name,
			},
		},
		Status: storagev1.VolumeAttachmentStatus{
			Attached: true,
		},
	}
	testMachine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: metav1.NamespaceDefault,
		},
		Status: clusterv1.MachineStatus{
			Deletion: &clusterv1.MachineDeletionStatus{
				WaitForNodeVolumeDetachStartTime: metav1.Time{Time: waitForNodeVolumeDetachStartTime},
			},
		},
	}

	attachedVolumes := []corev1.AttachedVolume{
		{
			Name:       corev1.UniqueVolumeName(fmt.Sprintf("kubernetes.io/csi/%s^%s", persistentVolume.Spec.CSI.Driver, persistentVolume.Spec.CSI.VolumeHandle)),
			DevicePath: "test-path",
		},
	}

	tests := []struct {
		name                     string
		node                     *corev1.Node
		remoteObjects            []client.Object
		expected                 ctrl.Result
		expectedDeletingReason   string
		expectedDeletingMessage  string
		expectDeferNextReconcile time.Duration
	}{
		{
			name: "Node has volumes attached according to node status",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
					VolumesAttached: attachedVolumes,
				},
			},
			remoteObjects: []client.Object{
				persistentVolume,
			},
			expected:               ctrl.Result{RequeueAfter: waitForVolumeDetachRetryInterval},
			expectedDeletingReason: clusterv1.MachineDeletingWaitingForVolumeDetachReason,
			expectedDeletingMessage: `Waiting for Node volumes to be detached (started at 2024-10-09T16:13:59Z):
* PersistentVolumeClaims: default/test-pvc`,
			expectDeferNextReconcile: waitForVolumeDetachRetryInterval,
		},
		{
			name: "Node has volumes attached according to node status but the pv does not reference a PersistentVolumeClaim",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
					VolumesAttached: attachedVolumes,
				},
			},
			remoteObjects: []client.Object{
				persistentVolumeWithoutClaim,
			},
			expected:               ctrl.Result{RequeueAfter: waitForVolumeDetachRetryInterval},
			expectedDeletingReason: clusterv1.MachineDeletingWaitingForVolumeDetachReason,
			expectedDeletingMessage: `Waiting for Node volumes to be detached (started at 2024-10-09T16:13:59Z):
* PersistentVolumes without a .spec.claimRef to a PersistentVolumeClaim: test-pv`,
			expectDeferNextReconcile: waitForVolumeDetachRetryInterval,
		},
		{
			name: "Node has volumes attached according to node status but without a pv",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
					VolumesAttached: attachedVolumes,
				},
			},
			remoteObjects:          []client.Object{},
			expected:               ctrl.Result{RequeueAfter: waitForVolumeDetachRetryInterval},
			expectedDeletingReason: clusterv1.MachineDeletingWaitingForVolumeDetachReason,
			expectedDeletingMessage: `Waiting for Node volumes to be detached (started at 2024-10-09T16:13:59Z):
* Node with .status.volumesAttached entries not matching a PersistentVolume: kubernetes.io/csi/dummy^foo`,
			expectDeferNextReconcile: waitForVolumeDetachRetryInterval,
		},
		{
			name: "Node has volumes attached according to node status but its from a daemonset pod which gets ignored",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
					VolumesAttached: attachedVolumes,
				},
			},
			remoteObjects: []client.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod",
						Namespace: "default",
						OwnerReferences: []metav1.OwnerReference{
							{
								Kind:       appsv1.SchemeGroupVersion.WithKind("DaemonSet").Kind,
								Name:       "test-ds",
								Controller: new(true),
							},
						},
					},
					Spec: corev1.PodSpec{
						NodeName: nodeName,
						Volumes: []corev1.Volume{
							{
								Name: "test-pvc",
								VolumeSource: corev1.VolumeSource{
									PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
										ClaimName: "test-pvc",
									},
								},
							},
						},
					},
				},
				&appsv1.DaemonSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-ds",
						Namespace: "default",
					},
				},
				persistentVolume,
			},
			expected: ctrl.Result{},
		},
		{
			name: "Node has volumes attached according to volumeattachments",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			remoteObjects: []client.Object{
				volumeAttachment,
				persistentVolume,
			},
			expected:               ctrl.Result{RequeueAfter: waitForVolumeDetachRetryInterval},
			expectedDeletingReason: clusterv1.MachineDeletingWaitingForVolumeDetachReason,
			expectedDeletingMessage: `Waiting for Node volumes to be detached (started at 2024-10-09T16:13:59Z):
* PersistentVolumeClaims: default/test-pvc`,
			expectDeferNextReconcile: waitForVolumeDetachRetryInterval,
		},
		{
			name: "Node has volumes attached according to volumeattachments but without a pv",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			remoteObjects: []client.Object{
				volumeAttachment,
			},
			expected:               ctrl.Result{RequeueAfter: waitForVolumeDetachRetryInterval},
			expectedDeletingReason: clusterv1.MachineDeletingWaitingForVolumeDetachReason,
			expectedDeletingMessage: `Waiting for Node volumes to be detached (started at 2024-10-09T16:13:59Z):
* VolumeAttachment with .spec.source.persistentVolumeName not matching a PersistentVolume: test-pv`,
			expectDeferNextReconcile: waitForVolumeDetachRetryInterval,
		},
		{
			name: "Node has volumes attached according to volumeattachments but its from a daemonset pod which gets ignored",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			remoteObjects: []client.Object{
				volumeAttachment,
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod",
						Namespace: "default",
						OwnerReferences: []metav1.OwnerReference{
							{
								Kind:       appsv1.SchemeGroupVersion.WithKind("DaemonSet").Kind,
								Name:       "test-ds",
								Controller: new(true),
							},
						},
					},
					Spec: corev1.PodSpec{
						NodeName: nodeName,
						Volumes: []corev1.Volume{
							{
								Name: "test-pvc",
								VolumeSource: corev1.VolumeSource{
									PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
										ClaimName: "test-pvc",
									},
								},
							},
						},
					},
				},
				&appsv1.DaemonSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-ds",
						Namespace: "default",
					},
				},
				persistentVolume,
			},
			expected: ctrl.Result{},
		},
		{
			name: "Node has volumes attached from a Pod which is in deletion",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
					VolumesAttached: attachedVolumes,
				},
			},
			remoteObjects: []client.Object{
				volumeAttachment,
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "test-pod",
						Namespace:         "default",
						DeletionTimestamp: new(metav1.NewTime(time.Now().Add(time.Hour * 24 * -1))),
						Finalizers: []string{
							"prevent-removal",
						},
					},
					Spec: corev1.PodSpec{
						NodeName: nodeName,
						Volumes: []corev1.Volume{
							{
								Name: "test-pvc",
								VolumeSource: corev1.VolumeSource{
									PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
										ClaimName: "test-pvc",
									},
								},
							},
						},
					},
				},
				persistentVolume,
			},
			expected:               ctrl.Result{RequeueAfter: waitForVolumeDetachRetryInterval},
			expectedDeletingReason: clusterv1.MachineDeletingWaitingForVolumeDetachReason,
			expectedDeletingMessage: `Waiting for Node volumes to be detached (started at 2024-10-09T16:13:59Z):
* PersistentVolumeClaims: default/test-pvc`,
			expectDeferNextReconcile: waitForVolumeDetachRetryInterval,
		},
		{
			name: "Node has no volumes attached",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			expected: ctrl.Result{},
		},
		{
			name: "Node is unreachable and has volumes attached",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "unreachable-node",
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionUnknown,
						},
					},
					VolumesAttached: attachedVolumes,
				},
			},
			expected: ctrl.Result{},
		},
		{
			name: "Node is unreachable and has no volumes attached",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "unreachable-node",
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionUnknown,
						},
					},
				},
			},
			expected: ctrl.Result{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			fakeClient := fake.NewClientBuilder().WithObjects(testCluster).Build()

			var remoteObjects []client.Object
			remoteObjects = append(remoteObjects, tt.node)
			remoteObjects = append(remoteObjects, tt.remoteObjects...)
			remoteObjects = append(remoteObjects, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default",
					Labels: map[string]string{
						"kubernetes.io/metadata.name": "default",
					},
				},
			})
			remoteFakeClient := fake.NewClientBuilder().WithIndex(&corev1.Pod{}, "spec.nodeName", nodeNameIndex).
				WithObjects(remoteObjects...).Build()

			fc := capicontrollerutil.NewFakeController()

			r := &Reconciler{
				Client:       fakeClient,
				ClusterCache: clustercache.NewFakeClusterCache(remoteFakeClient, client.ObjectKeyFromObject(testCluster)),
				controller:   fc,
			}

			testMachine.Status.NodeRef = clusterv1.MachineNodeReference{
				Name: tt.node.GetName(),
			}

			s := &scope{
				cluster: testCluster,
				machine: testMachine,
			}

			got, err := r.shouldWaitForNodeVolumes(ctx, s)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(got).To(BeEquivalentTo(tt.expected))
			g.Expect(s.deletingReason).To(BeEquivalentTo(tt.expectedDeletingReason))
			g.Expect(s.deletingMessage).To(BeEquivalentTo(tt.expectedDeletingMessage))

			if tt.expectDeferNextReconcile == 0 {
				g.Expect(fc.Deferrals).To(BeEmpty())
			} else {
				g.Expect(fc.Deferrals).To(HaveKeyWithValue(
					reconcile.Request{NamespacedName: client.ObjectKeyFromObject(s.machine)},
					BeTemporally("~", time.Now().Add(tt.expectDeferNextReconcile), 1*time.Second)),
				)
			}
		})
	}
}

func nodeNameIndex(o client.Object) []string {
	return []string{o.(*corev1.Pod).Spec.NodeName}
}

func TestIsDeleteNodeAllowed(t *testing.T) {
	deletionts := metav1.Now()

	testCases := []struct {
		name          string
		cluster       *clusterv1.Cluster
		machine       *clusterv1.Machine
		infraMachine  contractapi.InfraMachine
		expectedError error
	}{
		{
			name: "machine without nodeRef",
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-cluster",
				},
			},
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "created",
					Namespace: "test-cluster",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "test-cluster",
					},
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{},
			},
			infraMachine:  nil,
			expectedError: errNilNodeRef,
		},
		{
			name: "no control plane members",
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-cluster",
				},
			},
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "created",
					Namespace: "test-cluster",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "test-cluster",
					},
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					NodeRef: clusterv1.MachineNodeReference{
						Name: "test",
					},
				},
			},
			infraMachine:  nil,
			expectedError: errNoControlPlaneNodes,
		},
		{
			name: "is last control plane member",
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-cluster",
				},
			},
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "created",
					Namespace: "test-cluster",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel:         "test-cluster",
						clusterv1.MachineControlPlaneLabel: "",
					},
					Finalizers:        []string{clusterv1.MachineFinalizer},
					DeletionTimestamp: &metav1.Time{Time: time.Now().UTC()},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					NodeRef: clusterv1.MachineNodeReference{
						Name: "test",
					},
				},
			},
			infraMachine:  nil,
			expectedError: errNoControlPlaneNodes,
		},
		{
			name: "has nodeRef and control plane is healthy",
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-cluster",
				},
			},
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "created",
					Namespace: "test-cluster",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "test-cluster",
					},
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					NodeRef: clusterv1.MachineNodeReference{
						Name: "test",
					},
				},
			},
			infraMachine:  nil,
			expectedError: nil,
		},
		{
			name: "has nodeRef and cluster is being deleted",
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-cluster",
					Namespace:         "test-cluster",
					DeletionTimestamp: &deletionts,
					Finalizers:        []string{clusterv1.ClusterFinalizer},
				},
			},
			machine:       &clusterv1.Machine{},
			infraMachine:  nil,
			expectedError: errClusterIsBeingDeleted,
		},
		{
			name: "has nodeRef and control plane is healthy and externally managed",
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-cluster",
				},
				Spec: clusterv1.ClusterSpec{
					ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: clusterv1.GroupVersionControlPlane.Group,
						Kind:     builder.GenericControlPlaneKind,
						Name:     "test-cluster",
					},
				},
			},
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "created",
					Namespace: "test-cluster",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "test-cluster",
					},
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					NodeRef: clusterv1.MachineNodeReference{
						Name: "test",
					},
				},
			},
			infraMachine:  nil,
			expectedError: nil,
		},
		{
			name: "has nodeRef, control plane is being deleted and not externally managed",
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-cluster",
				},
				Spec: clusterv1.ClusterSpec{
					ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: builder.ControlPlaneGroupVersion.Group,
						Kind:     builder.GenericControlPlaneKind,
						Name:     "test-cluster-2",
					},
				},
			},
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "created",
					Namespace: "test-cluster",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "test-cluster",
					},
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					NodeRef: clusterv1.MachineNodeReference{
						Name: "test",
					},
				},
			},
			infraMachine:  nil,
			expectedError: errControlPlaneIsBeingDeleted,
		},
		{
			name: "has nodeRef, control plane is being deleted and is externally managed",
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-cluster",
				},
				Spec: clusterv1.ClusterSpec{
					ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: clusterv1.GroupVersionControlPlane.Group,
						Kind:     builder.GenericControlPlaneKind,
						Name:     "test-cluster-3",
					},
				},
			},
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "created",
					Namespace: "test-cluster",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "test-cluster",
					},
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					NodeRef: clusterv1.MachineNodeReference{
						Name: "test",
					},
				},
			},
			infraMachine:  nil,
			expectedError: errControlPlaneIsBeingDeleted,
		},
		{
			name: "no nodeRef, infrastructure machine has providerID",
			cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-cluster",
				},
			},
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "created",
					Namespace: "test-cluster",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "test-cluster",
					},
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{},
			},
			infraMachine: &contractv1.InfraMachine{
				Spec: contractv1.InfraMachineSpec{
					ProviderID: "test-node-1",
				},
			},
			expectedError: nil,
		},
	}

	emp := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"externalManagedControlPlane": true,
			},
		},
	}
	emp.SetAPIVersion(clusterv1.GroupVersionControlPlane.String())
	emp.SetKind(builder.GenericControlPlaneKind)
	emp.SetName("test-cluster")
	emp.SetNamespace("test-cluster")

	mcpBeingDeleted := &unstructured.Unstructured{
		Object: map[string]any{},
	}
	mcpBeingDeleted.SetAPIVersion(clusterv1.GroupVersionControlPlane.String())
	mcpBeingDeleted.SetKind(builder.GenericControlPlaneKind)
	mcpBeingDeleted.SetName("test-cluster-2")
	mcpBeingDeleted.SetNamespace("test-cluster")
	mcpBeingDeleted.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
	mcpBeingDeleted.SetFinalizers([]string{"block-deletion"})

	empBeingDeleted := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"externalManagedControlPlane": true,
			},
		},
	}
	empBeingDeleted.SetAPIVersion(clusterv1.GroupVersionControlPlane.String())
	empBeingDeleted.SetKind(builder.GenericControlPlaneKind)
	empBeingDeleted.SetName("test-cluster-3")
	empBeingDeleted.SetNamespace("test-cluster")
	empBeingDeleted.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
	empBeingDeleted.SetFinalizers([]string{"block-deletion"})

	testNodeA := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
		},
		Spec: corev1.NodeSpec{
			ProviderID: "test-node-1",
		},
	}
	remoteClient := fake.NewClientBuilder().WithIndex(&corev1.Node{}, "spec.providerID", index.NodeByProviderID).WithObjects(testNodeA).Build()

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			m1 := &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cp1",
					Namespace: "test-cluster",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "test-cluster",
					},
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					NodeRef: clusterv1.MachineNodeReference{
						Name: "test1",
					},
				},
			}
			m2 := &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cp2",
					Namespace: "test-cluster",
					Labels: map[string]string{
						clusterv1.ClusterNameLabel: "test-cluster",
					},
					Finalizers: []string{clusterv1.MachineFinalizer},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: "test-cluster",
					// InfrastructureRef is not defined
					Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
				},
				Status: clusterv1.MachineStatus{
					NodeRef: clusterv1.MachineNodeReference{
						Name: "test2",
					},
				},
			}
			// For isDeleteNodeAllowed to be true we assume a healthy control plane.
			if tc.expectedError == nil {
				m1.Labels[clusterv1.MachineControlPlaneLabel] = ""
				m2.Labels[clusterv1.MachineControlPlaneLabel] = ""
			}

			c := fake.NewClientBuilder().WithObjects(
				tc.cluster,
				tc.machine,
				m1,
				m2,
				emp,
				mcpBeingDeleted,
				empBeingDeleted,
				// Note: CRD is needed to look up the apiVersion from contract labels.
				builder.GenericControlPlaneCRD,
			).Build()
			mr := &Reconciler{
				Client:       c,
				ClusterCache: clustercache.NewFakeClusterCache(remoteClient, client.ObjectKeyFromObject(tc.cluster)),
			}

			err := mr.isDeleteNodeAllowed(ctx, tc.cluster, tc.machine, tc.infraMachine)
			if tc.expectedError == nil {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(Equal(tc.expectedError))
			}
		})
	}
}

func TestNodeToMachine(t *testing.T) {
	g := NewWithT(t)
	ns, err := env.CreateNamespace(ctx, "test-node-to-machine")
	g.Expect(err).ToNot(HaveOccurred())

	// Set up cluster, machines and nodes to test against.
	infraMachine := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericInfrastructureMachine",
			"apiVersion": clusterv1.GroupVersionInfrastructure.String(),
			"metadata": map[string]any{
				"name":      "infra-config1",
				"namespace": ns.Name,
			},
			"spec": map[string]any{
				"providerID": "test://id-1",
			},
			"status": map[string]any{
				"ready": true,
				"addresses": []any{
					map[string]any{
						"type":    "InternalIP",
						"address": "10.0.0.1",
					},
				},
			},
		},
	}

	infraMachine2 := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericInfrastructureMachine",
			"apiVersion": clusterv1.GroupVersionInfrastructure.String(),
			"metadata": map[string]any{
				"name":      "infra-config2",
				"namespace": ns.Name,
			},
			"spec": map[string]any{
				"providerID": "test://id-2",
			},
			"status": map[string]any{
				"ready": true,
				"addresses": []any{
					map[string]any{
						"type":    "InternalIP",
						"address": "10.0.0.1",
					},
				},
			},
		},
	}

	defaultBootstrap := &unstructured.Unstructured{
		Object: map[string]any{
			"kind":       "GenericBootstrapConfig",
			"apiVersion": clusterv1.GroupVersionBootstrap.String(),
			"metadata": map[string]any{
				"name":      "bootstrap-config-machinereconcile",
				"namespace": ns.Name,
			},
			"spec":   map[string]any{},
			"status": map[string]any{},
		},
	}

	testCluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "machine-reconcile-",
			Namespace:    ns.Name,
		},
		Spec: clusterv1.ClusterSpec{
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: builder.ControlPlaneGroupVersion.Group,
				Kind:     builder.GenericControlPlaneKind,
				Name:     "cp1",
			},
		},
	}

	targetNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-to-machine-1",
		},
		Spec: corev1.NodeSpec{
			ProviderID: "test://id-1",
		},
	}

	randomNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-to-machine-node-2",
		},
		Spec: corev1.NodeSpec{
			ProviderID: "test://id-2",
		},
	}

	g.Expect(env.Create(ctx, testCluster)).To(Succeed())
	g.Expect(env.CreateKubeconfigSecret(ctx, testCluster)).To(Succeed())
	// Set InfrastructureReady to true so ClusterCache creates the clusterAccessor.
	testClusterOriginal := client.MergeFrom(testCluster.DeepCopy())
	testCluster.Status.Initialization.InfrastructureProvisioned = new(true)
	g.Expect(env.Status().Patch(ctx, testCluster, testClusterOriginal)).To(Succeed())

	g.Expect(env.Create(ctx, defaultBootstrap)).To(Succeed())
	g.Expect(env.Create(ctx, targetNode)).To(Succeed())
	g.Expect(env.Create(ctx, randomNode)).To(Succeed())
	g.Expect(env.Create(ctx, infraMachine)).To(Succeed())
	g.Expect(env.Create(ctx, infraMachine2)).To(Succeed())

	defer func(do ...client.Object) {
		g.Expect(env.Cleanup(ctx, do...)).To(Succeed())
	}(ns, testCluster, defaultBootstrap)

	// Patch infra expectedMachine ready
	patchHelper, err := patch.NewHelper(infraMachine, env)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(unstructured.SetNestedField(infraMachine.Object, true, "status", "initialization", "provisioned")).To(Succeed())
	g.Expect(patchHelper.Patch(ctx, infraMachine, patch.WithStatusObservedGeneration{})).To(Succeed())

	// Patch infra randomMachine ready
	patchHelper, err = patch.NewHelper(infraMachine2, env)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(unstructured.SetNestedField(infraMachine2.Object, true, "status", "initialization", "provisioned")).To(Succeed())
	g.Expect(patchHelper.Patch(ctx, infraMachine2, patch.WithStatusObservedGeneration{})).To(Succeed())

	// Patch bootstrap ready
	patchHelper, err = patch.NewHelper(defaultBootstrap, env)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(unstructured.SetNestedField(defaultBootstrap.Object, true, "status", "initialization", "dataSecretCreated")).To(Succeed())
	g.Expect(unstructured.SetNestedField(defaultBootstrap.Object, "secretData", "status", "dataSecretName")).To(Succeed())
	g.Expect(patchHelper.Patch(ctx, defaultBootstrap, patch.WithStatusObservedGeneration{})).To(Succeed())

	expectedMachine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "machine-created-",
			Namespace:    ns.Name,
			Labels: map[string]string{
				clusterv1.MachineControlPlaneLabel: "",
			},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: testCluster.Name,
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config1",
			},
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: clusterv1.GroupVersionBootstrap.Group,
					Kind:     "GenericBootstrapConfig",
					Name:     "bootstrap-config-machinereconcile",
				},
			},
		},
	}

	g.Expect(env.Create(ctx, expectedMachine)).To(Succeed())
	defer func() {
		g.Expect(env.Cleanup(ctx, expectedMachine)).To(Succeed())
	}()

	// Wait for reconciliation to happen.
	// Since infra and bootstrap objects are ready, a nodeRef will be assigned during node reconciliation.
	key := client.ObjectKey{Name: expectedMachine.Name, Namespace: expectedMachine.Namespace}
	g.Eventually(func() bool {
		if err := env.Get(ctx, key, expectedMachine); err != nil {
			return false
		}
		return expectedMachine.Status.NodeRef.IsDefined()
	}, timeout).Should(BeTrue())

	randomMachine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "machine-created-",
			Namespace:    ns.Name,
			Labels: map[string]string{
				clusterv1.MachineControlPlaneLabel: "",
			},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: testCluster.Name,
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config2",
			},
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: clusterv1.GroupVersionBootstrap.Group,
					Kind:     "GenericBootstrapConfig",
					Name:     "bootstrap-config-machinereconcile",
				},
			},
		},
	}

	g.Expect(env.Create(ctx, randomMachine)).To(Succeed())
	defer func() {
		g.Expect(env.Cleanup(ctx, randomMachine)).To(Succeed())
	}()

	// Wait for reconciliation to happen.
	// Since infra and bootstrap objects are ready, a nodeRef will be assigned during node reconciliation.
	key = client.ObjectKey{Name: randomMachine.Name, Namespace: randomMachine.Namespace}
	g.Eventually(func() bool {
		if err := env.Get(ctx, key, randomMachine); err != nil {
			return false
		}
		return randomMachine.Status.NodeRef.IsDefined()
	}, timeout).Should(BeTrue())

	// Fake nodes for actual test of nodeToMachine.
	fakeNodes := []*corev1.Node{
		// None annotations.
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: targetNode.GetName(),
			},
			Spec: corev1.NodeSpec{
				ProviderID: targetNode.Spec.ProviderID,
			},
		},
		// ClusterNameAnnotation annotation.
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: targetNode.GetName(),
				Annotations: map[string]string{
					clusterv1.ClusterNameAnnotation: testCluster.GetName(),
				},
			},
			Spec: corev1.NodeSpec{
				ProviderID: targetNode.Spec.ProviderID,
			},
		},
		// ClusterNamespaceAnnotation annotation.
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: targetNode.GetName(),
				Annotations: map[string]string{
					clusterv1.ClusterNamespaceAnnotation: ns.GetName(),
				},
			},
			Spec: corev1.NodeSpec{
				ProviderID: targetNode.Spec.ProviderID,
			},
		},
		// Both annotations.
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: targetNode.GetName(),
				Annotations: map[string]string{
					clusterv1.ClusterNameAnnotation:      testCluster.GetName(),
					clusterv1.ClusterNamespaceAnnotation: ns.GetName(),
				},
			},
			Spec: corev1.NodeSpec{
				ProviderID: targetNode.Spec.ProviderID,
			},
		},
	}

	r := &Reconciler{
		Client: env,
	}
	for _, node := range fakeNodes {
		request := r.nodeToMachine(ctx, node)
		g.Expect(request).To(BeEquivalentTo([]reconcile.Request{
			{
				NamespacedName: client.ObjectKeyFromObject(expectedMachine),
			},
		}))
	}
}

type fakeClientWithNodeDeletionErr struct {
	client.Client
}

func (fc fakeClientWithNodeDeletionErr) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	gvk, err := apiutil.GVKForObject(obj, fakeScheme)
	if err == nil && gvk.Kind == "Node" {
		return errors.New("fake error")
	}
	return fc.Client.Delete(ctx, obj, opts...)
}

func TestNodeDeletion(t *testing.T) {
	deletionTime := metav1.Now().Add(-1 * time.Second)

	testCluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: metav1.NamespaceDefault,
		},
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: corev1.NodeSpec{ProviderID: "test://id-1"},
	}

	testMachine := clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.MachineControlPlaneLabel: "",
			},
			Annotations: map[string]string{
				"machine.cluster.x-k8s.io/exclude-node-draining": "",
			},
			Finalizers:        []string{clusterv1.MachineFinalizer},
			DeletionTimestamp: &metav1.Time{Time: deletionTime},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "test-cluster",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config1",
			},
			Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
		},
		Status: clusterv1.MachineStatus{
			NodeRef: clusterv1.MachineNodeReference{
				Name: "test",
			},
		},
	}

	cpmachine1 := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cp1",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel:         "test-cluster",
				clusterv1.MachineControlPlaneLabel: "",
			},
			Finalizers: []string{clusterv1.MachineFinalizer},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "test-cluster",
			// InfrastructureRef is not defined
			Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
		},
		Status: clusterv1.MachineStatus{
			NodeRef: clusterv1.MachineNodeReference{
				Name: "cp1",
			},
		},
	}

	testCases := []struct {
		name                   string
		deletionTimeoutSeconds *int32
		nodeDeletionStartTime  *metav1.Time
		resultErr              bool
		clusterDeleted         bool
		expectNodeDeletion     bool
		expectFinalizer        bool
		expectStartTimeSet     bool
		expectDeletingReason   string
		createFakeClient       func(...client.Object) client.Client
	}{
		{
			name:                   "should return no error when deletion is successful",
			deletionTimeoutSeconds: new(int32(1)),
			resultErr:              false,
			expectNodeDeletion:     true,
			expectStartTimeSet:     true,
			expectDeletingReason:   clusterv1.MachineDeletingDeletionCompletedReason,
			createFakeClient: func(initObjs ...client.Object) client.Client {
				return fake.NewClientBuilder().
					WithObjects(initObjs...).
					WithStatusSubresource(&clusterv1.Machine{}).
					Build()
			},
		},
		{
			name:                   "should return an error when timeout is not expired and node deletion fails",
			deletionTimeoutSeconds: new(int32(60 * 60)),
			resultErr:              true,
			expectNodeDeletion:     false,
			expectFinalizer:        true,
			expectStartTimeSet:     true,
			expectDeletingReason:   clusterv1.MachineDeletingDeletingNodeReason,
			createFakeClient: func(initObjs ...client.Object) client.Client {
				fc := fake.NewClientBuilder().
					WithObjects(initObjs...).
					WithStatusSubresource(&clusterv1.Machine{}).
					Build()
				return fakeClientWithNodeDeletionErr{fc}
			},
		},
		{
			name:                   "should return an error when timeout is infinite and node deletion fails",
			deletionTimeoutSeconds: new(int32(0)), // should lead to infinite timeout
			resultErr:              true,
			expectNodeDeletion:     false,
			expectFinalizer:        true,
			expectStartTimeSet:     true,
			expectDeletingReason:   clusterv1.MachineDeletingDeletingNodeReason,
			createFakeClient: func(initObjs ...client.Object) client.Client {
				fc := fake.NewClientBuilder().
					WithObjects(initObjs...).
					WithStatusSubresource(&clusterv1.Machine{}).
					Build()
				return fakeClientWithNodeDeletionErr{fc}
			},
		},
		{
			name:                   "should retry when the timeout has not expired since node deletion started",
			deletionTimeoutSeconds: new(int32(1)),
			resultErr:              true,
			expectNodeDeletion:     false,
			expectFinalizer:        true,
			expectStartTimeSet:     true,
			expectDeletingReason:   clusterv1.MachineDeletingDeletingNodeReason,
			createFakeClient: func(initObjs ...client.Object) client.Client {
				fc := fake.NewClientBuilder().
					WithObjects(initObjs...).
					WithStatusSubresource(&clusterv1.Machine{}).
					Build()
				return fakeClientWithNodeDeletionErr{fc}
			},
		},
		{
			name:                   "should not return an error when timeout is expired and node deletion fails",
			deletionTimeoutSeconds: new(int32(1)),
			nodeDeletionStartTime:  &metav1.Time{Time: deletionTime},
			resultErr:              false,
			expectNodeDeletion:     false,
			expectStartTimeSet:     true,
			expectDeletingReason:   clusterv1.DeletionCompletedReason,
			createFakeClient: func(initObjs ...client.Object) client.Client {
				fc := fake.NewClientBuilder().
					WithObjects(initObjs...).
					WithStatusSubresource(&clusterv1.Machine{}).
					Build()
				return fakeClientWithNodeDeletionErr{fc}
			},
		},
		{
			name:                   "should not delete the node or return an error when the cluster is marked for deletion",
			deletionTimeoutSeconds: nil, // should lead to infinite timeout
			resultErr:              false,
			clusterDeleted:         true,
			expectNodeDeletion:     false,
			expectDeletingReason:   clusterv1.DeletionCompletedReason,
			createFakeClient: func(initObjs ...client.Object) client.Client {
				fc := fake.NewClientBuilder().
					WithObjects(initObjs...).
					WithStatusSubresource(&clusterv1.Machine{}).
					Build()
				return fakeClientWithNodeDeletionErr{fc}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			m := testMachine.DeepCopy()
			m.Spec.Deletion.NodeDeletionTimeoutSeconds = tc.deletionTimeoutSeconds
			if tc.nodeDeletionStartTime != nil {
				m.Status.Deletion = &clusterv1.MachineDeletionStatus{NodeDeletionStartTime: *tc.nodeDeletionStartTime}
			}

			fakeClient := tc.createFakeClient(node, m, cpmachine1)

			r := &Reconciler{
				Client:       fakeClient,
				ClusterCache: clustercache.NewFakeClusterCache(fakeClient, client.ObjectKeyFromObject(&testCluster)),
				recorder:     record.NewFakeRecorder(10),
			}

			cluster := testCluster.DeepCopy()
			if tc.clusterDeleted {
				cluster.DeletionTimestamp = &metav1.Time{Time: deletionTime.Add(time.Hour)}
			}

			s := &scope{
				cluster:                   cluster,
				machine:                   m,
				infraMachineIsNotFound:    true,
				bootstrapConfigIsNotFound: true,
			}
			_, err := r.reconcileDelete(context.Background(), s)

			if tc.resultErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				if tc.expectNodeDeletion {
					n := &corev1.Node{}
					g.Expect(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(node), n)).NotTo(Succeed())
				}
			}
			g.Expect(controllerutil.ContainsFinalizer(m, clusterv1.MachineFinalizer)).To(Equal(tc.expectFinalizer))
			if tc.expectStartTimeSet {
				g.Expect(m.Status.Deletion).ToNot(BeNil())
				g.Expect(m.Status.Deletion.NodeDeletionStartTime.IsZero()).To(BeFalse())
			} else {
				g.Expect(m.Status.Deletion == nil || m.Status.Deletion.NodeDeletionStartTime.IsZero()).To(BeTrue())
			}
			g.Expect(s.deletingReason).To(Equal(tc.expectDeletingReason))
		})
	}
}

func TestReconcileDeleteWhenConnectionDown(t *testing.T) {
	longAgo := metav1.NewTime(time.Now().Add(-2 * time.Hour))

	testCluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: metav1.NamespaceDefault,
		},
	}

	testMachine := clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test",
			Namespace:         metav1.NamespaceDefault,
			Finalizers:        []string{clusterv1.MachineFinalizer},
			DeletionTimestamp: &longAgo,
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "test-cluster",
			ProviderID:  "test://id-1",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config1",
			},
			Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
		},
		Status: clusterv1.MachineStatus{
			NodeRef: clusterv1.MachineNodeReference{
				Name: "test",
			},
		},
	}

	cpMachine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cp1",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel:         "test-cluster",
				clusterv1.MachineControlPlaneLabel: "",
			},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "test-cluster",
			Bootstrap:   clusterv1.Bootstrap{DataSecretName: new("data")},
		},
	}

	excludeDrainAndVolumeDetach := func(m *clusterv1.Machine) {
		m.Annotations = map[string]string{
			clusterv1.ExcludeNodeDrainingAnnotation:            "",
			clusterv1.ExcludeWaitForNodeVolumeDetachAnnotation: "",
		}
	}

	type want struct {
		requeueAfter          time.Duration
		finalizer             bool
		deletingReason        string
		deletingMessagePrefix string
	}
	testCases := []struct {
		name string
		// modifyMachine customizes testMachine for the test case.
		modifyMachine func(m *clusterv1.Machine)
		// infraMachineExists is required to drain the Node and to wait for volume detach.
		infraMachineExists bool
		want               want
	}{
		{
			name:               "should wait for the connection to drain the Node, without requeue if the drain timeout is not set",
			infraMachineExists: true,
			want: want{
				finalizer:             true,
				deletingReason:        clusterv1.MachineDeletingDrainingNodeReason,
				deletingMessagePrefix: "Waiting for connection to the workload cluster to drain Node",
			},
		},
		{
			name: "should wait for the connection to drain the Node, with requeue when the drain timeout expires",
			modifyMachine: func(m *clusterv1.Machine) {
				m.Spec.Deletion.NodeDrainTimeoutSeconds = new(int32(60 * 60))
			},
			infraMachineExists: true,
			want: want{
				requeueAfter:          time.Hour,
				finalizer:             true,
				deletingReason:        clusterv1.MachineDeletingDrainingNodeReason,
				deletingMessagePrefix: "Waiting for connection to the workload cluster to drain Node",
			},
		},
		{
			name: "should skip the drain when the drain timeout expired and wait for the connection to check volume detach, with requeue when the volume detach timeout expires",
			modifyMachine: func(m *clusterv1.Machine) {
				m.Spec.Deletion.NodeDrainTimeoutSeconds = new(int32(60))
				m.Spec.Deletion.NodeVolumeDetachTimeoutSeconds = new(int32(60 * 60))
				m.Status.Deletion = &clusterv1.MachineDeletionStatus{NodeDrainStartTime: longAgo}
			},
			infraMachineExists: true,
			want: want{
				requeueAfter:          time.Hour,
				finalizer:             true,
				deletingReason:        clusterv1.MachineDeletingWaitingForVolumeDetachReason,
				deletingMessagePrefix: "Waiting for connection to the workload cluster to check that Node volumes are detached",
			},
		},
		{
			name: "should wait for the connection to delete the Node, with requeue when the Node deletion timeout expires",
			modifyMachine: func(m *clusterv1.Machine) {
				excludeDrainAndVolumeDetach(m)
				m.Spec.Deletion.NodeDeletionTimeoutSeconds = new(int32(10))
			},
			want: want{
				requeueAfter:          10 * time.Second,
				finalizer:             true,
				deletingReason:        clusterv1.MachineDeletingDeletingNodeReason,
				deletingMessagePrefix: "Waiting for connection to the workload cluster to delete Node",
			},
		},
		{
			name: "should wait for the connection to delete the Node, without requeue if the Node deletion timeout is not set",
			modifyMachine: func(m *clusterv1.Machine) {
				excludeDrainAndVolumeDetach(m)
				m.Spec.Deletion.NodeDeletionTimeoutSeconds = new(int32(0))
			},
			want: want{
				finalizer:             true,
				deletingReason:        clusterv1.MachineDeletingDeletingNodeReason,
				deletingMessagePrefix: "Waiting for connection to the workload cluster to delete Node",
			},
		},
		{
			name: "should complete deletion without deleting the Node when the Node deletion timeout expired",
			modifyMachine: func(m *clusterv1.Machine) {
				excludeDrainAndVolumeDetach(m)
				m.Spec.Deletion.NodeDeletionTimeoutSeconds = new(int32(10))
				m.Status.Deletion = &clusterv1.MachineDeletionStatus{NodeDeletionStartTime: longAgo}
			},
			want: want{
				finalizer:             false,
				deletingReason:        clusterv1.MachineDeletingDeletionCompletedReason,
				deletingMessagePrefix: "Deletion completed",
			},
		},
		{
			name: "should complete deletion without retrieving the Node when status.nodeRef is not set",
			modifyMachine: func(m *clusterv1.Machine) {
				m.Status.NodeRef = clusterv1.MachineNodeReference{}
			},
			want: want{
				finalizer:             false,
				deletingReason:        clusterv1.MachineDeletingDeletionCompletedReason,
				deletingMessagePrefix: "Deletion completed",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			m := testMachine.DeepCopy()
			if tc.modifyMachine != nil {
				tc.modifyMachine(m)
			}

			fakeClient := fake.NewClientBuilder().
				WithObjects(m, cpMachine.DeepCopy()).
				WithStatusSubresource(&clusterv1.Machine{}).
				Build()

			r := &Reconciler{
				Client:       fakeClient,
				ClusterCache: clustercache.NewFakeEmptyClusterCache(),
				recorder:     record.NewFakeRecorder(10),
			}

			s := &scope{
				cluster:                   testCluster.DeepCopy(),
				machine:                   m,
				infraMachineIsNotFound:    !tc.infraMachineExists,
				bootstrapConfigIsNotFound: true,
			}
			if tc.infraMachineExists {
				s.infraMachine = &contractv1.InfraMachine{}
			}

			result, err := r.reconcileDelete(ctx, s)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result.RequeueAfter).To(BeNumerically("~", tc.want.requeueAfter, 5*time.Second))
			g.Expect(controllerutil.ContainsFinalizer(m, clusterv1.MachineFinalizer)).To(Equal(tc.want.finalizer))
			g.Expect(s.deletingReason).To(Equal(tc.want.deletingReason))
			g.Expect(s.deletingMessage).To(HavePrefix(tc.want.deletingMessagePrefix))
		})
	}
}

func TestNodeDeletionWithoutNodeRefFallback(t *testing.T) {
	g := NewWithT(t)

	deletionTime := metav1.Now().Add(-1 * time.Second)

	testCluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: metav1.NamespaceDefault,
		},
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: corev1.NodeSpec{ProviderID: "test://id-1"},
	}

	testMachine := clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.MachineControlPlaneLabel: "",
				clusterv1.ClusterNameLabel:         "test-cluster",
			},
			Annotations: map[string]string{
				"machine.cluster.x-k8s.io/exclude-node-draining": "",
			},
			Finalizers:        []string{clusterv1.MachineFinalizer},
			DeletionTimestamp: &metav1.Time{Time: deletionTime},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "test-cluster",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config1",
			},
			Bootstrap:  clusterv1.Bootstrap{DataSecretName: new("data")},
			ProviderID: "test://id-1",
		},
	}

	cpmachine1 := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cp1",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel:         "test-cluster",
				clusterv1.MachineControlPlaneLabel: "",
			},
			Finalizers: []string{clusterv1.MachineFinalizer},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "test-cluster",
			// InfrastructureRef is not defined
			Bootstrap: clusterv1.Bootstrap{DataSecretName: new("data")},
		},
		Status: clusterv1.MachineStatus{
			NodeRef: clusterv1.MachineNodeReference{
				Name: "cp1",
			},
		},
	}

	testCases := []struct {
		name                   string
		deletionTimeoutSeconds *int32
		resultErr              bool
		expectNodeDeletion     bool
		expectDeletingReason   string
		createFakeClient       func(...client.Object) client.Client
	}{
		{
			name:                   "should return no error when the node exists and matches the provider id",
			deletionTimeoutSeconds: new(int32(1)),
			resultErr:              false,
			expectNodeDeletion:     true,
			expectDeletingReason:   clusterv1.MachineDeletingDeletionCompletedReason,
			createFakeClient: func(initObjs ...client.Object) client.Client {
				return fake.NewClientBuilder().
					WithObjects(initObjs...).
					WithIndex(&corev1.Node{}, index.NodeProviderIDField, index.NodeByProviderID).
					WithStatusSubresource(&clusterv1.Machine{}).
					Build()
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(*testing.T) {
			m := testMachine.DeepCopy()
			m.Spec.Deletion.NodeDeletionTimeoutSeconds = tc.deletionTimeoutSeconds

			fakeClient := tc.createFakeClient(node, m, cpmachine1)

			r := &Reconciler{
				Client:       fakeClient,
				ClusterCache: clustercache.NewFakeClusterCache(fakeClient, client.ObjectKeyFromObject(&testCluster)),
				recorder:     record.NewFakeRecorder(10),
			}

			s := &scope{
				cluster:                   testCluster.DeepCopy(),
				machine:                   m,
				infraMachineIsNotFound:    true,
				bootstrapConfigIsNotFound: true,
			}
			_, err := r.reconcileDelete(context.Background(), s)

			if tc.resultErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				if tc.expectNodeDeletion {
					n := &corev1.Node{}
					g.Expect(apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(node), n))).To(BeTrue())
				}
			}
			g.Expect(s.deletingReason).To(Equal(tc.expectDeletingReason))
		})
	}
}

// addConditionToExternal adds a condition list to an external object.
func addConditionToExternal(u *unstructured.Unstructured, c metav1.Condition) {
	err := unstructured.SetNestedSlice(u.Object, []any{
		map[string]any{
			"type":    c.Type,
			"status":  string(c.Status),
			"reason":  c.Reason,
			"message": c.Message,
		},
	}, "status", "conditions")
	if err != nil {
		panic(err)
	}
}

// addV1Beta1ConditionToExternal adds a condition list to an external object.
func addV1Beta1ConditionToExternal(u *unstructured.Unstructured, c clusterv1.Condition) {
	err := unstructured.SetNestedSlice(u.Object, []any{
		map[string]any{
			"type":     string(c.Type),
			"status":   string(c.Status),
			"severity": string(c.Severity),
			"reason":   c.Reason,
			"message":  c.Message,
		},
	}, "status", "deprecated", "v1beta1", "conditions")
	if err != nil {
		panic(err)
	}
}

// asserts the conditions set on the Getter object.
func assertConditions(t *testing.T, from conditions.Getter, conditionsToAssert ...metav1.Condition) {
	t.Helper()

	g := NewWithT(t)
	for _, condition := range conditionsToAssert {
		actualCondition := conditions.Get(from, condition.Type)
		g.Expect(actualCondition).ToNot(BeNil(), "condition %s is missing", condition.Type)
		g.Expect(*actualCondition).To(conditions.MatchCondition(condition, conditions.IgnoreLastTransitionTime(true)))
	}
}

// asserts the conditions set on the Getter object.
func assertV1Beta1Conditions(t *testing.T, from v1beta1conditions.Getter, conditions ...*clusterv1.Condition) {
	t.Helper()

	for _, condition := range conditions {
		assertV1Beta1Condition(t, from, condition)
	}
}

// asserts whether a condition of type is set on the Getter object
// when the condition is true, asserting the reason/severity/message
// for the condition are avoided.
func assertV1Beta1Condition(t *testing.T, from v1beta1conditions.Getter, condition *clusterv1.Condition) {
	t.Helper()

	g := NewWithT(t)
	g.Expect(v1beta1conditions.Has(from, condition.Type)).To(BeTrue())

	if condition.Status == corev1.ConditionTrue {
		g.Expect(v1beta1conditions.IsTrue(from, condition.Type)).To(BeTrue())
	} else {
		conditionToBeAsserted := v1beta1conditions.Get(from, condition.Type)
		g.Expect(conditionToBeAsserted.Status).To(Equal(condition.Status))
		g.Expect(conditionToBeAsserted.Severity).To(Equal(condition.Severity))
		g.Expect(conditionToBeAsserted.Reason).To(Equal(condition.Reason))
		if condition.Message != "" {
			g.Expect(conditionToBeAsserted.Message).To(Equal(condition.Message))
		}
	}
}

func podByNodeName(o client.Object) []string {
	pod, ok := o.(*corev1.Pod)
	if !ok {
		panic(fmt.Sprintf("Expected a Pod but got a %T", o))
	}

	if pod.Spec.NodeName == "" {
		return nil
	}

	return []string{pod.Spec.NodeName}
}

func TestReconcileDelete(t *testing.T) {
	g := NewWithT(t)
	deletionTime := metav1.Now().Add(-1 * time.Second)
	nodeDrainStartTime, err := time.Parse(time.RFC3339, "2024-10-09T16:13:59Z")
	g.Expect(err).ToNot(HaveOccurred())
	waitForVolumeDetachStartTime, err := time.Parse(time.RFC3339, "2024-11-09T16:13:59Z")
	g.Expect(err).ToNot(HaveOccurred())

	testCluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: metav1.NamespaceDefault,
		},
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: corev1.NodeSpec{ProviderID: "test://id-1"},
	}

	testMachine := clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.MachineControlPlaneLabel: "",
			},
			Finalizers:        []string{clusterv1.MachineFinalizer},
			DeletionTimestamp: &metav1.Time{Time: deletionTime},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "test-cluster",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: clusterv1.GroupVersionInfrastructure.Group,
				Kind:     "GenericInfrastructureMachine",
				Name:     "infra-config1",
			},
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: clusterv1.GroupVersionBootstrap.Group,
					Kind:     "GenericBootstrapConfig",
					Name:     "bootstrap-config1",
				},
				DataSecretName: new("data"),
			},
		},
		Status: clusterv1.MachineStatus{
			NodeRef: clusterv1.MachineNodeReference{
				Name: "test",
			},
		},
	}

	// Note: cpmachine1 is an active control plane Machine, so that Node deletion is allowed for testMachine.
	cpmachine1 := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cp1",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel:         "test-cluster",
				clusterv1.MachineControlPlaneLabel: "",
			},
			Finalizers: []string{clusterv1.MachineFinalizer},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName:       "test-cluster",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{},
			Bootstrap:         clusterv1.Bootstrap{DataSecretName: new("data")},
		},
		Status: clusterv1.MachineStatus{
			NodeRef: clusterv1.MachineNodeReference{
				Name: "cp1",
			},
		},
	}

	infraMachine := &contractv1.InfraMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "infra-config1",
			Namespace: metav1.NamespaceDefault,
		},
	}

	infraMachineDeleting := &contractv1.InfraMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "infra-config1",
			Namespace:         metav1.NamespaceDefault,
			DeletionTimestamp: &metav1.Time{Time: deletionTime},
			Finalizers:        []string{"test-finalizer"},
		},
	}

	bootstrapConfig := &contractv1.BootstrapConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "bootstrap-config1",
			Namespace: metav1.NamespaceDefault,
		},
	}

	// Note: This Pod has to be evicted by the drain, but the fake client never removes it from the Node.
	deploymentPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1-delete-running-deployment-pod",
			Namespace: "test-namespace",
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind:       "Deployment",
					Controller: new(true),
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
		Spec: corev1.PodSpec{NodeName: "test"},
	}

	// Note: The drain skips mirror Pods.
	mirrorPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-2-skip-mirror-pod",
			Namespace: "test-namespace",
			Annotations: map[string]string{
				corev1.MirrorPodAnnotationKey: "some-value",
			},
		},
		Spec: corev1.PodSpec{NodeName: "test"},
	}

	persistentVolume := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-pv",
		},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{
				Kind:      "PersistentVolumeClaim",
				Namespace: "default",
				Name:      "test-pvc",
			},
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					VolumeHandle: "foo",
					Driver:       "dummy",
				},
			},
		},
	}

	attachedVolumes := []corev1.AttachedVolume{
		{
			Name:       corev1.UniqueVolumeName(fmt.Sprintf("kubernetes.io/csi/%s^%s", persistentVolume.Spec.PersistentVolumeSource.CSI.Driver, persistentVolume.Spec.PersistentVolumeSource.CSI.VolumeHandle)),
			DevicePath: "test-path",
		},
	}

	nodeWithVolumesAttached := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: corev1.NodeSpec{ProviderID: "test://id-1"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{
					Type:   corev1.NodeReady,
					Status: corev1.ConditionTrue,
				},
			},
			VolumesAttached: attachedVolumes,
		},
	}

	volumeAttachment := &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-va",
		},
		Spec: storagev1.VolumeAttachmentSpec{
			NodeName: "test",
			Source: storagev1.VolumeAttachmentSource{
				PersistentVolumeName: new(persistentVolume.Name),
			},
		},
		Status: storagev1.VolumeAttachmentStatus{
			Attached: true,
		},
	}

	failListMachines := interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*clusterv1.MachineList); ok {
				return apierrors.NewTimeoutError("request did not complete within the allotted timeout", 0)
			}
			return c.List(ctx, list, opts...)
		},
	}
	failDelete := interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			gk := obj.GetObjectKind().GroupVersionKind().GroupKind()
			return apierrors.NewForbidden(schema.GroupResource{Group: gk.Group, Resource: strings.ToLower(gk.Kind) + "s"}, obj.GetName(), errors.New("RBAC: access denied"))
		},
	}
	failGetNode := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Node); ok {
				return apierrors.NewServiceUnavailable("the server is currently unable to handle the request")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
	failListVolumeAttachments := interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*storagev1.VolumeAttachmentList); ok {
				return apierrors.NewForbidden(storagev1.Resource("volumeattachments"), "", errors.New("RBAC: access denied"))
			}
			return c.List(ctx, list, opts...)
		},
	}

	excludeDrainAndVolumeDetach := map[string]string{
		clusterv1.ExcludeNodeDrainingAnnotation:            "",
		clusterv1.ExcludeWaitForNodeVolumeDetachAnnotation: "",
	}

	testCases := []struct {
		name string

		// Inputs.
		clusterDeleted         bool
		annotations            map[string]string
		machineStatusDeletion  *clusterv1.MachineDeletionStatus
		node                   *corev1.Node
		remoteObjects          []client.Object
		infraMachine           contractapi.InfraMachine
		bootstrapConfig        contractapi.BootstrapConfig
		interceptorFuncs       interceptor.Funcs
		remoteInterceptorFuncs interceptor.Funcs

		// Expected results.
		wantResult                 ctrl.Result
		wantErr                    string
		wantDeletingReason         string
		wantDeletingMessage        string
		wantFinalizerRemoved       bool
		wantMachineStatusDeletion  *clusterv1.MachineDeletionStatus
		wantEvents                 []string
		wantDeferNextReconcile     time.Duration
		wantNodeCordoned           bool
		wantNodeDeleted            bool
		wantInfraMachineDeleted    bool
		wantBootstrapConfigDeleted bool
	}{
		{
			name:                "Fail when checking if Node deletion is allowed fails",
			interceptorFuncs:    failListMachines,
			wantErr:             "failed to check if Kubernetes Node deletion is allowed: failed to list machines: Timeout: request did not complete within the allotted timeout",
			wantDeletingReason:  clusterv1.MachineDeletingInternalErrorReason,
			wantDeletingMessage: "Please check controller logs for errors",
		},
		{
			name: "Wait for pre-drain hooks",
			annotations: map[string]string{
				"pre-drain.delete.hook.machine.cluster.x-k8s.io": "",
			},
			wantDeletingReason:        clusterv1.MachineDeletingWaitingForPreDrainHookReason,
			wantDeletingMessage:       "Waiting for pre-drain hooks to succeed (hooks: pre-drain.delete.hook.machine.cluster.x-k8s.io)",
			wantMachineStatusDeletion: &clusterv1.MachineDeletionStatus{WaitForPreDrainHookStartTime: metav1.Time{Time: anyTime}},
		},
		{
			name:                  "Wait for drain to complete if Pods are not evicted yet",
			infraMachine:          infraMachine,
			machineStatusDeletion: &clusterv1.MachineDeletionStatus{NodeDrainStartTime: metav1.Time{Time: nodeDrainStartTime}},
			remoteObjects:         []client.Object{deploymentPod, mirrorPod},
			wantResult:            ctrl.Result{RequeueAfter: drainRetryInterval},
			wantDeletingReason:    clusterv1.MachineDeletingDrainingNodeReason,
			wantDeletingMessage: `Drain not completed yet (started at 2024-10-09T16:13:59Z):
* Pod test-namespace/pod-1-delete-running-deployment-pod: deletionTimestamp set, but still not removed from the Node`,
			wantMachineStatusDeletion: &clusterv1.MachineDeletionStatus{NodeDrainStartTime: metav1.Time{Time: anyTime}},
			wantDeferNextReconcile:    drainRetryInterval,
			wantNodeCordoned:          true,
		},
		{
			name:                      "Fail when draining the Node fails",
			infraMachine:              infraMachine,
			remoteInterceptorFuncs:    failGetNode,
			wantErr:                   "unable to get Node test: the server is currently unable to handle the request",
			wantDeletingReason:        clusterv1.MachineDeletingDrainingNodeReason,
			wantDeletingMessage:       "Error draining Node, please check controller logs for errors",
			wantMachineStatusDeletion: &clusterv1.MachineDeletionStatus{NodeDrainStartTime: metav1.Time{Time: anyTime}},
			wantEvents:                []string{`Warning FailedDrainNode error draining Machine's node "test": unable to get Node test: the server is currently unable to handle the request`},
		},
		{
			name:         "Wait for volume detach if volumes are still attached to the Node",
			infraMachine: infraMachine,
			machineStatusDeletion: &clusterv1.MachineDeletionStatus{
				NodeDrainStartTime:               metav1.Time{Time: nodeDrainStartTime},
				WaitForNodeVolumeDetachStartTime: metav1.Time{Time: waitForVolumeDetachStartTime},
			},
			node:               nodeWithVolumesAttached,
			remoteObjects:      []client.Object{volumeAttachment, persistentVolume},
			wantResult:         ctrl.Result{RequeueAfter: waitForVolumeDetachRetryInterval},
			wantDeletingReason: clusterv1.MachineDeletingWaitingForVolumeDetachReason,
			wantDeletingMessage: `Waiting for Node volumes to be detached (started at 2024-11-09T16:13:59Z):
* PersistentVolumeClaims: default/test-pvc`,
			wantMachineStatusDeletion: &clusterv1.MachineDeletionStatus{
				NodeDrainStartTime:               metav1.Time{Time: anyTime},
				WaitForNodeVolumeDetachStartTime: metav1.Time{Time: anyTime},
			},
			wantEvents:             []string{`Normal SuccessfulDrainNode success draining Machine's node "test"`},
			wantDeferNextReconcile: waitForVolumeDetachRetryInterval,
			wantNodeCordoned:       true,
		},
		{
			name:                   "Fail when waiting for volume detach fails",
			infraMachine:           infraMachine,
			remoteInterceptorFuncs: failListVolumeAttachments,
			wantErr:                "failed to list VolumeAttachments: volumeattachments.storage.k8s.io is forbidden: RBAC: access denied",
			wantDeletingReason:     clusterv1.MachineDeletingWaitingForVolumeDetachReason,
			wantDeletingMessage:    "Error waiting for volumes to be detached from Node, please check controller logs for errors",
			wantMachineStatusDeletion: &clusterv1.MachineDeletionStatus{
				NodeDrainStartTime:               metav1.Time{Time: anyTime},
				WaitForNodeVolumeDetachStartTime: metav1.Time{Time: anyTime},
			},
			wantEvents: []string{
				`Normal SuccessfulDrainNode success draining Machine's node "test"`,
				`Warning FailedWaitForVolumeDetach error waiting for node volumes detaching, Machine's node "test": failed to list VolumeAttachments: volumeattachments.storage.k8s.io is forbidden: RBAC: access denied`,
			},
			wantNodeCordoned: true,
		},
		{
			name: "Wait for pre-terminate hooks",
			annotations: map[string]string{
				"pre-terminate.delete.hook.machine.cluster.x-k8s.io": "",
			},
			wantDeletingReason:        clusterv1.MachineDeletingWaitingForPreTerminateHookReason,
			wantDeletingMessage:       "Waiting for pre-terminate hooks to succeed (hooks: pre-terminate.delete.hook.machine.cluster.x-k8s.io)",
			wantMachineStatusDeletion: &clusterv1.MachineDeletionStatus{WaitForPreTerminateHookStartTime: metav1.Time{Time: anyTime}},
		},
		{
			name:                "Delete infra machine after drain and wait for volume detach are completed",
			infraMachine:        infraMachine,
			wantDeletingReason:  clusterv1.MachineDeletingWaitingForInfrastructureDeletionReason,
			wantDeletingMessage: "Waiting for GenericInfrastructureMachine to be deleted",
			wantMachineStatusDeletion: &clusterv1.MachineDeletionStatus{
				NodeDrainStartTime:               metav1.Time{Time: anyTime},
				WaitForNodeVolumeDetachStartTime: metav1.Time{Time: anyTime},
			},
			wantEvents: []string{
				`Normal SuccessfulDrainNode success draining Machine's node "test"`,
				`Normal NodeVolumesDetached success waiting for node volumes detaching Machine's node "test"`,
			},
			wantNodeCordoned:        true,
			wantInfraMachineDeleted: true,
		},
		{
			name:                "Wait for infra machine deletion without deleting it again if it is already being deleted",
			infraMachine:        infraMachineDeleting,
			wantDeletingReason:  clusterv1.MachineDeletingWaitingForInfrastructureDeletionReason,
			wantDeletingMessage: "Waiting for GenericInfrastructureMachine to be deleted",
		},
		{
			name:                "Fail when deleting the infra machine fails",
			annotations:         excludeDrainAndVolumeDetach,
			infraMachine:        infraMachine,
			interceptorFuncs:    failDelete,
			wantErr:             `failed to delete GenericInfrastructureMachine "infra-config1" for Machine "test" in namespace "default": genericinfrastructuremachines.infrastructure.cluster.x-k8s.io "infra-config1" is forbidden: RBAC: access denied`,
			wantDeletingReason:  clusterv1.MachineDeletingInternalErrorReason,
			wantDeletingMessage: "Failed to delete GenericInfrastructureMachine, please check controller logs for errors",
		},
		{
			name:                       "Delete bootstrap config if infra machine is not found",
			bootstrapConfig:            bootstrapConfig,
			wantDeletingReason:         clusterv1.MachineDeletingWaitingForBootstrapDeletionReason,
			wantDeletingMessage:        "Waiting for GenericBootstrapConfig to be deleted",
			wantBootstrapConfigDeleted: true,
		},
		{
			name:                "Fail when deleting the bootstrap config fails",
			bootstrapConfig:     bootstrapConfig,
			interceptorFuncs:    failDelete,
			wantErr:             `failed to delete GenericBootstrapConfig "bootstrap-config1" for Machine "test" in namespace "default": genericbootstrapconfigs.bootstrap.cluster.x-k8s.io "bootstrap-config1" is forbidden: RBAC: access denied`,
			wantDeletingReason:  clusterv1.MachineDeletingInternalErrorReason,
			wantDeletingMessage: "Failed to delete GenericBootstrapConfig, please check controller logs for errors",
		},
		{
			name: "Complete deletion by deleting the Node and removing the finalizer, drain and volume detach are skipped if infra machine is not found",
			node: nodeWithVolumesAttached,
			remoteObjects: []client.Object{
				deploymentPod,
				volumeAttachment,
				persistentVolume,
			},
			wantDeletingReason:        clusterv1.MachineDeletingDeletionCompletedReason,
			wantDeletingMessage:       "Deletion completed",
			wantFinalizerRemoved:      true,
			wantMachineStatusDeletion: &clusterv1.MachineDeletionStatus{NodeDeletionStartTime: metav1.Time{Time: anyTime}},
			wantNodeDeleted:           true,
		},
		{
			name:                    "Skip drain and volume detach if Node deletion is not allowed",
			clusterDeleted:          true,
			infraMachine:            infraMachine,
			wantDeletingReason:      clusterv1.MachineDeletingWaitingForInfrastructureDeletionReason,
			wantDeletingMessage:     "Waiting for GenericInfrastructureMachine to be deleted",
			wantInfraMachineDeleted: true,
		},
		{
			name:                 "Complete deletion without deleting the Node if Node deletion is not allowed",
			clusterDeleted:       true,
			wantDeletingReason:   clusterv1.MachineDeletingDeletionCompletedReason,
			wantDeletingMessage:  "Deletion completed",
			wantFinalizerRemoved: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			m := testMachine.DeepCopy()
			m.Annotations = tc.annotations
			if tc.machineStatusDeletion != nil {
				m.Status.Deletion = tc.machineStatusDeletion.DeepCopy()
			}

			cluster := testCluster.DeepCopy()
			if tc.clusterDeleted {
				cluster.DeletionTimestamp = &metav1.Time{Time: deletionTime.Add(time.Hour)}
			}

			targetNode := node
			if tc.node != nil {
				targetNode = tc.node
			}

			remoteObjs := []client.Object{
				targetNode,
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-namespace",
						Labels: map[string]string{
							"kubernetes.io/metadata.name": "test-namespace",
						},
					},
				},
			}
			remoteObjs = append(remoteObjs, tc.remoteObjects...)

			remoteClient := fake.NewClientBuilder().
				WithIndex(&corev1.Pod{}, "spec.nodeName", podByNodeName).
				WithObjects(remoteObjs...).
				Build()

			objs := []client.Object{m, cpmachine1}
			// Note: infraMachine and bootstrapConfig are deleted via Unstructured, so they are created as such.
			infraMachineGVK := builder.InfrastructureGroupVersion.WithKind(builder.GenericInfrastructureMachineKind)
			if tc.infraMachine != nil {
				objs = append(objs, contractapi.ToUnstructuredForDelete(infraMachineGVK, tc.infraMachine))
			}
			bootstrapConfigGVK := builder.BootstrapGroupVersion.WithKind(builder.GenericBootstrapConfigKind)
			if tc.bootstrapConfig != nil {
				objs = append(objs, contractapi.ToUnstructuredForDelete(bootstrapConfigGVK, tc.bootstrapConfig))
			}

			// Note: Using fakeScheme instead of the default global scheme, because the fake client adds the Unstructured
			// kinds to the scheme on Delete and the global scheme is concurrently used by the envtest manager.
			fakeClient := fake.NewClientBuilder().
				WithScheme(fakeScheme).
				WithObjects(objs...).
				WithStatusSubresource(&clusterv1.Machine{}).
				Build()

			fc := capicontrollerutil.NewFakeController()
			recorder := record.NewFakeRecorder(10)

			r := &Reconciler{
				// Note: The interceptors are only used by the Reconciler. The assertions below use the clients without interceptors.
				Client:       interceptor.NewClient(fakeClient, tc.interceptorFuncs),
				ClusterCache: clustercache.NewFakeClusterCache(interceptor.NewClient(remoteClient, tc.remoteInterceptorFuncs), client.ObjectKeyFromObject(&testCluster)),
				controller:   fc,
				recorder:     recorder,
			}

			s := &scope{
				cluster:                   cluster,
				machine:                   m,
				infraMachineIsNotFound:    tc.infraMachine == nil,
				infraMachine:              tc.infraMachine,
				infraMachineGVK:           infraMachineGVK,
				bootstrapConfigIsNotFound: tc.bootstrapConfig == nil,
				bootstrapConfig:           tc.bootstrapConfig,
				bootstrapConfigGVK:        bootstrapConfigGVK,
			}
			res, err := r.reconcileDelete(ctx, s)

			g.Expect(res).To(BeComparableTo(tc.wantResult))
			if tc.wantErr == "" {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(Equal(tc.wantErr))
			}
			g.Expect(s.deletingReason).To(Equal(tc.wantDeletingReason))
			g.Expect(s.deletingMessage).To(Equal(tc.wantDeletingMessage))
			g.Expect(controllerutil.ContainsFinalizer(m, clusterv1.MachineFinalizer)).To(Equal(!tc.wantFinalizerRemoved))
			g.Expect(setAllTimesToAnyTime(m.Status.Deletion)).To(BeComparableTo(tc.wantMachineStatusDeletion))

			close(recorder.Events)
			var gotEvents []string
			for e := range recorder.Events {
				gotEvents = append(gotEvents, e)
			}
			g.Expect(gotEvents).To(Equal(tc.wantEvents))

			if tc.wantDeferNextReconcile == 0 {
				g.Expect(fc.Deferrals).To(BeEmpty())
			} else {
				g.Expect(fc.Deferrals).To(HaveKeyWithValue(
					reconcile.Request{NamespacedName: client.ObjectKeyFromObject(m)},
					BeTemporally("~", time.Now().Add(tc.wantDeferNextReconcile), 1*time.Second)),
				)
			}

			gotNode := &corev1.Node{}
			err = remoteClient.Get(ctx, client.ObjectKeyFromObject(targetNode), gotNode)
			if tc.wantNodeDeleted {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(gotNode.Spec.Unschedulable).To(Equal(tc.wantNodeCordoned))
			}

			if tc.infraMachine != nil {
				err := fakeClient.Get(ctx, client.ObjectKeyFromObject(tc.infraMachine), contractapi.ToUnstructuredForDelete(infraMachineGVK, tc.infraMachine))
				g.Expect(apierrors.IsNotFound(err)).To(Equal(tc.wantInfraMachineDeleted))
			}
			if tc.bootstrapConfig != nil {
				err := fakeClient.Get(ctx, client.ObjectKeyFromObject(tc.bootstrapConfig), contractapi.ToUnstructuredForDelete(bootstrapConfigGVK, tc.bootstrapConfig))
				g.Expect(apierrors.IsNotFound(err)).To(Equal(tc.wantBootstrapConfigDeleted))
			}
		})
	}
}

// anyTime is used to compare MachineDeletionStatus without depending on the exact time a field has been set.
var anyTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// setAllTimesToAnyTime returns a copy of status in which all times that are set are replaced with anyTime.
func setAllTimesToAnyTime(status *clusterv1.MachineDeletionStatus) *clusterv1.MachineDeletionStatus {
	if status == nil {
		return nil
	}
	status = status.DeepCopy()
	for _, t := range []*metav1.Time{
		&status.NodeDrainStartTime,
		&status.WaitForNodeVolumeDetachStartTime,
		&status.WaitForPreDrainHookStartTime,
		&status.WaitForPreTerminateHookStartTime,
		&status.NodeDeletionStartTime,
	} {
		if !t.IsZero() {
			t.Time = anyTime
		}
	}
	return status
}
