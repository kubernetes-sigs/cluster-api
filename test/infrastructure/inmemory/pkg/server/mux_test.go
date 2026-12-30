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

package server

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	pkgerrors "github.com/pkg/errors"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	cloudv1 "sigs.k8s.io/cluster-api/test/infrastructure/inmemory/pkg/cloud/api/v1alpha1"
	inmemoryruntime "sigs.k8s.io/cluster-api/test/infrastructure/inmemory/pkg/runtime"
	inmemoryapi "sigs.k8s.io/cluster-api/test/infrastructure/inmemory/pkg/server/api"
	inmemoryproxy "sigs.k8s.io/cluster-api/test/infrastructure/inmemory/pkg/server/proxy"
	"sigs.k8s.io/cluster-api/util/certs"
)

var (
	ctx    = context.Background()
	scheme = runtime.NewScheme()

	m            sync.Mutex
	portSelector = int32(0)
)

func init() {
	_ = metav1.AddMetaToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = storagev1.AddToScheme(scheme)

	ctrl.SetLogger(klog.Background())
}

func getCustomPorts() CustomPorts {
	m.Lock()
	defer m.Unlock()
	portSelector++
	return CustomPorts{
		// NOTE: make sure to use ports different than other tests, so we can run tests in parallel
		MinPort:   DefaultMinPort + 100*portSelector,
		MaxPort:   DefaultMinPort + 100*portSelector + 99,
		DebugPort: DefaultDebugPort + portSelector,
	}
}

func TestMux(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	manager := inmemoryruntime.NewManager(scheme)

	wcl := "workload-cluster"
	host := "127.0.0.1"
	wcmux, err := NewWorkloadClustersMux(manager, host, getCustomPorts())
	g.Expect(err).ToNot(HaveOccurred())
	defer func() { _ = wcmux.Shutdown(ctx) }()

	listener, err := wcmux.InitWorkloadClusterListener(wcl, 0)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(listener.Host()).To(Equal(host))
	g.Expect(listener.Port()).ToNot(BeZero())

	caCert, caKey, err := newCertificateAuthority()
	g.Expect(err).ToNot(HaveOccurred())

	etcdCert, etcdKey, err := newCertificateAuthority()
	g.Expect(err).ToNot(HaveOccurred())

	apiServerPod1 := "apiserver1"
	err = wcmux.AddAPIServer(wcl, apiServerPod1, caCert, caKey)
	g.Expect(err).ToNot(HaveOccurred())

	etcdPodMember1 := "etcd1"
	err = wcmux.AddEtcdMember(wcl, etcdPodMember1, etcdCert, etcdKey)
	g.Expect(err).ToNot(HaveOccurred())

	apiServerPod2 := "apiserver2"
	err = wcmux.AddAPIServer(wcl, apiServerPod2, caCert, caKey)
	g.Expect(err).ToNot(HaveOccurred())

	etcdPodMember2 := "etcd2"
	err = wcmux.AddEtcdMember(wcl, etcdPodMember2, etcdCert, etcdKey)
	g.Expect(err).ToNot(HaveOccurred())

	err = wcmux.DeleteAPIServer(wcl, apiServerPod2)
	g.Expect(err).ToNot(HaveOccurred())

	err = wcmux.DeleteEtcdMember(wcl, etcdPodMember2)
	g.Expect(err).ToNot(HaveOccurred())

	err = wcmux.DeleteAPIServer(wcl, apiServerPod1)
	g.Expect(err).ToNot(HaveOccurred())

	err = wcmux.DeleteEtcdMember(wcl, etcdPodMember1)
	g.Expect(err).ToNot(HaveOccurred())

	err = wcmux.DeleteWorkloadClusterListener(wcl)
	g.Expect(err).ToNot(HaveOccurred())
}

func TestAPI_DebugHandler(t *testing.T) {
	g := NewWithT(t)

	ports := getCustomPorts()
	wcmux, _ := setupWorkloadClusterListener(g, ports)
	defer func() { _ = wcmux.Shutdown(ctx) }()

	debugBaseURL := fmt.Sprintf("http://127.0.0.1:%d", ports.DebugPort)
	namespace, name := "default", "workload-cluster1"
	resourceGroup := klog.KRef(namespace, name).String()

	err := wcmux.RegisterResourceGroup("workload-cluster1-controlPlaneEndpoint", resourceGroup)
	g.Expect(err).ToNot(HaveOccurred())

	t.Run("ping", func(t *testing.T) {
		g := NewWithT(t)

		resp, err := http.Get(debugBaseURL + "/") //nolint:noctx
		g.Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))

		body, err := io.ReadAll(resp.Body)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(strings.TrimSpace(string(body))).To(Equal(`"ok"`))
	})

	t.Run("listeners", func(t *testing.T) {
		g := NewWithT(t)

		resp, err := http.Get(debugBaseURL + "/listeners") //nolint:noctx
		g.Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))

		listeners := map[string]string{}
		g.Expect(json.NewDecoder(resp.Body).Decode(&listeners)).To(Succeed())
		g.Expect(listeners).To(HaveKey("workload-cluster1-controlPlaneEndpoint"))
	})

	t.Run("getListener for an unknown cluster returns 404", func(t *testing.T) {
		g := NewWithT(t)

		resp, err := http.Get(debugBaseURL + "/namespaces/default/clusters/does-not-exist") //nolint:noctx
		g.Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		g.Expect(resp.StatusCode).To(Equal(http.StatusNotFound))
	})

	t.Run("getListener for a registered cluster", func(t *testing.T) {
		g := NewWithT(t)

		resp, err := http.Get(fmt.Sprintf("%s/namespaces/%s/clusters/%s", debugBaseURL, namespace, name)) //nolint:noctx
		g.Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))

		info := &inmemoryapi.WorkloadClusterListenerDebugInfo{}
		g.Expect(json.NewDecoder(resp.Body).Decode(info)).To(Succeed())
		g.Expect(info.ResourceGroup).To(Equal(resourceGroup))
		g.Expect(info.ListenerActive).To(BeTrue())
		g.Expect(info.APIServers).To(ContainElement("kube-apiserver-1"))
		g.Expect(info.EtcdMembers).To(ContainElement("etcd-1"))
	})

	t.Run("startOrStopListener stops and restarts the listener", func(t *testing.T) {
		g := NewWithT(t)

		listenerURL := fmt.Sprintf("%s/namespaces/%s/clusters/%s/listener", debugBaseURL, namespace, name)

		resp, err := http.Post(listenerURL, "text/plain", strings.NewReader("stop")) //nolint:noctx,gosec
		g.Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))

		stoppedInfo := &inmemoryapi.WorkloadClusterListenerDebugInfo{}
		g.Expect(json.NewDecoder(resp.Body).Decode(stoppedInfo)).To(Succeed())
		g.Expect(stoppedInfo.ListenerActive).To(BeFalse())

		resp, err = http.Post(listenerURL, "text/plain", strings.NewReader("start")) //nolint:noctx,gosec
		g.Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))

		startedInfo := &inmemoryapi.WorkloadClusterListenerDebugInfo{}
		g.Expect(json.NewDecoder(resp.Body).Decode(startedInfo)).To(Succeed())
		g.Expect(startedInfo.ListenerActive).To(BeTrue())
	})
}

