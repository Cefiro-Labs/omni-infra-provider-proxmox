// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (internal/autoscaler), Copyright (c) 2026 Bear Binary, MIT License.

package autoscaler

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v4"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider"
)

// defaultVMMemoryMiB matches the provider's default when a MachineClass sets no memory.
const defaultVMMemoryMiB = 4096

// NodeGroup is one autoscaler-managed worker MachineSet.
type NodeGroup struct {
	Config           *Config
	ID               string
	MachineClassName string
	// RolloutTargetSize is set while a provider rolling replacement is in progress.
	RolloutTargetSize string
	// CapacityNodes are the Proxmox nodes the capacity gate measures; empty means all online nodes.
	CapacityNodes []string
	CurrentSize   int
	// VMMemoryBytes is the memory of one VM of the MachineClass.
	VMMemoryBytes uint64
	// Paused is true while a rolling replacement is in progress: Min and Max are pinned to CurrentSize.
	Paused bool
}

// Discoverer resolves the autoscaler-managed MachineSets of one Omni cluster.
type Discoverer struct {
	st         state.State
	logger     *zap.Logger
	nodeGroups map[string][]string
	cluster    string
	providerID string
}

// NewDiscoverer returns a Discoverer for one cluster. nodeGroups are the provider config file's
// proxmox.nodeGroups; providerID is the infra provider ID MachineClasses must target.
func NewDiscoverer(st state.State, cluster, providerID string, nodeGroups map[string][]string, logger *zap.Logger) *Discoverer {
	if logger == nil {
		logger = zap.NewNop()
	}

	return &Discoverer{
		st:         st,
		cluster:    cluster,
		providerID: providerID,
		nodeGroups: nodeGroups,
		logger:     logger,
	}
}

// Discover lists the autoscaler-managed node groups of the cluster.
//
// A MachineSet that cannot be classified is logged and skipped so one bad annotation never stops
// scaling of the others. An error is returned only when the MachineSets cannot be listed.
func (d *Discoverer) Discover(ctx context.Context) ([]NodeGroup, error) {
	start := time.Now()

	defer func() { metrics().ObserveRefresh(time.Since(start)) }()

	sets, err := safe.StateListAll[*omni.MachineSet](ctx, d.st, state.WithLabelQuery(resource.LabelEqual(omni.LabelCluster, d.cluster)))
	if err != nil {
		return nil, fmt.Errorf("list MachineSets for cluster %q: %w", d.cluster, err)
	}

	groups := make([]NodeGroup, 0, sets.Len())

	for ms := range sets.All() {
		group, classifyErr := d.classify(ctx, ms)
		if classifyErr != nil {
			d.logger.Warn("skipping MachineSet: classification failed", zap.String("machineset", ms.Metadata().ID()), zap.Error(classifyErr))

			continue
		}

		if group == nil {
			d.logger.Debug("skipping MachineSet: not opted in to autoscaling", zap.String("machineset", ms.Metadata().ID()))

			continue
		}

		groups = append(groups, *group)
	}

	return groups, nil
}

// machineSetAllocation mirrors the provider: the legacy MachineClass field wins over MachineAllocation.
// Omni still populates the deprecated field on older MachineSets, so it must keep being read.
func machineSetAllocation(ms *omni.MachineSet) *specs.MachineSetSpec_MachineAllocation {
	if legacy := ms.TypedSpec().Value.MachineClass; legacy != nil { //nolint:staticcheck
		return legacy
	}

	return ms.TypedSpec().Value.MachineAllocation
}

