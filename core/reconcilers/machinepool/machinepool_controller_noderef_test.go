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

package machinepool

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

func TestMachinePoolDeleteRetiredNodes(t *testing.T) {
	tests := []struct {
		name           string
		nodeRefs       []corev1.ObjectReference
		providerIDList []string
		noProviderID   bool
		wantDeleted    bool
	}{
		{
			name:           "delete the referenced retired node",
			nodeRefs:       []corev1.ObjectReference{{Name: "node-1", UID: "uid-1"}},
			providerIDList: []string{"test://active"},
			wantDeleted:    true,
		},
		{
			name:           "preserve a node whose provider ID is still in the pool",
			nodeRefs:       []corev1.ObjectReference{{Name: "node-1", UID: "uid-1"}},
			providerIDList: []string{"", "test://retired"},
		},
		{
			name:         "preserve a node without a provider ID",
			nodeRefs:     []corev1.ObjectReference{{Name: "node-1", UID: "uid-1"}},
			noProviderID: true,
		},
		{
			name:     "preserve a replacement with the same name and a different UID",
			nodeRefs: []corev1.ObjectReference{{Name: "node-1", UID: "old-uid"}},
		},
		{
			name:     "preserve a node when the saved reference has no UID",
			nodeRefs: []corev1.ObjectReference{{Name: "node-1"}},
		},
		{
			name:     "ignore a reference to a node that no longer exists",
			nodeRefs: []corev1.ObjectReference{{Name: "missing", UID: "missing-uid"}},
		},
		{
			name:        "delete a referenced node when the pool has no provider IDs",
			nodeRefs:    []corev1.ObjectReference{{Name: "node-1", UID: "uid-1"}},
			wantDeleted: true,
		},
		{
			name: "skip a reused name and continue deleting retired nodes",
			nodeRefs: []corev1.ObjectReference{
				{Name: "node-2", UID: "old-uid"},
				{Name: "node-1", UID: "uid-1"},
			},
			wantDeleted: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: "uid-1"},
				Spec:       corev1.NodeSpec{ProviderID: "test://retired"},
			}
			if tt.noProviderID {
				node.Spec.ProviderID = ""
			}
			replacement := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node-2", UID: "replacement-uid"},
				Spec:       corev1.NodeSpec{ProviderID: "test://replacement"},
			}
			c := fake.NewClientBuilder().WithObjects(node, replacement).Build()
			r := &Reconciler{}
			g.Expect(r.deleteRetiredNodes(ctx, c, tt.nodeRefs, tt.providerIDList)).To(Succeed())
			err := c.Get(ctx, client.ObjectKeyFromObject(node), &corev1.Node{})
			if tt.wantDeleted {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(replacement), &corev1.Node{})).To(Succeed())
		})
	}
}

func TestMachinePoolDeleteRetiredNodesWithConcurrentReplacement(t *testing.T) {
	g := NewWithT(t)
	c, err := client.NewWithWatch(env.Config, client.Options{Scheme: env.GetScheme()})
	g.Expect(err).ToNot(HaveOccurred())
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "retired-node-"},
		Spec:       corev1.NodeSpec{ProviderID: "test://retired"},
	}
	g.Expect(c.Create(ctx, node)).To(Succeed())
	t.Cleanup(func() {
		g.Expect(client.IgnoreNotFound(c.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node.Name}}))).To(Succeed())
	})
	replacement := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: node.Name},
		Spec:       corev1.NodeSpec{ProviderID: "test://replacement"},
	}
	racingClient := interceptor.NewClient(c, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			// Replace the Node after the reconciler's Get, before its Delete reaches the API server.
			g.Expect(c.Delete(ctx, obj)).To(Succeed())
			g.Expect(c.Create(ctx, replacement)).To(Succeed())
			return c.Delete(ctx, obj, opts...)
		},
	})
	r := &Reconciler{}
	err = r.deleteRetiredNodes(ctx, racingClient, []corev1.ObjectReference{{Name: node.Name, UID: node.UID}}, nil)
	g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "the API server must reject deletion of a different UID")
	got := &corev1.Node{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(replacement), got)).To(Succeed())
	g.Expect(got.UID).To(Equal(replacement.UID))
}