func TestAPI_corev1_CRUD(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	defer func() { _ = wcmux.Shutdown(ctx) }()

	c, err := getDirectClient(restConfig)
	g.Expect(err).ToNot(HaveOccurred())

	// create

	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "foo"},
	}
	err = c.Create(ctx, n)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(n.UID).ToNot(BeEmpty())

	// list

	nl := &corev1.NodeList{}
	err = c.List(ctx, nl)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(nl.Items).To(HaveLen(1))
	g.Expect(nl.Items[0].Name).To(Equal("foo"))

	// list with nodeName selector on pod
	g.Expect(c.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "bar", Namespace: metav1.NamespaceDefault},
		Spec:       corev1.PodSpec{NodeName: n.Name},
	})).To(Succeed())
	g.Expect(c.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "labelSelectedPod", Namespace: metav1.NamespaceDefault, Labels: map[string]string{"name": "labelSelectedPod"}},
	})).To(Succeed())

	pl := &corev1.PodList{}
	nodeNameSelector := &client.ListOptions{
		FieldSelector: fields.SelectorFromSet(fields.Set{"spec.nodeName": n.Name}),
	}
	g.Expect(c.List(ctx, pl, nodeNameSelector)).To(Succeed())
	g.Expect(pl.Items).To(HaveLen(1))
	g.Expect(pl.Items[0].Name).To(Equal("bar"))

	// list with label selector on pod
	labelSelector := &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{"name": "labelSelectedPod"}),
	}
	g.Expect(c.List(ctx, pl, labelSelector)).To(Succeed())
	g.Expect(pl.Items).To(HaveLen(1))
	g.Expect(pl.Items[0].Name).To(Equal("labelSelectedPod"))

	// get
	n = &corev1.Node{}
	err = c.Get(ctx, client.ObjectKey{Name: "foo"}, n)
	g.Expect(err).ToNot(HaveOccurred())

	// patch

	n2 := n.DeepCopy()
	n2.Annotations = map[string]string{"foo": "bar"}
	err = c.Patch(ctx, n2, client.MergeFrom(n))
	g.Expect(err).ToNot(HaveOccurred())

	n3 := n2.DeepCopy()
	taints := []corev1.Taint{{Key: "foo"}}

	n3.Spec.Taints = taints
	err = c.Patch(ctx, n3, client.StrategicMergeFrom(n2))
	g.Expect(err).ToNot(HaveOccurred())

	node := &corev1.Node{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(n3), node)).To(Succeed())
	g.Expect(node.Spec.Taints).To(BeComparableTo(taints))

	// delete

	err = c.Delete(ctx, n)
	g.Expect(err).ToNot(HaveOccurred())
}

func TestAPI_corev1_Status(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	defer func() { _ = wcmux.Shutdown(ctx) }()

	c, err := getDirectClient(restConfig)
	g.Expect(err).ToNot(HaveOccurred())

	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "foo"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
			},
		},
	}
	g.Expect(c.Create(ctx, n)).To(Succeed())

	// get status

	node := &corev1.Node{}
	g.Expect(c.SubResource("status").Get(ctx, n, node)).To(Succeed())
	g.Expect(node.Status.Conditions).To(BeComparableTo(n.Status.Conditions))

	// update status

	n2 := node.DeepCopy()
	n2.Status.Conditions[0].Status = corev1.ConditionFalse
	g.Expect(c.Status().Update(ctx, n2)).To(Succeed())

	node = &corev1.Node{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(n), node)).To(Succeed())
	g.Expect(node.Status.Conditions).To(BeComparableTo(n2.Status.Conditions))

	// patch status

	n3 := node.DeepCopy()
	n3.Status.Conditions[0].Status = corev1.ConditionTrue
	g.Expect(c.Status().Patch(ctx, n3, client.MergeFrom(node))).To(Succeed())

	node = &corev1.Node{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(n), node)).To(Succeed())
	g.Expect(node.Status.Conditions).To(BeComparableTo(n3.Status.Conditions))
}

func TestAPI_corev1_Discovery(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	defer func() { _ = wcmux.Shutdown(ctx) }()

	discoveryClient, err := discovery.NewDiscoveryClientForConfig(restConfig)
	g.Expect(err).ToNot(HaveOccurred())

	resources, err := discoveryClient.ServerResourcesForGroupVersion("v1")
	g.Expect(err).ToNot(HaveOccurred())

	verbsByResource := map[string][]string{}
	for _, r := range resources.APIResources {
		verbsByResource[r.Name] = r.Verbs
	}
	g.Expect(verbsByResource).To(HaveKey("nodes"))
	// Note: The API server serves all these verbs for every resource, so discovery must advertise them.
	g.Expect(verbsByResource["nodes"]).To(ConsistOf("create", "delete", "deletecollection", "get", "list", "patch", "update", "watch"))
}

