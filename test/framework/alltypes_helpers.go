/*
Copyright 2020 The Kubernetes Authors.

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

package framework

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	. "sigs.k8s.io/cluster-api/test/framework/ginkgoextensions"
)

// GetCAPIResourcesInput is the input for GetCAPIResources.
type GetCAPIResourcesInput struct {
	Lister       Lister
	Namespace    string
	IncludeTypes map[metav1.TypeMeta]apiextensionsv1.ResourceScope
}

// GetCAPIResources reads all the CAPI resources in a namespace.
// This list includes all the types belonging to CAPI providers.
func GetCAPIResources(ctx context.Context, input GetCAPIResourcesInput) []*unstructured.Unstructured {
	Expect(ctx).NotTo(BeNil(), "ctx is required for GetCAPIResources")
	Expect(input.Lister).NotTo(BeNil(), "input.Lister is required for GetCAPIResources")
	Expect(input.Namespace).NotTo(BeEmpty(), "input.Namespace is required for GetCAPIResources")

	types := getClusterAPITypes(ctx, input.Lister)
	for typ, scope := range input.IncludeTypes {
		if _, ok := types[typ]; !ok {
			types[typ] = scope
		}
	}

	objList := []*unstructured.Unstructured{}
	for typ, scope := range types {
		typeList := new(unstructured.UnstructuredList)
		typeList.SetAPIVersion(typ.APIVersion)
		typeList.SetKind(typ.Kind)

		listOpts := []client.ListOption{}
		if scope != apiextensionsv1.ClusterScoped {
			listOpts = append(listOpts, client.InNamespace(input.Namespace))
		}

		if err := input.Lister.List(ctx, typeList, listOpts...); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			if apierrors.IsForbidden(err) {
				fmt.Printf("Warning: failed to list %s resources due to a rbac issue: %v", typeList.GroupVersionKind(), err)
				continue
			}
			Fail(fmt.Sprintf("failed to list %q resources: %v", typeList.GroupVersionKind(), err))
		}
		for i := range typeList.Items {
			obj := typeList.Items[i]
			objList = append(objList, &obj)
		}
	}

	return objList
}

// getClusterAPITypes returns the list of TypeMeta, with their scope, to be considered for the move discovery phase.
// This list includes all the types belonging to CAPI providers.
func getClusterAPITypes(ctx context.Context, lister Lister) map[metav1.TypeMeta]apiextensionsv1.ResourceScope {
	discoveredTypes := map[metav1.TypeMeta]apiextensionsv1.ResourceScope{}

	crdList := &apiextensionsv1.CustomResourceDefinitionList{}
	Eventually(func() error {
		return lister.List(ctx, crdList, capiProviderOptions()...)
	}, retryableOperationTimeout, retryableOperationInterval).Should(Succeed(), "failed to list CRDs for CAPI providers")

	for _, crd := range crdList.Items {
		for _, version := range crd.Spec.Versions {
			if !version.Storage {
				continue
			}

			discoveredTypes[metav1.TypeMeta{
				Kind: crd.Spec.Names.Kind,
				APIVersion: metav1.GroupVersion{
					Group:   crd.Spec.Group,
					Version: version.Name,
				}.String(),
			}] = crd.Spec.Scope
		}
	}
	return discoveredTypes
}

// DumpAllResourcesInput is the input for DumpAllResources.
type DumpAllResourcesInput struct {
	Lister               Lister
	KubeConfigPath       string
	ClusterctlConfigPath string
	Namespace            string
	LogPath              string
	IncludeTypes         map[metav1.TypeMeta]apiextensionsv1.ResourceScope
}

// DumpAllResources dumps Cluster API related resources to YAML
// This dump includes all the types belonging to CAPI providers.
func DumpAllResources(ctx context.Context, input DumpAllResourcesInput) {
	Expect(ctx).NotTo(BeNil(), "ctx is required for DumpAllResources")
	Expect(input.Lister).NotTo(BeNil(), "input.Lister is required for DumpAllResources")
	Expect(input.KubeConfigPath).NotTo(BeEmpty(), "input.KubeConfigPath is required for DumpAllResources")
	Expect(input.ClusterctlConfigPath).NotTo(BeEmpty(), "input.ClusterctlConfigPath is required for DumpAllResources")
	Expect(input.Namespace).NotTo(BeEmpty(), "input.Namespace is required for DumpAllResources")
	Expect(input.LogPath).NotTo(BeEmpty(), "input.LogPath is required for DumpAllResources")

	resources := GetCAPIResources(ctx, GetCAPIResourcesInput{
		Lister:       input.Lister,
		Namespace:    input.Namespace,
		IncludeTypes: input.IncludeTypes,
	})
	for i := range resources {
		r := resources[i]
		dumpObject(r, input.LogPath)
	}

	// Describe all clusters (this is a sort of summary of all the resources being bumped).
	// Note: intentionally calling GetCAPIResources first as DescribeAllCluster is more likely to fail
	// and then we wouldn't have the CAPI resources available.
	DescribeAllCluster(ctx, DescribeAllClusterInput{
		Lister:               input.Lister,
		KubeConfigPath:       input.KubeConfigPath,
		ClusterctlConfigPath: input.ClusterctlConfigPath,
		LogFolder:            filepath.Join(input.LogPath, input.Namespace, "Cluster"),
		Namespace:            input.Namespace,
	})
}

// DumpNamespaceAndGVK specifies a GVK and namespace to be dumped.
type DumpNamespaceAndGVK struct {
	GVK       schema.GroupVersionKind
	Namespace string

	// ObjectsPerFile, if greater than zero, is the max number of objects of the same namespace written to a single
	// multi-document yaml file; by default each object is written to its own file.
	// Note: This keeps the number of files manageable for kinds with a lot of small objects, e.g. Events.
	ObjectsPerFile int
}

// DumpResourcesForClusterInput is the input for DumpResourcesForCluster.
type DumpResourcesForClusterInput struct {
	Lister    Lister
	LogPath   string
	Resources []DumpNamespaceAndGVK
}

// DumpResourcesForCluster dumps specified resources to yaml.
func DumpResourcesForCluster(ctx context.Context, input DumpResourcesForClusterInput) {
	Expect(ctx).NotTo(BeNil(), "ctx is required for DumpResourcesForCluster")
	Expect(input.Lister).NotTo(BeNil(), "input.Lister is required for DumpResourcesForCluster")

	for _, resource := range input.Resources {
		resourceList := new(unstructured.UnstructuredList)
		resourceList.SetGroupVersionKind(resource.GVK)

		var i int
		var listErr error
		_ = wait.PollUntilContextTimeout(ctx, retryableOperationInterval, retryableOperationTimeout, true, func(ctx context.Context) (bool, error) {
			if listErr = input.Lister.List(ctx, resourceList, client.InNamespace(resource.Namespace)); listErr != nil {
				// Fail fast for well known network errors that most likely won't recover.
				// e.g This error happens when the control plane endpoint for the workload cluster can't be reached from
				// the machine where the E2E test runs.
				if strings.HasSuffix(listErr.Error(), "connect: no route to host") {
					return true, nil
				}
				// e.g This error happens when the API server for the workload cluster is down or the control plane endpoint
				// can't be reached from the machine where the E2E test runs.
				// NOTE: we consider this error won't recover after it happens at least 3 times in a row
				if strings.HasSuffix(listErr.Error(), "i/o timeout") {
					i++
					if i >= 3 {
						return true, nil
					}
					return false, nil
				}

				i = 0
				return false, nil
			}
			return true, nil
		})
		if listErr != nil {
			// NB. we are treating failures in collecting resources as a non-blocking operation (best effort)
			fmt.Printf("Failed to list %s: %v\n", resource.GVK.Kind, listErr)
			continue
		}
		if resource.ObjectsPerFile > 0 {
			dumpObjectsInChunks(resourceList.Items, resource.ObjectsPerFile, input.LogPath)
			continue
		}
		for i := range resourceList.Items {
			dumpObject(&resourceList.Items[i], input.LogPath)
		}
	}
}

// dumpObjectsInChunks writes objects of the same kind to multi-document yaml files with at most objectsPerFile objects
// each, named <logPath>/<namespace>/<kind>/<kind>-<NNN>.yaml; the chunk numbering restarts for each namespace.
func dumpObjectsInChunks(items []unstructured.Unstructured, objectsPerFile int, logPath string) {
	byNamespace := map[string][]*unstructured.Unstructured{}
	var namespaces []string
	for i := range items {
		ns := items[i].GetNamespace()
		if _, ok := byNamespace[ns]; !ok {
			namespaces = append(namespaces, ns)
		}
		byNamespace[ns] = append(byNamespace[ns], &items[i])
	}

	for _, ns := range namespaces {
		objs := byNamespace[ns]
		for start, chunk := 0, 1; start < len(objs); start, chunk = start+objectsPerFile, chunk+1 {
			end := min(start+objectsPerFile, len(objs))

			var docs [][]byte
			for _, obj := range objs[start:end] {
				objYAML, err := yaml.Marshal(obj)
				Expect(err).ToNot(HaveOccurred(), "Failed to marshal %s", obj.GroupVersionKind().String())
				docs = append(docs, objYAML)
			}

			kind := objs[start].GetKind()
			resourceFilePath := filepath.Clean(path.Join(logPath, ns, kind, fmt.Sprintf("%s-%03d.yaml", kind, chunk)))
			Expect(os.MkdirAll(filepath.Dir(resourceFilePath), 0750)).To(Succeed(), "Failed to create folder %s", filepath.Dir(resourceFilePath))
			Expect(os.WriteFile(resourceFilePath, bytes.Join(docs, []byte("---\n")), 0600)).To(Succeed(), "Failed to write %s", resourceFilePath)
		}
	}
}

func dumpObject(resource runtime.Object, logPath string) {
	resourceYAML, err := yaml.Marshal(resource)
	Expect(err).ToNot(HaveOccurred(), "Failed to marshal %s", resource.GetObjectKind().GroupVersionKind().String())

	metaObj, err := apimeta.Accessor(resource)
	Expect(err).ToNot(HaveOccurred(), "Failed to get accessor for %s", resource.GetObjectKind().GroupVersionKind().String())

	kind := resource.GetObjectKind().GroupVersionKind().Kind
	namespace := metaObj.GetNamespace()
	name := metaObj.GetName()

	resourceFilePath := filepath.Clean(path.Join(logPath, namespace, kind, name+".yaml"))
	Expect(os.MkdirAll(filepath.Dir(resourceFilePath), 0750)).To(Succeed(), "Failed to create folder %s", filepath.Dir(resourceFilePath))

	f, err := os.OpenFile(resourceFilePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	Expect(err).ToNot(HaveOccurred(), "Failed to open %s", resourceFilePath)
	defer f.Close()

	Expect(os.WriteFile(f.Name(), resourceYAML, 0600)).To(Succeed(), "Failed to write %s", resourceFilePath)
}

// capiProviderOptions returns a set of ListOptions that allows to identify all the objects belonging to Cluster API providers.
func capiProviderOptions() []client.ListOption {
	return []client.ListOption{
		client.HasLabels{clusterv1.ProviderNameLabel},
	}
}

// CreateRelatedResourcesInput is the input type for CreateRelatedResources.
type CreateRelatedResourcesInput struct {
	Creator          Creator
	RelatedResources []client.Object
}

// CreateRelatedResources is used to create runtime.Objects.
func CreateRelatedResources(ctx context.Context, input CreateRelatedResourcesInput, intervals ...any) {
	By("creating related resources")
	for i := range input.RelatedResources {
		obj := input.RelatedResources[i]
		Byf("creating a/an %s resource", obj.GetObjectKind().GroupVersionKind())
		Eventually(func() error {
			return input.Creator.Create(ctx, obj)
		}, intervals...).Should(Succeed(), "failed to create %s", obj.GetObjectKind().GroupVersionKind())
	}
}

// PrettyPrint returns a formatted JSON version of the object given.
func PrettyPrint(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err.Error()
	}
	return string(b)
}