func TestMachinePoolGetNodeReference(t *testing.T) {
	r := &Reconciler{
		Client:   fake.NewClientBuilder().Build(),
		recorder: record.NewFakeRecorder(32),
	}
	nodeRefsMap := map[string]*corev1.Node{
		"aws://us-east-1/id-node-1": {
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
			Spec: corev1.NodeSpec{
				ProviderID: "aws://us-east-1/id-node-1",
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
		"aws://us-west-2/id-node-2": {
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-2",
			},
			Spec: corev1.NodeSpec{
				ProviderID: "aws://us-west-2/id-node-2",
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
		"aws://us-west-2/id-node-3": {
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-3",
			},
			Spec: corev1.NodeSpec{
				ProviderID: "aws://us-west-2/id-node-3",
			},
		},
		"gce://us-central1/gce-id-node-2": {
			ObjectMeta: metav1.ObjectMeta{
				Name: "gce-node-2",
			},
			Spec: corev1.NodeSpec{
				ProviderID: "gce://us-central1/gce-id-node-2",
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
		"azure://westus2/id-node-4": {
			ObjectMeta: metav1.ObjectMeta{
				Name: "azure-node-4",
			},
			Spec: corev1.NodeSpec{
				ProviderID: "azure://westus2/id-node-4",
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
		"azure://westus2/id-nodepool1/0": {
			ObjectMeta: metav1.ObjectMeta{
				Name: "azure-nodepool1-0",
			},
			Spec: corev1.NodeSpec{
				ProviderID: "azure://westus2/id-nodepool1/0",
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
		"azure://westus2/id-nodepool2/0": {
			ObjectMeta: metav1.ObjectMeta{
				Name: "azure-nodepool2-0",
			},
			Spec: corev1.NodeSpec{
				ProviderID: "azure://westus2/id-nodepool2/0",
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
	}

	testCases := []struct {
		name            string
		providerIDList  []string
		expected        *getNodeReferencesResult
		err             error
		minReadySeconds int32
	}{
		{
			name:           "valid provider id, valid aws node",
			providerIDList: []string{"aws://us-east-1/id-node-1"},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{
					{Name: "node-1"},
				},
				available: 1,
				ready:     1,
			},
		},
		{
			name:           "valid provider id, valid aws node",
			providerIDList: []string{"aws://us-west-2/id-node-2"},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{
					{Name: "node-2"},
				},
				available: 1,
				ready:     1,
			},
		},
		{
			name:           "valid provider id, valid aws node, nodeReady condition set to false",
			providerIDList: []string{"aws://us-west-2/id-node-3"},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{
					{Name: "node-3"},
				},
				available: 0,
				ready:     0,
			},
		},
		{
			name:           "valid provider id, valid gce node",
			providerIDList: []string{"gce://us-central1/gce-id-node-2"},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{
					{Name: "gce-node-2"},
				},
				available: 1,
				ready:     1,
			},
		},
		{
			name:           "valid provider id, valid azure node",
			providerIDList: []string{"azure://westus2/id-node-4"},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{
					{Name: "azure-node-4"},
				},
				available: 1,
				ready:     1,
			},
		},
		{
			name:           "valid provider ids, valid azure and aws nodes",
			providerIDList: []string{"aws://us-east-1/id-node-1", "azure://westus2/id-node-4"},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{
					{Name: "node-1"},
					{Name: "azure-node-4"},
				},
				available: 2,
				ready:     2,
			},
		},
		{
			name:           "valid provider id, no node found",
			providerIDList: []string{"aws:///id-node-100"},
			expected:       nil,
			err:            errNoAvailableNodes,
		},
		{
			name:           "no provider id, no node found",
			providerIDList: []string{},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{},
				available:  0,
				ready:      0,
			},
		},
		{
			name:           "valid provider id with non-unique instance id, valid azure node",
			providerIDList: []string{"azure://westus2/id-nodepool1/0"},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{
					{Name: "azure-nodepool1-0"},
				},
				available: 1,
				ready:     1,
			},
		},
		{
			name:           "valid provider ids with same instance ids, valid azure nodes",
			providerIDList: []string{"azure://westus2/id-nodepool1/0", "azure://westus2/id-nodepool2/0"},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{
					{Name: "azure-nodepool1-0"},
					{Name: "azure-nodepool2-0"},
				},
				available: 2,
				ready:     2,
			},
		},
		{
			name:           "valid provider id, valid aws node, with minReadySeconds",
			providerIDList: []string{"aws://us-east-1/id-node-1"},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{{Name: "node-1"}},
				available:  0,
				ready:      1,
			},
			minReadySeconds: 20,
		},
		{
			name:           "valid provider id, valid aws node, with minReadySeconds equals 0",
			providerIDList: []string{"aws://us-east-1/id-node-1"},
			expected: &getNodeReferencesResult{
				references: []corev1.ObjectReference{{Name: "node-1"}},
				available:  1,
				ready:      1,
			},
			minReadySeconds: 0,
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)

			result, err := r.getNodeReferences(ctx, test.providerIDList, test.minReadySeconds, nodeRefsMap)
			if test.err == nil {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err).To(Equal(test.err), "Expected error %v, got %v", test.err, err)
			}

			if test.expected == nil && len(result.references) == 0 {
				return
			}

			g.Expect(result.references).To(HaveLen(len(test.expected.references)), "Expected NodeRef count to be %v, got %v", len(result.references), len(test.expected.references))

			g.Expect(result.available).To(Equal(test.expected.available), "Expected available node count to be %v, got %v", test.expected.available, result.available)
			g.Expect(result.ready).To(Equal(test.expected.ready), "Expected ready node count to be %v, got %v", test.expected.ready, result.ready)

			for n := range test.expected.references {
				g.Expect(result.references[n].Name).To(Equal(test.expected.references[n].Name), "Expected NodeRef's name to be %v, got %v", result.references[n].Name, test.expected.references[n].Name)
				g.Expect(result.references[n].Namespace).To(Equal(test.expected.references[n].Namespace), "Expected NodeRef's namespace to be %v, got %v", result.references[n].Namespace, test.expected.references[n].Namespace)
			}
		})
	}
}