func TestAPI_errors(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	t.Cleanup(func() { _ = wcmux.Shutdown(ctx) })

	httpClient, err := rest.HTTPClientFor(restConfig)
	g.Expect(err).ToNot(HaveOccurred())

	tests := []struct {
		name               string
		method             string
		path               string
		contentType        string
		body               string
		wantCode           int
		wantReason         metav1.StatusReason
		wantMessageContain string
	}{
		{
			name:               "get of a resource that is not served is not found",
			method:             http.MethodGet,
			path:               "/api/v1/unknownthings/foo",
			wantCode:           http.StatusNotFound,
			wantReason:         metav1.StatusReasonNotFound,
			wantMessageContain: "unknownthings",
		},
		{
			name:               "list of a group that is not served is not found",
			method:             http.MethodGet,
			path:               "/apis/unknown.example.com/v1/things",
			wantCode:           http.StatusNotFound,
			wantReason:         metav1.StatusReasonNotFound,
			wantMessageContain: "unknown.example.com",
		},
		{
			name:               "discovery of a group that is not served is not found",
			method:             http.MethodGet,
			path:               "/apis/unknown.example.com/v1",
			wantCode:           http.StatusNotFound,
			wantReason:         metav1.StatusReasonNotFound,
			wantMessageContain: "unknown.example.com",
		},
		{
			name:               "get of a missing object is not found",
			method:             http.MethodGet,
			path:               "/api/v1/nodes/missing",
			wantCode:           http.StatusNotFound,
			wantReason:         metav1.StatusReasonNotFound,
			wantMessageContain: "missing",
		},
		{
			name:               "patch of a missing object is not found",
			method:             http.MethodPatch,
			path:               "/api/v1/nodes/missing",
			contentType:        string(types.MergePatchType),
			body:               `{"metadata":{"labels":{"foo":"bar"}}}`,
			wantCode:           http.StatusNotFound,
			wantReason:         metav1.StatusReasonNotFound,
			wantMessageContain: "missing",
		},
		{
			name:               "get of the status of a kind without status is not found",
			method:             http.MethodGet,
			path:               "/api/v1/namespaces/default/configmaps/foo/status",
			wantCode:           http.StatusNotFound,
			wantReason:         metav1.StatusReasonNotFound,
			wantMessageContain: "ConfigMap does not have a status subresource",
		},
		{
			name:               "patch of the status of a kind without status is not found",
			method:             http.MethodPatch,
			path:               "/api/v1/namespaces/default/configmaps/foo/status",
			contentType:        string(types.MergePatchType),
			body:               `{"data":{"foo":"bar"}}`,
			wantCode:           http.StatusNotFound,
			wantReason:         metav1.StatusReasonNotFound,
			wantMessageContain: "ConfigMap does not have a status subresource",
		},
		{
			name:        "create with a body that cannot be decoded is a bad request",
			method:      http.MethodPost,
			path:        "/api/v1/nodes",
			contentType: runtime.ContentTypeJSON,
			body:        `{"not json`,
			wantCode:    http.StatusBadRequest,
			wantReason:  metav1.StatusReasonBadRequest,
		},
		{
			name:        "update with a body that cannot be decoded is a bad request",
			method:      http.MethodPut,
			path:        "/api/v1/nodes/foo",
			contentType: runtime.ContentTypeJSON,
			body:        `{"not json`,
			wantCode:    http.StatusBadRequest,
			wantReason:  metav1.StatusReasonBadRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			req, err := http.NewRequestWithContext(ctx, tt.method, restConfig.Host+tt.path, strings.NewReader(tt.body))
			g.Expect(err).ToNot(HaveOccurred())
			if tt.contentType != "" {
				req.Header.Set("Content-Type", tt.contentType)
			}

			resp, err := httpClient.Do(req)
			g.Expect(err).ToNot(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			g.Expect(resp.StatusCode).To(Equal(tt.wantCode))

			// Clients rely on the body being a Status object to build the error they return.
			status := &metav1.Status{}
			g.Expect(json.NewDecoder(resp.Body).Decode(status)).To(Succeed())
			g.Expect(status.Kind).To(Equal("Status"))
			g.Expect(status.APIVersion).To(Equal("v1"))
			g.Expect(status.Status).To(Equal(metav1.StatusFailure))
			g.Expect(status.Code).To(BeEquivalentTo(tt.wantCode))
			g.Expect(status.Reason).To(Equal(tt.wantReason))
			g.Expect(status.Message).To(ContainSubstring(tt.wantMessageContain))
		})
	}
}

