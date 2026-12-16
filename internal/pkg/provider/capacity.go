// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/luthermonson/go-proxmox"
	"go.uber.org/zap"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/observability"
)

// CapacityMode selects what placement does when a node lacks free memory for a new VM.
type CapacityMode string

const (
	// CapacityModeWarn keeps the regular placement and only logs (and counts) a
	// placement on a node without enough free memory. It is the default, because
	// Proxmox reports the ZFS ARC as used memory and the ARC shrinks on demand.
	CapacityModeWarn CapacityMode = "warn"
	// CapacityModePrefer places VMs only on nodes with enough free memory while
	// any exists, and falls back to all candidates (with a warning) otherwise.
	CapacityModePrefer CapacityMode = "prefer"
	// CapacityModeEnforce refuses to place a VM when no candidate node has enough free memory.
	CapacityModeEnforce CapacityMode = "enforce"
)

// ParseCapacityMode validates a capacity mode; empty selects CapacityModeWarn.
func ParseCapacityMode(s string) (CapacityMode, error) {
	switch CapacityMode(s) {
	case "":
		return CapacityModeWarn, nil
	case CapacityModeWarn, CapacityModePrefer, CapacityModeEnforce:
		return CapacityMode(s), nil
	}

	return "", fmt.Errorf("unknown capacity mode %q: use warn, prefer or enforce", s)
}

// CapacityPolicy configures the memory capacity check done when picking a node.
type CapacityPolicy struct {
	Mode CapacityMode
	// MemoryOvercommitRatio additionally limits the memory committed to running
	// VMs (the sum of their configured maximum memory, plus the new VM) to this
	// multiple of the node's physical memory. 0 disables this check.
	MemoryOvercommitRatio float64
}

// WithCapacityPolicy sets the memory capacity policy used by placement.
func WithCapacityPolicy(policy CapacityPolicy) ProvisionerOption {
	return func(p *Provisioner) {
		p.capacity = policy
	}
}

// WithMetrics records provider metrics on m.
func WithMetrics(m *observability.Metrics) ProvisionerOption {
	return func(p *Provisioner) {
		p.metrics = m
	}
}

// capacityNeedsVMs reports whether the capacity policy needs the cluster VM list.
func (p *Provisioner) capacityNeedsVMs() bool {
	return (p.capacity.Mode != "" && p.capacity.Mode != CapacityModeWarn) || p.capacity.MemoryOvercommitRatio > 0
}

var errInsufficientMemory = errors.New("insufficient free memory")

// nodeShortfall explains why a node cannot take a VM of requested bytes, or returns "" when it can.
// pending is memory reserved on the node by placements that have not started their VM yet.
func nodeShortfall(ns nodeStatus, requested, pending uint64, ratio float64) string {
	free := ns.FreeMem
	if pending >= free {
		free = 0
	} else {
		free -= pending
	}

	if requested > free {
		return fmt.Sprintf("%s: %d MiB free", ns.Name, free/mib)
	}

	if ratio > 0 && ns.MaxMem > 0 {
		limit := uint64(float64(ns.MaxMem) * ratio)
		if committed := ns.CommittedMem + pending + requested; committed > limit {
			return fmt.Sprintf("%s: %d MiB committed of %d MiB allowed (overcommit ratio %g)",
				ns.Name, (ns.CommittedMem+pending)/mib, limit/mib, ratio)
		}
	}

	return ""
}

const mib = 1024 * 1024

