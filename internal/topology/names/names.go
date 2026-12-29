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

// Package names implements name generators for managed topology.
package names

import (
	"bytes"
	"fmt"
	"text/template"
	"text/template/parse"

	pkgerrors "github.com/pkg/errors"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
)

// This is a copy of the constants at k8s.io/apiserver/pkg/storage/names.
const (
	maxNameLength          = 63
	randomLength           = 5
	maxGeneratedNameLength = maxNameLength - randomLength
)

type simpleNameGenerator struct {
	base string
}

func (s *simpleNameGenerator) GenerateName() (string, error) {
	base := s.base
	if len(base) > maxGeneratedNameLength {
		base = base[:maxGeneratedNameLength]
	}
	return fmt.Sprintf("%s%s", base, utilrand.String(randomLength)), nil
}

// NameGenerator generates names for objects.
type NameGenerator interface {
	// GenerateName generates a valid name. The generator is responsible for
	// knowing the maximum valid name length.
	GenerateName() (string, error)
}

// SimpleNameGenerator returns a NameGenerator which is based on
// k8s.io/apiserver/pkg/storage/names.SimpleNameGenerator.
func SimpleNameGenerator(base string) NameGenerator {
	return &simpleNameGenerator{
		base: base,
	}
}

// ControlPlaneNameGenerator returns a generator for creating a control plane name.
func ControlPlaneNameGenerator(templateString, clusterName string) NameGenerator {
	return newTemplateGenerator(templateString, clusterName,
		map[string]any{})
}

// MachineDeploymentNameGenerator returns a generator for creating a machinedeployment name.
func MachineDeploymentNameGenerator(templateString, clusterName, topologyName string) NameGenerator {
	return newTemplateGenerator(templateString, clusterName,
		map[string]any{
			"machineDeployment": map[string]any{
				"topologyName": topologyName,
			},
		})
}

// MachinePoolNameGenerator returns a generator for creating a machinepool name.
func MachinePoolNameGenerator(templateString, clusterName, topologyName string) NameGenerator {
	return newTemplateGenerator(templateString, clusterName,
		map[string]any{
			"machinePool": map[string]any{
				"topologyName": topologyName,
			},
		})
}

// KCPMachineNameGenerator returns a generator for creating a kcp machine name.
func KCPMachineNameGenerator(templateString, clusterName, kubeadmControlPlaneName string) NameGenerator {
	return newTemplateGenerator(templateString, clusterName,
		map[string]any{
			"kubeadmControlPlane": map[string]any{
				"name": kubeadmControlPlaneName,
			},
		})
}

// MachineSetMachineNameGenerator returns a generator for creating a machineSet machine name.
func MachineSetMachineNameGenerator(templateString, clusterName, machineSetName string) NameGenerator {
	return newTemplateGenerator(templateString, clusterName,
		map[string]any{
			"machineSet": map[string]any{
				"name": machineSetName,
			},
		})
}

// InfraClusterNameGenerator returns a generator for creating a infrastructure cluster name.
func InfraClusterNameGenerator(templateString, clusterName string) NameGenerator {
	return newTemplateGenerator(templateString, clusterName,
		map[string]any{})
}

// templateGenerator parses the template string as text/template and executes it using
// the passed data to generate a name.
type templateGenerator struct {
	template string
	data     map[string]any
}

func newTemplateGenerator(template, clusterName string, data map[string]any) NameGenerator {
	data["cluster"] = map[string]any{
		"name": clusterName,
	}
	data["random"] = utilrand.String(randomLength)

	return &templateGenerator{
		template: template,
		data:     data,
	}
}

func (g *templateGenerator) GenerateName() (string, error) {
	tpl, err := template.New("template name generator").Option("missingkey=error").Parse(g.template)
	if err != nil {
		return "", pkgerrors.Wrapf(err, "parsing template %q", g.template)
	}

	if err := checkTemplateWorkBound(tpl.Root, g.data); err != nil {
		return "", err
	}

	var buf bytes.Buffer
	if err := tpl.Execute(&buf, g.data); err != nil {
		return "", pkgerrors.Wrap(err, "rendering template")
	}

	name := buf.String()

	// If the name exceeds the maxNameLength: trim to maxGeneratedNameLength and add
	// a random suffix.
	if len(name) > maxNameLength {
		name = name[:maxGeneratedNameLength] + utilrand.String(randomLength)
	}

	return name, nil
}

// maxTemplateActions bounds the total number of template actions a naming
// template may execute during a single GenerateName call, where every action
// inside a {{range}} counts once per iteration of that range. Name templates
// are short strings producing short names; no legitimate name template comes
// anywhere near this bound. Without a bound that covers iteration (an output
// limit alone is not enough, because an empty loop body writes nothing), a
// template such as 56 nested {{range $}} loops over the data map -- which
// fits easily inside the naming template length limit -- would execute
// 3^56 iterations and hang the caller (an admission webhook or the topology
// controller) forever, leaving a permanently CPU-bound goroutine behind.
const maxTemplateActions = 100000