func TestAPI_patchTypes(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	t.Cleanup(func() { _ = wcmux.Shutdown(ctx) })

	httpClient, err := rest.HTTPClientFor(restConfig)
	g.Expect(err).ToNot(HaveOccurred())

	// Note: Only merge patches and strategic merge patches are served, on the main and on the status endpoint.
	// The other patch types are rejected by the route, before the handler removes the fields a request cannot change.
	tests := []struct {
		name        string
		path        string
		contentType types.PatchType
		body        string
		wantCode    int
	}{
		{
			name:        "JSON patch on the main endpoint is not supported",
			path:        "/api/v1/nodes/foo",
			contentType: types.JSONPatchType,
			body:        `[{"op":"add","path":"/spec/providerID","value":"foo"}]`,
			wantCode:    http.StatusUnsupportedMediaType,
		},
		{
			name:        "JSON patch on the status endpoint is not supported",
			path:        "/api/v1/nodes/foo/status",
			contentType: types.JSONPatchType,
			body:        `[{"op":"add","path":"/status/nodeInfo/machineID","value":"foo"}]`,
			wantCode:    http.StatusUnsupportedMediaType,
		},
		{
			name:        "apply patch on the main endpoint is not supported",
			path:        "/api/v1/nodes/foo",
			contentType: types.ApplyPatchType,
			body:        `{"apiVersion":"v1","kind":"Node","metadata":{"name":"foo"}}`,
			wantCode:    http.StatusUnsupportedMediaType,
		},
		{
			name:        "apply patch on the status endpoint is not supported",
			path:        "/api/v1/nodes/foo/status",
			contentType: types.ApplyPatchType,
			body:        `{"apiVersion":"v1","kind":"Node","metadata":{"name":"foo"}}`,
			wantCode:    http.StatusUnsupportedMediaType,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			req, err := http.NewRequestWithContext(ctx, http.MethodPatch, restConfig.Host+tt.path, strings.NewReader(tt.body))
			g.Expect(err).ToNot(HaveOccurred())
			req.Header.Set("Content-Type", string(tt.contentType))

			resp, err := httpClient.Do(req)
			g.Expect(err).ToNot(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			g.Expect(resp.StatusCode).To(Equal(tt.wantCode))
		})
	}
}

func TestAPI_statusSubresource(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	t.Cleanup(func() { _ = wcmux.Shutdown(ctx) })

	c, err := getDirectClient(restConfig)
	g.Expect(err).ToNot(HaveOccurred())

	stringValue := func(i int) any { return fmt.Sprintf("value-%d", i) }
	// Note: The value is never zero because zero is omitted when serializing a status.
	intValue := func(i int) any { return int64(i + 1) }

	// Note: The test covers the four families of routes, cluster-scoped and namespaced resources of the core and of a named group.
	tests := []struct {
		name        string
		gvk         schema.GroupVersionKind
		namespace   string
		specField   []string
		statusField []string
		value       func(i int) any
	}{
		{
			name:        "core cluster-scoped resource",
			gvk:         corev1.SchemeGroupVersion.WithKind("Node"),
			specField:   []string{"spec", "providerID"},
			statusField: []string{"status", "nodeInfo", "machineID"},
			value:       stringValue,
		},
		{
			name:        "core namespaced resource",
			gvk:         corev1.SchemeGroupVersion.WithKind("Pod"),
			namespace:   metav1.NamespaceDefault,
			specField:   []string{"spec", "nodeName"},
			statusField: []string{"status", "message"},
			value:       stringValue,
		},
		{
			name:        "group cluster-scoped resource",
			gvk:         storagev1.SchemeGroupVersion.WithKind("VolumeAttachment"),
			specField:   []string{"spec", "nodeName"},
			statusField: []string{"status", "attachError", "message"},
			value:       stringValue,
		},
		{
			name:        "group namespaced resource",
			gvk:         appsv1.SchemeGroupVersion.WithKind("Deployment"),
			namespace:   metav1.NamespaceDefault,
			specField:   []string{"spec", "replicas"},
			statusField: []string{"status", "readyReplicas"},
			value:       intValue,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			newObject := func() *unstructured.Unstructured {
				obj := &unstructured.Unstructured{}
				obj.SetGroupVersionKind(tt.gvk)
				obj.SetName("foo")
				obj.SetNamespace(tt.namespace)
				return obj
			}
			getObject := func() *unstructured.Unstructured {
				obj := newObject()
				g.Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
				return obj
			}
			setFields := func(obj *unstructured.Unstructured, i int) {
				g.Expect(unstructured.SetNestedField(obj.Object, tt.value(i), tt.specField...)).To(Succeed())
				g.Expect(unstructured.SetNestedField(obj.Object, tt.value(i), tt.statusField...)).To(Succeed())
			}
			patchWithFields := func(i int, labels map[string]any) client.Patch {
				patch := map[string]any{}
				g.Expect(unstructured.SetNestedField(patch, tt.value(i), tt.specField...)).To(Succeed())
				g.Expect(unstructured.SetNestedField(patch, tt.value(i), tt.statusField...)).To(Succeed())
				if labels != nil {
					g.Expect(unstructured.SetNestedMap(patch, labels, "metadata", "labels")).To(Succeed())
				}
				patchData, err := json.Marshal(patch)
				g.Expect(err).ToNot(HaveOccurred())
				return client.RawPatch(types.MergePatchType, patchData)
			}
			expectFields := func(spec, status int) {
				obj := getObject()
				gotSpec, _, err := unstructured.NestedFieldNoCopy(obj.Object, tt.specField...)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(gotSpec).To(Equal(tt.value(spec)), "spec")
				gotStatus, _, err := unstructured.NestedFieldNoCopy(obj.Object, tt.statusField...)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(gotStatus).To(Equal(tt.value(status)), "status")
			}

			// Create => both spec and status are stored, like a real API server does for Nodes.
			obj := newObject()
			setFields(obj, 0)
			g.Expect(c.Create(ctx, obj)).To(Succeed())
			expectFields(0, 0)

			// Update on the main endpoint => the status in the request is ignored.
			obj = getObject()
			setFields(obj, 1)
			g.Expect(c.Update(ctx, obj)).To(Succeed())
			expectFields(1, 0)

			// Update on the status endpoint => the spec in the request is ignored.
			obj = getObject()
			setFields(obj, 2)
			g.Expect(c.Status().Update(ctx, obj)).To(Succeed())
			expectFields(1, 2)

			// Patch on the main endpoint => the status in the patch is ignored.
			obj = getObject()
			g.Expect(c.Patch(ctx, obj, patchWithFields(3, nil))).To(Succeed())
			expectFields(3, 2)

			// Patch on the main endpoint => the metadata can change.
			obj = getObject()
			g.Expect(c.Patch(ctx, obj, patchWithFields(3, map[string]any{"foo": "bar"}))).To(Succeed())
			g.Expect(getObject().GetLabels()).To(HaveKeyWithValue("foo", "bar"))

			// Patch on the status endpoint => the spec and the metadata in the patch are ignored.
			obj = getObject()
			g.Expect(c.Status().Patch(ctx, obj, patchWithFields(4, map[string]any{"foo": "changed", "baz": "qux"}))).To(Succeed())
			expectFields(3, 4)
			g.Expect(getObject().GetLabels()).To(Equal(map[string]string{"foo": "bar"}))

			// Update on the status endpoint => the metadata in the request is ignored.
			obj = getObject()
			setFields(obj, 5)
			obj.SetLabels(map[string]string{"foo": "changed"})
			g.Expect(c.Status().Update(ctx, obj)).To(Succeed())
			expectFields(3, 5)
			g.Expect(getObject().GetLabels()).To(Equal(map[string]string{"foo": "bar"}))

			// Update on the status endpoint with a stale resourceVersion => conflict, even if the metadata is ignored.
			stale := getObject()
			fresh := getObject()
			setFields(fresh, 6)
			g.Expect(c.Status().Update(ctx, fresh)).To(Succeed())
			setFields(stale, 7)
			g.Expect(apierrors.IsConflict(c.Status().Update(ctx, stale))).To(BeTrue())
			expectFields(3, 6)

			// Get on the status endpoint => returns the whole object.
			statusObj := newObject()
			g.Expect(c.SubResource("status").Get(ctx, newObject(), statusObj)).To(Succeed())
			g.Expect(statusObj.GetName()).To(Equal("foo"))
			g.Expect(statusObj.Object).To(HaveKey("spec"))
		})
	}
}