// applyCapacityPolicy filters candidate nodes by free memory according to the policy.
// It returns the nodes placement may choose from, which is never empty unless it returns an error.
func (p *Provisioner) applyCapacityPolicy(logger *zap.Logger, nodes []nodeStatus, requested uint64, pending map[string]uint64) ([]nodeStatus, error) {
	mode := p.capacity.Mode
	if mode == "" {
		mode = CapacityModeWarn
	}

	fitting := make([]nodeStatus, 0, len(nodes))

	var shortfalls []string

	for _, ns := range nodes {
		if reason := nodeShortfall(ns, requested, pending[ns.Name], p.capacity.MemoryOvercommitRatio); reason != "" {
			shortfalls = append(shortfalls, reason)

			continue
		}

		fitting = append(fitting, ns)
	}

	if len(shortfalls) == 0 {
		return nodes, nil
	}

	if len(fitting) > 0 && mode != CapacityModeWarn {
		logger.Debug("skipping nodes without enough free memory", zap.Strings("nodes", shortfalls))

		return fitting, nil
	}

	if len(fitting) > 0 {
		// Warn mode: keep regular placement. The chosen node is checked after the pick.
		return nodes, nil
	}

	err := fmt.Errorf("%w: no eligible node has %d MiB available for the VM (%s)", errInsufficientMemory, requested/mib, strings.Join(shortfalls, "; "))

	if mode == CapacityModeEnforce {
		p.recordCapacityRejection("reject")

		return nil, err
	}

	p.recordCapacityRejection("warn")
	logger.Warn("placing VM although no candidate node reports enough free memory; the VM may fail to start", zap.Error(err))

	return nodes, nil
}

// warnIfPickedNodeShort logs when warn mode placed a VM on a node lacking free memory while others had room.
func (p *Provisioner) warnIfPickedNodeShort(logger *zap.Logger, picked nodeStatus, requested uint64, pending map[string]uint64) {
	if p.capacity.Mode != "" && p.capacity.Mode != CapacityModeWarn {
		return
	}

	if reason := nodeShortfall(picked, requested, pending[picked.Name], p.capacity.MemoryOvercommitRatio); reason != "" {
		p.recordCapacityRejection("warn")
		logger.Warn("selected node may not have enough free memory for the VM; set capacity.mode to prefer or enforce to avoid such nodes",
			zap.String("node", picked.Name), zap.Uint64("requested_mib", requested/mib), zap.String("detail", reason))
	}
}

func (p *Provisioner) recordCapacityRejection(action string) {
	if p.metrics != nil {
		p.metrics.CapacityRejections.WithLabelValues(action).Inc()
	}
}

// explainStartFailure turns a Proxmox out-of-memory start failure into a message that names the cause,
// instead of a raw QEMU task log line. Other errors are returned unchanged.
func explainStartFailure(err error, node string, vmid int32, memoryMiB uint64) error {
	if err == nil || observability.CategorizeError(err) != observability.ErrCategoryHostOOM {
		return err
	}

	return fmt.Errorf("proxmox node %q out of memory: cannot start VM %d requesting %d MiB "+
		"(free memory on the node, enable ballooning, lower the class memory, or set capacity.mode: enforce): %w",
		node, vmid, memoryMiB, err)
}

// checkPinnedNodeCapacity applies the capacity policy to an explicitly configured node.
// Only enforce mode refuses the placement: a pinned node has no alternative to prefer.
func (p *Provisioner) checkPinnedNodeCapacity(ctx context.Context, logger *zap.Logger, node *proxmox.NodeStatus, data Data) error {
	requested := cmp.Or(data.Memory, uint64(4096)) * mib

	ns := nodeStatus{Name: node.Node, MaxMem: node.MaxMem}
	if node.MaxMem > node.Mem {
		ns.FreeMem = node.MaxMem - node.Mem
	}

	if p.capacity.MemoryOvercommitRatio > 0 {
		cluster := new(proxmox.Cluster).New(p.proxmoxClient)

		vms, err := cluster.Resources(ctx, "vm")
		if err != nil {
			logger.Warn("cannot list VMs to check committed memory on the configured node", zap.Error(err))
		}

		for _, vm := range vms {
			if vm != nil && vm.Node == node.Node && vm.Template == 0 && vm.Status == "running" {
				ns.CommittedMem += vm.MaxMem
			}
		}
	}

	reason := nodeShortfall(ns, requested, 0, p.capacity.MemoryOvercommitRatio)
	if reason == "" {
		return nil
	}

	if p.capacity.Mode == CapacityModeEnforce {
		p.recordCapacityRejection("reject")

		return fmt.Errorf("%w: configured node cannot take a VM of %d MiB (%s)", errInsufficientMemory, requested/mib, reason)
	}

	p.recordCapacityRejection("warn")
	logger.Warn("configured node may not have enough free memory for the VM", zap.String("detail", reason))

	return nil
}
