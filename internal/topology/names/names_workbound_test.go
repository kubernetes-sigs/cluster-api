/*
Copyright 2026 The Kubernetes Authors.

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

package names

import (
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
)

// TestTemplateWorkBound verifies that GenerateName rejects a naming template
// whose nested {{range}} loops would execute an unbounded number of actions
// (the depth-56 template fits inside the 1,024-character template limit and
// never returns without the bound), while ordinary templates -- including
// modest, bounded ranges -- still generate names.
func TestTemplateWorkBound(t *testing.T) {
	g := NewWithT(t)

	attack := "{{ .random }}" + strings.Repeat("{{range $}}", 56) + strings.Repeat("{{end}}", 56)
	g.Expect(len(attack)).To(BeNumerically("<=", 1024))

	done := make(chan error, 1)
	go func() {
		_, err := MachineSetMachineNameGenerator(attack, "cluster", "machineset").GenerateName()
		done <- err
	}()
	select {
	case err := <-done:
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("maximum allowed execution work"))
	case <-time.After(10 * time.Second):
		t.Fatal("GenerateName did not return within 10s for the nested-range template")
	}

	// A shallow, bounded range over the data map is fine.
	name, err := MachineSetMachineNameGenerator("{{ .cluster.name }}-{{range .cluster}}{{.}}{{end}}", "cluster", "machineset").GenerateName()
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(name).To(HavePrefix("cluster-"))

	// Ordinary templates are unaffected.
	name, err = MachineSetMachineNameGenerator("{{ .cluster.name }}-{{ .random }}", "cluster", "machineset").GenerateName()
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(name).To(HavePrefix("cluster-"))
}