func TestAPI_rbacv1_CRUD(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	defer func() { _ = wcmux.Shutdown(ctx) }()

	c, err := getDirectClient(restConfig)
	g.Expect(err).ToNot(HaveOccurred())

	// create

	cr := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "foo"},
	}

	err = c.Create(ctx, cr)
	g.Expect(err).ToNot(HaveOccurred())

	// list

	crl := &rbacv1.ClusterRoleList{}
	err = c.List(ctx, crl)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(crl.Items).To(HaveLen(1))
	g.Expect(crl.Items[0].Name).To(Equal("foo"))

	// get

	err = c.Get(ctx, client.ObjectKey{Name: "foo"}, cr)
	g.Expect(err).ToNot(HaveOccurred())

	// patch

	cr2 := cr.DeepCopy()
	cr2.Annotations = map[string]string{"foo": "bar"}
	err = c.Patch(ctx, cr2, client.MergeFrom(cr))
	g.Expect(err).ToNot(HaveOccurred())

	// delete

	err = c.Delete(ctx, cr)
	g.Expect(err).ToNot(HaveOccurred())
}

func TestAPI_PortForward(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)
	manager := inmemoryruntime.NewManager(scheme)

	// TODO: deduplicate this setup code with the test above
	host := "127.0.0.1"
	wcmux, err := NewWorkloadClustersMux(manager, host, getCustomPorts())
	g.Expect(err).ToNot(HaveOccurred())
	defer func() { _ = wcmux.Shutdown(ctx) }()

	// InfraCluster controller >> when "creating the load balancer"
	wcl1 := "workload-cluster1-controlPlaneEndpoint"
	listener, err := wcmux.InitWorkloadClusterListener(wcl1, 0)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(listener.Host()).To(Equal(host))
	g.Expect(listener.Port()).ToNot(BeZero())

	caCert, caKey, err := newCertificateAuthority()
	g.Expect(err).ToNot(HaveOccurred())

	// InfraMachine controller >> when "creating the API Server pod"
	apiServerPod1 := "kube-apiserver-1"
	err = wcmux.AddAPIServer(wcl1, apiServerPod1, caCert, caKey)
	g.Expect(err).ToNot(HaveOccurred())

	etcdCert, etcdKey, err := newCertificateAuthority()
	g.Expect(err).ToNot(HaveOccurred())

	// InfraMachine controller >> when "creating the Etcd member pod"
	etcdPodMember1 := "etcd-1"
	err = wcmux.AddEtcdMember(wcl1, etcdPodMember1, etcdCert, etcdKey)
	g.Expect(err).ToNot(HaveOccurred())

	// Setup resource group
	resourceGroup := "workload-cluster1-resourceGroup"
	manager.AddResourceGroup(resourceGroup)
	err = wcmux.RegisterResourceGroup(wcl1, resourceGroup)
	g.Expect(err).ToNot(HaveOccurred())

	etcdPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: metav1.NamespaceSystem,
			Name:      "etcd-1",
			Labels: map[string]string{
				"component": "etcd",
				"tier":      "control-plane",
			},
			Annotations: map[string]string{
				cloudv1.EtcdClusterIDAnnotationName:  "1",
				cloudv1.EtcdMemberIDAnnotationName:   "2",
				cloudv1.EtcdLeaderFromAnnotationName: time.Now().Format(time.RFC3339),
			},
		},
	}
	err = manager.GetResourceGroup(resourceGroup).GetClient().Create(ctx, etcdPod)
	g.Expect(err).ToNot(HaveOccurred())

	// Test API server TLS handshake via port forward.

	restConfig, err := listener.RESTConfig()
	g.Expect(err).ToNot(HaveOccurred())

	p1 := inmemoryproxy.Proxy{
		Kind:       "pods",
		Namespace:  metav1.NamespaceSystem,
		KubeConfig: restConfig,
		Port:       1234,
	}

	dialer1, err := inmemoryproxy.NewDialer(p1)
	g.Expect(err).ToNot(HaveOccurred())

	rawConn, err := dialer1.DialContextWithAddr(ctx, "kube-apiserver-foo")
	g.Expect(err).ToNot(HaveOccurred())
	defer rawConn.Close()

	conn := tls.Client(rawConn, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // Intentionally not verifying the server cert here.
	err = conn.HandshakeContext(ctx)
	g.Expect(err).ToNot(HaveOccurred())
	defer conn.Close()

	// Test Etcd via port forward

	caPool := x509.NewCertPool()
	caPool.AddCert(etcdCert)

	config := apiServerEtcdClientCertificateConfig()
	cert, key, err := newCertAndKey(etcdCert, etcdKey, config)
	g.Expect(err).ToNot(HaveOccurred())

	clientCert, err := tls.X509KeyPair(certs.EncodeCertPEM(cert), certs.EncodePrivateKeyPEM(key))
	g.Expect(err).ToNot(HaveOccurred())

	p2 := inmemoryproxy.Proxy{
		Kind:       "pods",
		Namespace:  metav1.NamespaceSystem,
		KubeConfig: restConfig,
		Port:       2379,
	}

	dialer2, err := inmemoryproxy.NewDialer(p2)
	g.Expect(err).ToNot(HaveOccurred())

	etcdClient1, err := clientv3.New(clientv3.Config{
		Endpoints:   []string{etcdPodMember1},
		DialTimeout: 2 * time.Second,

		DialOptions: []grpc.DialOption{
			grpc.WithContextDialer(dialer2.DialContextWithAddr),
		},
		TLS: &tls.Config{
			RootCAs:      caPool,
			Certificates: []tls.Certificate{clientCert},
			MinVersion:   tls.VersionTLS12,
		},
	})
	g.Expect(err).ToNot(HaveOccurred())

	ml, err := etcdClient1.MemberList(ctx)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ml.Members).To(HaveLen(1))
	g.Expect(ml.Members[0].Name).To(Equal("1"))

	err = etcdClient1.Close()
	g.Expect(err).ToNot(HaveOccurred())

	err = wcmux.Shutdown(ctx)
	g.Expect(err).ToNot(HaveOccurred())
}