func (d *Discoverer) classify(ctx context.Context, ms *omni.MachineSet) (*NodeGroup, error) {
	// Cluster Autoscaler does not scale control planes; etcd membership must not follow pod pressure.
	if _, isCP := ms.Metadata().Labels().Get(omni.LabelControlPlaneRole); isCP {
		return nil, nil //nolint:nilnil
	}

	allocation := machineSetAllocation(ms)
	if allocation == nil || allocation.Name == "" {
		return nil, nil //nolint:nilnil
	}

	mc, err := safe.StateGetByID[*omni.MachineClass](ctx, d.st, allocation.Name)
	if err != nil {
		return nil, fmt.Errorf("get MachineClass %q: %w", allocation.Name, err)
	}

	cfg, err := ParseMachineClassAutoscaleConfig(maps.Clone(mc.Metadata().Annotations().Raw()))
	if err != nil {
		return nil, fmt.Errorf("MachineClass %q annotations: %w", allocation.Name, err)
	}

	if cfg == nil {
		return nil, nil //nolint:nilnil
	}

	if allocation.AllocationType != specs.MachineSetSpec_MachineAllocation_Static {
		return nil, fmt.Errorf("MachineSet uses allocation type %v; only a static machine count can be autoscaled", allocation.AllocationType)
	}

	autoProvision := mc.TypedSpec().Value.GetAutoProvision()
	if autoProvision == nil {
		return nil, fmt.Errorf("MachineClass %q is not an auto-provision class; the autoscaler can only grow provider-backed MachineSets", allocation.Name)
	}

	if autoProvision.ProviderId != d.providerID {
		return nil, fmt.Errorf("MachineClass %q targets provider %q, not %q", allocation.Name, autoProvision.ProviderId, d.providerID)
	}

	vmMemoryMiB, capacityNodes, err := d.resolveClassPlacement(cfg, autoProvision.ProviderData)
	if err != nil {
		return nil, fmt.Errorf("MachineClass %q: %w", allocation.Name, err)
	}

	current := int(allocation.MachineCount)

	if current < cfg.Min || current > cfg.Max {
		d.logger.Warn("MachineSet machine count is outside the annotated bounds",
			zap.String("machineset", ms.Metadata().ID()), zap.Int("current", current), zap.Int("min", cfg.Min), zap.Int("max", cfg.Max))
	}

	group := &NodeGroup{
		ID:               ms.Metadata().ID(),
		MachineClassName: allocation.Name,
		CurrentSize:      current,
		Config:           cfg,
		VMMemoryBytes:    vmMemoryMiB * 1024 * 1024,
		CapacityNodes:    capacityNodes,
	}

	if raw, active := rolloutInProgress(ms.Metadata()); active {
		// Pin the window to the current size so Cluster Autoscaler leaves the group alone
		// until the provider finishes the rolling replacement and restores the target size.
		shadow := *cfg
		shadow.Min = current
		shadow.Max = current
		group.Config = &shadow
		group.Paused = true
		group.RolloutTargetSize = raw

		metrics().IncRolloutPause(group.ID)
		d.logger.Debug("MachineSet paused during rolling replacement", zap.String("machineset", group.ID), zap.String("targetSize", raw))
	}

	return group, nil
}

// resolveClassPlacement returns the VM memory (MiB) of a MachineClass and the Proxmox nodes its
// capacity is measured on: the autoscale-nodes / autoscale-node-group annotations, else the
// class's own node / node_group when the node group is defined in the config file, else all nodes.
func (d *Discoverer) resolveClassPlacement(cfg *Config, providerData string) (uint64, []string, error) {
	var data provider.Data

	if err := yaml.Unmarshal([]byte(providerData), &data); err != nil {
		return 0, nil, fmt.Errorf("parse provider_data: %w", err)
	}

	data.Normalize()

	memory := cmp.Or(data.Memory, uint64(defaultVMMemoryMiB))

	switch {
	case len(cfg.Nodes) > 0:
		return memory, cfg.Nodes, nil
	case cfg.NodeGroup != "":
		members, ok := d.nodeGroups[cfg.NodeGroup]
		if !ok || len(members) == 0 {
			return 0, nil, fmt.Errorf("%s %q is not a node group of the provider config file", AnnotationAutoscaleNodeGroup, cfg.NodeGroup)
		}

		return memory, members, nil
	case data.Node != "":
		return memory, []string{data.Node}, nil
	case data.NodeGroup != "":
		if members, ok := d.nodeGroups[data.NodeGroup]; ok && len(members) > 0 {
			return memory, members, nil
		}

		d.logger.Debug("class node_group is not in the provider config file, measuring capacity on all nodes; set "+AnnotationAutoscaleNodeGroup+" or "+AnnotationAutoscaleNodes+" to narrow it",
			zap.String("nodeGroup", data.NodeGroup))
	}

	return memory, nil, nil
}
