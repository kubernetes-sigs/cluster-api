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
	"context"
	"errors"
	"fmt"

	"github.com/blang/semver/v4"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/internal/contract"
	"sigs.k8s.io/cluster-api/internal/topology/check"
)

const (
	machineDeploymentKind = "MachineDeployment"
	machinePoolKind       = "MachinePool"
)

// clusterTopologyState reads the objects managed by the topology of the old Cluster, on update:
// the control plane, the MachineDeployments and the MachinePools. Each object is read at most
// once, and it is checked for being upgrading at most once, so that all the rules of an
// admission request see the same state.
type clusterTopologyState struct {
	client             client.Reader
	clusterCacheReader ClusterCacheReader

	cluster                   *clusterv1.Cluster
	controlPlane              *unstructured.Unstructured
	parsedControlPlaneVersion *semver.Version
	machineDeployments        *[]workerState
	machinePools              *[]workerState
}

// workerState is an existing MachineDeployment or a MachinePool managed by the Cluster topology.
type workerState struct {
	kind         string
	name         string
	topologyName string

	// version is the version of the MachineDeployment/MachinePool, as written in its spec.
	version       string
	parsedVersion semver.Version

	// isUpgrading returns true if the Machines/Nodes of the MachineDeployment/MachinePool don't run its version yet.
	// Note: Intentionally a func, so that the Machines (or the workload cluster, for MachinePools) are only read for the
	// MachineDeployments/MachinePools that a rule has to check.
	isUpgrading func(context.Context) (bool, error)
}

func newClusterTopologyState(c client.Reader, clusterCacheReader ClusterCacheReader, cluster *clusterv1.Cluster) *clusterTopologyState {
	return &clusterTopologyState{client: c, clusterCacheReader: clusterCacheReader, cluster: cluster}
}

func (s *clusterTopologyState) getControlPlane(ctx context.Context) (*unstructured.Unstructured, error) {
	if s.controlPlane == nil {
		// Note: in a managed topology, ControlPlaneRef is empty until the topology controller creates the control plane.
		if !s.cluster.Spec.ControlPlaneRef.IsDefined() {
			return nil, nil
		}

		controlPlane, err := external.GetObjectFromContractVersionedRef(ctx, s.client, s.cluster.Spec.ControlPlaneRef, s.cluster.Namespace)
		if err != nil {
			return nil, err
		}
		s.controlPlane = controlPlane
	}
	return s.controlPlane, nil
}

func (s *clusterTopologyState) getControlPlaneVersion(ctx context.Context) (semver.Version, error) {
	if s.parsedControlPlaneVersion == nil {
		cp, err := s.getControlPlane(ctx)
		if err != nil {
			return semver.Version{}, err
		}
		if cp == nil {
			return semver.Version{}, errors.New("failed to get control plane version: controlPlaneRef is not set")
		}

		cpVersionString, err := contract.ControlPlane().Version().Get(cp)
		if err != nil {
			return semver.Version{}, fmt.Errorf("failed to get control plane version: %w", err)
		}

		cpVersion, err := semver.ParseTolerant(*cpVersionString)
		if err != nil {
			// NOTE: this should never happen. Nevertheless, handling this for extra caution.
			return semver.Version{}, fmt.Errorf("failed to parse control plane version %s: %w", *cpVersionString, err)
		}
		s.parsedControlPlaneVersion = &cpVersion
	}
	return *s.parsedControlPlaneVersion, nil
}

func (s *clusterTopologyState) getMachineDeployments(ctx context.Context) ([]workerState, error) {
	if s.machineDeployments == nil {
		mds := &clusterv1.MachineDeploymentList{}
		if err := s.client.List(ctx, mds, s.topologyOwnedObjects()...); err != nil {
			return nil, fmt.Errorf("failed to get MachineDeployments: %w", err)
		}
		workers := make([]workerState, 0, len(mds.Items))
		for i := range mds.Items {
			md := &mds.Items[i]
			topologyName := md.Labels[clusterv1.ClusterTopologyMachineDeploymentNameLabel]
			parsedVersion, err := parseWorkerVersion(machineDeploymentKind, md.Name, md.Spec.Template.Spec.Version)
			if err != nil {
				return nil, err
			}
			workers = append(workers, workerState{
				kind:          machineDeploymentKind,
				name:          md.Name,
				topologyName:  topologyName,
				version:       md.Spec.Template.Spec.Version,
				parsedVersion: parsedVersion,
				isUpgrading: cachedCheck(func(ctx context.Context) (bool, error) {
					return check.IsMachineDeploymentUpgrading(ctx, s.client, md)
				}),
			})
		}
		s.machineDeployments = &workers
	}
	return *s.machineDeployments, nil
}