func TestAPI_corev1_Watch(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	defer func() { _ = wcmux.Shutdown(ctx) }()

	c, err := getDirectClient(restConfig)
	g.Expect(err).ToNot(HaveOccurred())

	ctxWatch, cancelWatch := context.WithCancel(context.TODO())
	defer cancelWatch()

	nodeWatcher, err := c.Watch(ctxWatch, &corev1.NodeList{})
	g.Expect(err).ToNot(HaveOccurred())

	podWatcher, err := c.Watch(ctxWatch, &corev1.PodList{})
	g.Expect(err).ToNot(HaveOccurred())

	nodeBookmarkEvent := false
	podBookmarkEvent := false
	expectedEvents := map[string][]string{
		"foo": {"ADDED/foo", "MODIFIED/foo", "DELETED/foo"},
		"bar": {"ADDED/bar", "MODIFIED/bar", "DELETED/bar"},
	}
	receivedEvents := map[string][]string{}
	done := make(chan bool)
	go func() {
		for {
			select {
			case event := <-nodeWatcher.ResultChan():
				if event.Type == watch.Bookmark {
					nodeBookmarkEvent = true
					continue
				}
				o, ok := event.Object.(client.Object)
				if !ok {
					return
				}
				receivedEvents[o.GetName()] = append(receivedEvents[o.GetName()], fmt.Sprintf("%s/%s", event.Type, o.GetName()))
			case event := <-podWatcher.ResultChan():
				if event.Type == watch.Bookmark {
					podBookmarkEvent = true
					continue
				}
				o, ok := event.Object.(client.Object)
				if !ok {
					return
				}
				receivedEvents[o.GetName()] = append(receivedEvents[o.GetName()], fmt.Sprintf("%s/%s", event.Type, o.GetName()))
			case <-done:
				nodeWatcher.Stop()
				podWatcher.Stop()
			}
		}
	}()

	// Test watcher on Node resources.

	node1 := &corev1.Node{}
	node1.SetName("foo")

	// create node
	err = c.Create(ctx, node1)
	g.Expect(err).ToNot(HaveOccurred())

	// get node
	n := &corev1.Node{}
	err = c.Get(ctx, client.ObjectKey{Name: "foo"}, n)
	g.Expect(err).ToNot(HaveOccurred())

	// patch node
	nodeWithAnnotations := n.DeepCopy()
	nodeWithAnnotations.SetAnnotations(map[string]string{"foo": "bar"})
	err = c.Patch(ctx, nodeWithAnnotations, client.MergeFrom(n))
	g.Expect(err).ToNot(HaveOccurred())

	// delete node
	err = c.Delete(ctx, n)
	g.Expect(err).ToNot(HaveOccurred())

	// Test watcher on Pod resources.
	pod1 := &corev1.Pod{}
	pod1.SetName("bar")
	pod1.SetNamespace("one")

	// create pod
	err = c.Create(ctx, pod1)
	g.Expect(err).ToNot(HaveOccurred())

	// patch pod
	p := &corev1.Pod{}
	err = c.Get(ctx, client.ObjectKey{Name: "bar", Namespace: "one"}, p)
	g.Expect(err).ToNot(HaveOccurred())
	podWithAnnotations := p.DeepCopy()
	podWithAnnotations.SetAnnotations(map[string]string{"foo": "bar"})
	err = c.Patch(ctx, podWithAnnotations, client.MergeFrom(p))
	g.Expect(err).ToNot(HaveOccurred())

	// delete pod
	err = c.Delete(ctx, p)
	g.Expect(err).ToNot(HaveOccurred())

	// Wait a second to ensure all events have been flushed.
	time.Sleep(time.Second)

	// Send a done signal to close the test goroutine.
	done <- true

	// Stop watches
	cancelWatch()

	// Each event should be the same and in the same order.
	g.Expect(nodeBookmarkEvent).To(BeTrue())
	g.Expect(podBookmarkEvent).To(BeTrue())
	g.Expect(receivedEvents).To(Equal(expectedEvents))
}