// checkTemplateWorkBound rejects templates whose worst-case number of
// executed actions, estimated from the parse tree and the actual data
// supplied to the template, exceeds maxTemplateActions. The estimate is an
// upper bound: every range is assumed to iterate over the largest rangeable
// value in the data (the largest map or the longest string), so a template
// that passes this check cannot execute more actions than the bound, and a
// template that fails it is rejected before any execution happens.
func checkTemplateWorkBound(root *parse.ListNode, data map[string]any) error {
	if actions := countTemplateActions(root, maxRangeableSize(data), 1); actions > maxTemplateActions {
		return pkgerrors.Errorf("template exceeds the maximum allowed execution work: more than %d template actions", maxTemplateActions)
	}
	return nil
}

// maxRangeableSize returns the largest number of iterations a single
// {{range}} action over any value reachable from data could perform: the
// length of the largest map or string in the data. Other values cannot be
// ranged over more than once.
func maxRangeableSize(data any) int {
	switch v := data.(type) {
	case map[string]any:
		size := len(v)
		for _, elem := range v {
			if elemSize := maxRangeableSize(elem); elemSize > size {
				size = elemSize
			}
		}
		return size
	case string:
		return len(v)
	default:
		return 1
	}
}

// countTemplateActions counts the actions under node, where each action
// counts once per iteration of every {{range}} enclosing it (multiplier).
// The count is capped at maxTemplateActions+1 to keep the arithmetic
// bounded on adversarial templates.
func countTemplateActions(node parse.Node, rangeBound, multiplier int) int {
	count := 0
	add := func(n int) {
		count += n
		if count > maxTemplateActions {
			count = maxTemplateActions + 1
		}
	}
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return 0
		}
		for _, child := range n.Nodes {
			add(countTemplateActions(child, rangeBound, multiplier))
			if count > maxTemplateActions {
				return count
			}
		}
	case *parse.RangeNode:
		// The range action itself runs once per enclosing iteration; its
		// body runs rangeBound times as often. The multiplier is capped
		// before multiplying so adversarial nesting cannot overflow it
		// back to a small number.
		add(multiplier)
		innerMultiplier := maxTemplateActions + 1
		if rangeBound > 0 && multiplier <= maxTemplateActions/rangeBound {
			innerMultiplier = multiplier * rangeBound
		}
		add(countTemplateActions(n.List, rangeBound, innerMultiplier))
		add(countTemplateActions(n.ElseList, rangeBound, multiplier))
	case *parse.IfNode:
		add(multiplier)
		add(countTemplateActions(n.List, rangeBound, multiplier))
		add(countTemplateActions(n.ElseList, rangeBound, multiplier))
	case *parse.WithNode:
		add(multiplier)
		add(countTemplateActions(n.List, rangeBound, multiplier))
		add(countTemplateActions(n.ElseList, rangeBound, multiplier))
	case *parse.TemplateNode:
		add(multiplier)
	default:
		// Every other action (field access, function call, ...) runs once
		// per enclosing iteration.
		add(multiplier)
	}
	return count
}

// BootstrapTemplateNamePrefix calculates the name prefix for a BootstrapTemplate.
func BootstrapTemplateNamePrefix(clusterName, machineDeploymentTopologyName string) string {
	return fmt.Sprintf("%s-%s-", clusterName, machineDeploymentTopologyName)
}

// InfrastructureMachineTemplateNamePrefix calculates the name prefix for a InfrastructureMachineTemplate.
func InfrastructureMachineTemplateNamePrefix(clusterName, machineDeploymentTopologyName string) string {
	return fmt.Sprintf("%s-%s-", clusterName, machineDeploymentTopologyName)
}

// BootstrapConfigNamePrefix calculates the name prefix for a BootstrapConfig.
func BootstrapConfigNamePrefix(clusterName, machinePoolTopologyName string) string {
	return fmt.Sprintf("%s-%s-", clusterName, machinePoolTopologyName)
}

// InfrastructureMachinePoolNamePrefix calculates the name prefix for a InfrastructureMachinePool.
func InfrastructureMachinePoolNamePrefix(clusterName, machinePoolTopologyName string) string {
	return fmt.Sprintf("%s-%s-", clusterName, machinePoolTopologyName)
}

// ControlPlaneInfrastructureMachineTemplateNamePrefix calculates the name prefix for a InfrastructureMachineTemplate.
func ControlPlaneInfrastructureMachineTemplateNamePrefix(clusterName string) string {
	return fmt.Sprintf("%s-", clusterName)
}