func TestMachinePoolPatchNodes(t *testing.T) {
	r := &Reconciler{
		Client:   fake.NewClientBuilder().Build(),
		recorder: record.NewFakeRecorder(32),
	}

	nodeList := []client.Object{
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
			Spec: corev1.NodeSpec{
				ProviderID: "aws://us-east-1/id-node-1",
				Taints: []corev1.Taint{
					clusterv1.NodeUninitializedTaint,
				},
			},
		},
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-2",
				Annotations: map[string]string{
					"foo": "bar",
				},
			},
			Spec: corev1.NodeSpec{
				ProviderID: "aws://us-west-2/id-node-2",
				Taints: []corev1.Taint{
					{
						Key:   "some-other-taint",
						Value: "SomeEffect",
					},
					clusterv1.NodeUninitializedTaint,
				},
			},
		},
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-3",
				Annotations: map[string]string{
					"cluster.x-k8s.io/cluster-name":      "cluster-1",
					"cluster.x-k8s.io/cluster-namespace": "my-namespace",
					"cluster.x-k8s.io/owner-kind":        "MachinePool",
					"cluster.x-k8s.io/owner-name":        "machinepool-3",
				},
			},
			Spec: corev1.NodeSpec{
				ProviderID: "aws://us-west-2/id-node-3",
				Taints: []corev1.Taint{
					{
						Key:   "some-other-taint",
						Value: "SomeEffect",
					},
					clusterv1.NodeUninitializedTaint,
				},
			},
		},
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-4",
				Annotations: map[string]string{
					"cluster.x-k8s.io/cluster-name":      "cluster-1",
					"cluster.x-k8s.io/cluster-namespace": "my-namespace",
				},
			},
			Spec: corev1.NodeSpec{
				ProviderID: "aws://us-west-2/id-node-4",
				Taints: []corev1.Taint{
					{
						Key:   "some-other-taint",
						Value: "SomeEffect",
					},
				},
			},
		},
	}

	testCases := []struct {
		name             string
		machinePool      *clusterv1.MachinePool
		infraMachinePool *unstructured.Unstructured
		nodeRefs         []corev1.ObjectReference
		expectedNodes    []corev1.Node
		err              error
	}{
		{
			name: "Node with uninitialized taint should be patched when MachinePool has no Machines",
			machinePool: &clusterv1.MachinePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "machinepool-1",
					Namespace: "my-namespace",
				},
				Spec: clusterv1.MachinePoolSpec{
					ClusterName:    "cluster-1",
					ProviderIDList: []string{"aws://us-east-1/id-node-1"},
				},
			},
			infraMachinePool: &unstructured.Unstructured{
				Object: map[string]any{},
			},
			nodeRefs: []corev1.ObjectReference{
				{Name: "node-1"},
			},
			expectedNodes: []corev1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-1",
						Annotations: map[string]string{
							"cluster.x-k8s.io/cluster-name":      "cluster-1",
							"cluster.x-k8s.io/cluster-namespace": "my-namespace",
							"cluster.x-k8s.io/owner-kind":        "MachinePool",
							"cluster.x-k8s.io/owner-name":        "machinepool-1",
						},
					},
					Spec: corev1.NodeSpec{
						Taints: nil,
					},
				},
			},
		},
		{
			name: "Node with uninitialized taint should not be patched when MachinePool has Machines",
			machinePool: &clusterv1.MachinePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "machinepool-with-machines",
					Namespace: "my-namespace",
				},
				Spec: clusterv1.MachinePoolSpec{
					ClusterName:    "cluster-1",
					ProviderIDList: []string{"aws://us-east-1/id-node-1"},
				},
			},
			infraMachinePool: &unstructured.Unstructured{
				Object: map[string]any{
					"status": map[string]any{
						"infrastructureMachineKind": "DockerMachine",
					},
				},
			},
			nodeRefs: []corev1.ObjectReference{
				{Name: "node-1"},
			},
			expectedNodes: []corev1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-1",
						Annotations: map[string]string{
							"cluster.x-k8s.io/cluster-name":      "cluster-1",
							"cluster.x-k8s.io/cluster-namespace": "my-namespace",
							"cluster.x-k8s.io/owner-kind":        "MachinePool",
							"cluster.x-k8s.io/owner-name":        "machinepool-with-machines",
						},
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							clusterv1.NodeUninitializedTaint,
						},
					},
				},
			},
		},
		{
			name: "Node with existing annotations and taints should be patched",
			machinePool: &clusterv1.MachinePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "machinepool-2",
					Namespace: "my-namespace",
				},
				Spec: clusterv1.MachinePoolSpec{
					ClusterName:    "cluster-1",
					ProviderIDList: []string{"aws://us-west-2/id-node-2"},
				},
			},
			nodeRefs: []corev1.ObjectReference{
				{Name: "node-2"},
				{Name: "node-3"},
				{Name: "node-4"},
			},
			expectedNodes: []corev1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-2",
						Annotations: map[string]string{
							"cluster.x-k8s.io/cluster-name":      "cluster-1",
							"cluster.x-k8s.io/cluster-namespace": "my-namespace",
							"cluster.x-k8s.io/owner-kind":        "MachinePool",
							"cluster.x-k8s.io/owner-name":        "machinepool-2",
							"foo":                                "bar",
						},
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							{
								Key:   "some-other-taint",
								Value: "SomeEffect",
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-3",
						Annotations: map[string]string{
							"cluster.x-k8s.io/cluster-name":      "cluster-1",
							"cluster.x-k8s.io/cluster-namespace": "my-namespace",
							"cluster.x-k8s.io/owner-kind":        "MachinePool",
							"cluster.x-k8s.io/owner-name":        "machinepool-2",
						},
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							{
								Key:   "some-other-taint",
								Value: "SomeEffect",
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-4",
						Annotations: map[string]string{
							"cluster.x-k8s.io/cluster-name":      "cluster-1",
							"cluster.x-k8s.io/cluster-namespace": "my-namespace",
							"cluster.x-k8s.io/owner-kind":        "MachinePool",
							"cluster.x-k8s.io/owner-name":        "machinepool-2",
						},
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							{
								Key:   "some-other-taint",
								Value: "SomeEffect",
							},
						},
					},
				},
			},
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)

			fakeClient := fake.NewClientBuilder().WithObjects(nodeList...).Build()

			s := &scope{
				machinePool:      test.machinePool,
				infraMachinePool: test.infraMachinePool,
			}

			err := r.patchNodes(ctx, fakeClient, test.nodeRefs, s)
			if test.err == nil {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err).To(Equal(test.err), "Expected error %v, got %v", test.err, err)
			}

			// Check that the nodes have the desired taints and annotations
			for _, expected := range test.expectedNodes {
				node := &corev1.Node{}
				err := fakeClient.Get(ctx, client.ObjectKey{Name: expected.Name}, node)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(node.Annotations).To(Equal(expected.Annotations))
				g.Expect(node.Spec.Taints).To(BeComparableTo(expected.Spec.Taints))
			}
		})
	}
}