func TestAPI_corev1_Watch_InitialEvents(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	defer func() { _ = wcmux.Shutdown(ctx) }()

	c, err := getDirectClient(restConfig)
	g.Expect(err).ToNot(HaveOccurred())

	createNode := func(name string) *corev1.Node {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		g.Expect(c.Create(ctx, node)).To(Succeed())
		return node
	}
	labelNode := func(node *corev1.Node) {
		patch := client.MergeFrom(node.DeepCopy())
		node.Labels = map[string]string{"foo": "bar"}
		g.Expect(c.Patch(ctx, node, patch)).To(Succeed())
	}

	// The watch starts from the version of the last change that happened before it.
	createdBefore := createNode("created-before")
	resourceVersion := createdBefore.ResourceVersion

	// Changes after the version: a change that doesn't touch the spec on an object created before it,
	// and objects created after it, with and without changes.
	labelNode(createdBefore)
	createNode("created-after")
	labelNode(createNode("created-and-changed-after"))

	ctxWatch, cancelWatch := context.WithTimeout(ctx, 30*time.Second)
	defer cancelWatch()
	nodeWatcher, err := c.Watch(ctxWatch, &corev1.NodeList{}, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: resourceVersion}})
	g.Expect(err).ToNot(HaveOccurred())
	defer nodeWatcher.Stop()

	// The initial events are followed by a bookmark.
	initialEvents := map[string]watch.EventType{}
	for event := range nodeWatcher.ResultChan() {
		if event.Type == watch.Bookmark {
			break
		}
		o, ok := event.Object.(client.Object)
		g.Expect(ok).To(BeTrue())
		initialEvents[o.GetName()] = event.Type
	}

	g.Expect(initialEvents).To(Equal(map[string]watch.EventType{
		"created-before":            watch.Modified,
		"created-after":             watch.Added,
		"created-and-changed-after": watch.Added,
	}))
}

func TestAPI_corev1_Watch_With_Cache(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	defer func() { _ = wcmux.Shutdown(ctx) }()

	c, cancelCache, err := getCachingClient(restConfig)
	g.Expect(err).ToNot(HaveOccurred())
	defer cancelCache()

	clientCtx, cancelClient := context.WithTimeout(context.TODO(), 15*time.Second)
	defer cancelClient()

	// Test Cache on Service resources.

	service1 := &corev1.Service{}
	service1.SetNamespace("default")
	service1.SetName("foo")

	// Reading from an empty cache does not create issues
	g.Eventually(func() error {
		if err := c.Get(clientCtx, client.ObjectKeyFromObject(service1), service1); !apierrors.IsNotFound(err) {
			return err
		}
		return nil
	}, 1*time.Second, 50*time.Millisecond).ShouldNot(HaveOccurred(), "cache not started")

	// create Service
	err = c.Create(clientCtx, service1)
	g.Expect(err).ToNot(HaveOccurred())

	// get Service
	s := &corev1.Service{}
	g.Eventually(func() error {
		return c.Get(clientCtx, client.ObjectKeyFromObject(service1), s)
	}, 1*time.Second, 50*time.Millisecond).ShouldNot(HaveOccurred(), "object does not show up in cache")

	// patch Service
	serviceWithAnnotations := s.DeepCopy()
	serviceWithAnnotations.SetAnnotations(map[string]string{"foo": "bar"})
	err = c.Patch(clientCtx, serviceWithAnnotations, client.MergeFrom(s))
	g.Expect(err).ToNot(HaveOccurred())

	// delete Service
	err = c.Delete(clientCtx, s)
	g.Expect(err).ToNot(HaveOccurred())

	// Test Cache on Pod resources.

	pod1 := &corev1.Pod{}
	pod1.SetNamespace("default")
	pod1.SetName("foo")

	// Reading from an empty cache does not create issues
	g.Eventually(func() error {
		if err := c.Get(clientCtx, client.ObjectKeyFromObject(pod1), pod1); !apierrors.IsNotFound(err) {
			return err
		}
		return nil
	}, 1*time.Second, 50*time.Millisecond).ShouldNot(HaveOccurred(), "cache not started")

	// create Pod
	err = c.Create(clientCtx, pod1)
	g.Expect(err).ToNot(HaveOccurred())

	// get Pod
	n := &corev1.Pod{}
	g.Eventually(func() error {
		return c.Get(clientCtx, client.ObjectKeyFromObject(pod1), n)
	}, 1*time.Second, 50*time.Millisecond).ShouldNot(HaveOccurred(), "object does not show up in cache")

	// patch Pod
	podWithAnnotations := n.DeepCopy()
	podWithAnnotations.SetAnnotations(map[string]string{"foo": "bar"})
	err = c.Patch(clientCtx, podWithAnnotations, client.MergeFrom(n))
	g.Expect(err).ToNot(HaveOccurred())

	// delete Pod
	err = c.Delete(clientCtx, n)
	g.Expect(err).ToNot(HaveOccurred())
}

