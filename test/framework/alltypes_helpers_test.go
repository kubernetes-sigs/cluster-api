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

package framework

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func Test_dumpObjectsInChunks(t *testing.T) {
	// Note: dumpObjectsInChunks uses the global Expect, which needs a fail handler outside of a Ginkgo spec.
	g := NewWithT(t)
	RegisterTestingT(t)

	newEvent := func(namespace, name string) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Event",
			"metadata":   map[string]any{"namespace": namespace, "name": name},
		}}
	}

	var items []unstructured.Unstructured
	for i := range 5 {
		items = append(items, newEvent("ns-a", fmt.Sprintf("a-%d", i)))
	}
	for i := range 2 {
		items = append(items, newEvent("ns-b", fmt.Sprintf("b-%d", i)))
	}
	// Cluster scoped objects are written to a folder without namespace.
	items = append(items, newEvent("", "cluster-scoped"))

	logPath := t.TempDir()
	dumpObjectsInChunks(items, 2, logPath)

	// Chunk numbering restarts for each namespace.
	wantObjectsPerFile := map[string][]int{
		"ns-a": {2, 2, 1},
		"ns-b": {2},
		"":     {1},
	}

	gotNames := []string{}
	for namespace, wantCounts := range wantObjectsPerFile {
		files, err := os.ReadDir(filepath.Join(logPath, namespace, "Event"))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(files).To(HaveLen(len(wantCounts)), "namespace %q", namespace)

		for i, wantCount := range wantCounts {
			g.Expect(files[i].Name()).To(Equal(fmt.Sprintf("Event-%03d.yaml", i+1)))

			content, err := os.ReadFile(filepath.Clean(filepath.Join(logPath, namespace, "Event", files[i].Name())))
			g.Expect(err).ToNot(HaveOccurred())
			documents := strings.Split(string(content), "---\n")
			g.Expect(documents).To(HaveLen(wantCount))
			for _, document := range documents {
				obj := map[string]any{}
				g.Expect(yaml.Unmarshal([]byte(document), &obj)).To(Succeed())
				gotNames = append(gotNames, obj["metadata"].(map[string]any)["name"].(string))
			}
		}
	}

	// No object is lost.
	wantNames := []string{}
	for _, item := range items {
		wantNames = append(wantNames, item.GetName())
	}
	g.Expect(gotNames).To(ConsistOf(wantNames))
}