func (s *clusterTopologyState) getMachinePools(ctx context.Context) ([]workerState, error) {
	if s.machinePools == nil {
		mps := &clusterv1.MachinePoolList{}
		if err := s.client.List(ctx, mps, s.topologyOwnedObjects()...); err != nil {
			return nil, fmt.Errorf("failed to get MachinePools: %w", err)
		}
		workers := make([]workerState, 0, len(mps.Items))
		for i := range mps.Items {
			mp := &mps.Items[i]
			topologyName := mp.Labels[clusterv1.ClusterTopologyMachinePoolNameLabel]
			parsedVersion, err := parseWorkerVersion(machinePoolKind, mp.Name, mp.Spec.Template.Spec.Version)
			if err != nil {
				return nil, err
			}
			workers = append(workers, workerState{
				kind:          machinePoolKind,
				name:          mp.Name,
				topologyName:  topologyName,
				version:       mp.Spec.Template.Spec.Version,
				parsedVersion: parsedVersion,
				isUpgrading: cachedCheck(func(ctx context.Context) (bool, error) {
					// Note: The Nodes of a MachinePool are in the workload cluster.
					workloadClient, err := s.getWorkloadClient(ctx)
					if err != nil {
						return false, err
					}
					return check.IsMachinePoolUpgrading(ctx, workloadClient, mp)
				}),
			})
		}
		s.machinePools = &workers
	}
	return *s.machinePools, nil
}

// cachedCheck returns a func that runs check only on the first call, and returns its result, error included, on all calls.
func cachedCheck(check func(context.Context) (bool, error)) func(context.Context) (bool, error) {
	var (
		done   bool
		result bool
		err    error
	)
	return func(ctx context.Context) (bool, error) {
		if !done {
			result, err = check(ctx)
			done = true
		}
		return result, err
	}
}

// getWorkers returns the MachineDeployments or the MachinePools, depending on kind.
func (s *clusterTopologyState) getWorkers(ctx context.Context, kind string) ([]workerState, error) {
	if kind == machinePoolKind {
		return s.getMachinePools(ctx)
	}
	return s.getMachineDeployments(ctx)
}

// getWorker returns the MachineDeployment or the MachinePool, depending on kind and topologyName.
func (s *clusterTopologyState) getWorker(ctx context.Context, kind, topologyName string) (*workerState, error) {
	workersState, err := s.getWorkers(ctx, kind)
	if err != nil {
		return nil, err
	}
	for _, wState := range workersState {
		if wState.topologyName == topologyName {
			return &wState, nil
		}
	}
	return nil, nil
}

func (s *clusterTopologyState) getWorkloadClient(ctx context.Context) (client.Reader, error) {
	if s.clusterCacheReader == nil {
		return nil, errors.New("unable to get client for workload cluster: the webhook has no ClusterCacheReader")
	}
	// Note: cluster cache already stores a re-usable copy of the workloadClient, it is ok to get it more than once.
	workloadClient, err := s.clusterCacheReader.GetReader(ctx, client.ObjectKeyFromObject(s.cluster))
	if err != nil {
		return nil, fmt.Errorf("unable to get client for workload cluster: %w", err)
	}
	return workloadClient, nil
}

// topologyOwnedObjects selects the objects owned by the topology of the Cluster.
func (s *clusterTopologyState) topologyOwnedObjects() []client.ListOption {
	return []client.ListOption{
		client.MatchingLabels{
			clusterv1.ClusterNameLabel:          s.cluster.Name,
			clusterv1.ClusterTopologyOwnedLabel: "",
		},
		client.InNamespace(s.cluster.Namespace),
	}
}

// parseWorkerVersion parses the version of a MachineDeployment/MachinePool.
// Note: Versions of existing objects are parsed tolerantly, i.e. without requiring the v prefix or a strict semantic
// version like for the new Cluster (VER-1, VER-4), because the request can't change them.
func parseWorkerVersion(kind, name, v string) (semver.Version, error) {
	parsed, err := semver.ParseTolerant(v)
	if err != nil {
		// NOTE: this should never happen. Nevertheless, handling this for extra caution.
		return semver.Version{}, fmt.Errorf("failed to parse version %s of %s %s: %w", v, kind, name, err)
	}
	return parsed, nil
}