func TestAPI_unstructured_CRUD(t *testing.T) {
	convertor := runtime.DefaultUnstructuredConverter

	t.Parallel()
	g := NewWithT(t)

	wcmux, restConfig := setupWorkloadClusterListener(g, getCustomPorts())
	defer func() { _ = wcmux.Shutdown(ctx) }()

	c, err := getDirectClient(restConfig)
	g.Expect(err).ToNot(HaveOccurred())

	// create

	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "foo"},
	}

	m, err := convertor.ToUnstructured(n)
	g.Expect(err).ToNot(HaveOccurred())

	un := &unstructured.Unstructured{
		Object: m,
	}
	un.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Node"))

	err = c.Create(ctx, un)
	g.Expect(err).ToNot(HaveOccurred())

	// list

	ul := &unstructured.UnstructuredList{}
	ul.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("NodeList"))

	err = c.List(ctx, ul)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ul.Items).To(HaveLen(1))
	g.Expect(ul.Items[0].GetName()).To(Equal("foo"))

	// get
	un = &unstructured.Unstructured{}
	un.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Node"))
	un.SetName("foo")

	err = c.Get(ctx, client.ObjectKey{Name: "foo"}, n)
	g.Expect(err).ToNot(HaveOccurred())

	// patch

	un2 := un.DeepCopy()
	un2.SetAnnotations(map[string]string{"foo": "bar"})
	err = c.Patch(ctx, un2, client.MergeFrom(un))
	g.Expect(err).ToNot(HaveOccurred())

	// delete

	err = c.Delete(ctx, n)
	g.Expect(err).ToNot(HaveOccurred())
}

func setupWorkloadClusterListener(g Gomega, ports CustomPorts) (*WorkloadClustersMux, *rest.Config) {
	manager := inmemoryruntime.NewManager(scheme)

	host := "127.0.0.1"
	wcmux, err := NewWorkloadClustersMux(manager, host, ports)
	g.Expect(err).ToNot(HaveOccurred())

	// InfraCluster controller >> when "creating the load balancer"
	wcl1 := "workload-cluster1-controlPlaneEndpoint"

	listener, err := wcmux.InitWorkloadClusterListener(wcl1, 0)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(listener.Host()).To(Equal(host))
	g.Expect(listener.Port()).ToNot(BeZero())

	resourceGroup := "workload-cluster1-resourceGroup"
	manager.AddResourceGroup(resourceGroup)
	err = wcmux.RegisterResourceGroup(wcl1, resourceGroup)
	g.Expect(err).ToNot(HaveOccurred())

	caCert, caKey, err := newCertificateAuthority()
	g.Expect(err).ToNot(HaveOccurred())

	// InfraMachine controller >> when "creating the API Server pod"
	apiServerPod1 := "kube-apiserver-1"
	err = wcmux.AddAPIServer(wcl1, apiServerPod1, caCert, caKey)
	g.Expect(err).ToNot(HaveOccurred())

	etcdCert, etcdKey, err := newCertificateAuthority()
	g.Expect(err).ToNot(HaveOccurred())

	// InfraMachine controller >> when "creating the Etcd member pod"
	etcdPodMember1 := "etcd-1"
	err = wcmux.AddEtcdMember(wcl1, etcdPodMember1, etcdCert, etcdKey)
	g.Expect(err).ToNot(HaveOccurred())

	// Test API using a controller runtime client to call it.
	c, err := listener.RESTConfig()
	g.Expect(err).ToNot(HaveOccurred())

	return wcmux, c
}

func getDirectClient(restConfig *rest.Config) (client.WithWatch, error) {
	httpClient, err := rest.HTTPClientFor(restConfig)
	if err != nil {
		return nil, err
	}

	mapper, err := apiutil.NewDynamicRESTMapper(restConfig, httpClient)
	if err != nil {
		return nil, err
	}

	c, err := client.NewWithWatch(restConfig, client.Options{Scheme: scheme, Mapper: mapper})
	if err != nil {
		return nil, err
	}

	return c, nil
}

func getCachingClient(restConfig *rest.Config) (client.WithWatch, context.CancelFunc, error) {
	httpClient, err := rest.HTTPClientFor(restConfig)
	if err != nil {
		return nil, nil, err
	}

	mapper, err := apiutil.NewDynamicRESTMapper(restConfig, httpClient)
	if err != nil {
		return nil, nil, err
	}

	ca, err := ctrlcache.New(restConfig, ctrlcache.Options{})
	if err != nil {
		return nil, nil, err
	}

	cacheCtx, cancelCache := context.WithCancel(ctx)
	go func() {
		_ = ca.Start(cacheCtx)
	}()

	c, err := client.NewWithWatch(restConfig, client.Options{
		Scheme: scheme,
		Cache: &client.CacheOptions{
			Reader: ca,
		},
		Mapper: mapper,
	})
	if err != nil {
		return nil, cancelCache, err
	}

	return c, cancelCache, nil
}

// newCertificateAuthority creates new certificate and private key for the certificate authority.
func newCertificateAuthority() (*x509.Certificate, *rsa.PrivateKey, error) {
	key, err := certs.NewPrivateKey()
	if err != nil {
		return nil, nil, err
	}

	c, err := newSelfSignedCACert(key)
	if err != nil {
		return nil, nil, err
	}

	return c, key, nil
}

// newSelfSignedCACert creates a CA certificate.
func newSelfSignedCACert(key *rsa.PrivateKey) (*x509.Certificate, error) {
	cfg := certs.Config{
		CommonName: "kubernetes",
	}

	now := time.Now().UTC()

	tmpl := x509.Certificate{
		SerialNumber: new(big.Int).SetInt64(0),
		Subject: pkix.Name{
			CommonName:   cfg.CommonName,
			Organization: cfg.Organization,
		},
		NotBefore:             now.Add(time.Minute * -5),
		NotAfter:              now.Add(time.Hour * 24 * 365 * 10), // 10 years
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		MaxPathLenZero:        true,
		BasicConstraintsValid: true,
		MaxPathLen:            0,
		IsCA:                  true,
	}

	b, err := x509.CreateCertificate(cryptorand.Reader, &tmpl, &tmpl, key.Public(), key)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to create self signed CA certificate: %+v", tmpl)
	}

	c, err := x509.ParseCertificate(b)
	return c, pkgerrors.WithStack(err)
}

func apiServerEtcdClientCertificateConfig() *certs.Config {
	return &certs.Config{
		CommonName:   "apiserver-etcd-client",
		Organization: []string{"system:masters"}, // TODO: check if we can drop
		Usages:       []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
}
