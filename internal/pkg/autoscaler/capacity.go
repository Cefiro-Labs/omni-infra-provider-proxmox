// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (internal/autoscaler), Copyright (c) 2026 Bear Binary, MIT License.

package autoscaler

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// NodeMemory is the free memory of one online Proxmox node.
type NodeMemory struct {
	Name      string
	FreeBytes uint64
}

// CapacityQuery reports the free memory of the online Proxmox nodes.
type CapacityQuery interface {
	NodeFreeMemory(ctx context.Context) ([]NodeMemory, error)
}

// Outcome is the result of a capacity check.
type Outcome int

const (
	// OutcomeAllowed means the scale-up may proceed.
	OutcomeAllowed Outcome = iota
	// OutcomeDeniedHard means the hard gate refused the scale-up.
	OutcomeDeniedHard
	// OutcomeWarnedSoft means the soft gate would have refused the scale-up; it proceeds anyway.
	OutcomeWarnedSoft
	// OutcomeErrored means capacity could not be measured; the gate fails closed.
	OutcomeErrored
)

// String returns a label-friendly name for the outcome.
func (o Outcome) String() string {
	switch o {
	case OutcomeAllowed:
		return "allowed"
	case OutcomeDeniedHard:
		return "denied_hard"
	case OutcomeWarnedSoft:
		return "warned_soft"
	case OutcomeErrored:
		return "errored"
	default:
		return "unknown"
	}
}

// Decision is the full result of a capacity check.
type Decision struct {
	Reason  string
	Outcome Outcome
}

// Allowed reports whether the scale-up may proceed.
func (d Decision) Allowed() bool {
	return d.Outcome == OutcomeAllowed || d.Outcome == OutcomeWarnedSoft
}

const bytesPerGiB = 1024 * 1024 * 1024

// CapacityRequest describes one scale-up to check.
type CapacityRequest struct {
	// Nodes restricts the measurement to these Proxmox nodes; empty means every online node.
	Nodes []string
	// VMMemoryBytes is the memory of one new VM.
	VMMemoryBytes uint64
	// Delta is the number of VMs to add.
	Delta int
}

// CheckCapacity evaluates the memory gate for a scale-up.
//
// Two conditions must hold on the measured online nodes:
//   - every new VM fits on a single node (VMs cannot span nodes), packing greedily;
//   - the free memory summed over those nodes, minus the new VMs, stays at or above
//     cfg.MinFreeMemoryGiB.
//
// MinFreeMemoryGiB == 0 disables the check. A query failure returns OutcomeErrored
// in both gate modes, so an unreachable Proxmox API never lets the autoscaler run blind.
func CheckCapacity(ctx context.Context, q CapacityQuery, cfg Config, req CapacityRequest) Decision {
	if cfg.MinFreeMemoryGiB == 0 || q == nil {
		return Decision{Outcome: OutcomeAllowed}
	}

	if req.Delta <= 0 || req.VMMemoryBytes == 0 {
		return Decision{Outcome: OutcomeErrored, Reason: fmt.Sprintf("invalid capacity request: delta=%d vm_memory_bytes=%d", req.Delta, req.VMMemoryBytes)}
	}

	all, err := q.NodeFreeMemory(ctx)
	if err != nil {
		return Decision{Outcome: OutcomeErrored, Reason: "Proxmox node memory query failed: " + err.Error()}
	}

	nodes := all

	var missing []string

	if len(req.Nodes) > 0 {
		nodes = make([]NodeMemory, 0, len(req.Nodes))

		for _, name := range req.Nodes {
			idx := slices.IndexFunc(all, func(n NodeMemory) bool { return n.Name == name })
			if idx < 0 {
				missing = append(missing, name)

				continue
			}

			nodes = append(nodes, all[idx])
		}
	}

	var (
		totalFree uint64
		slots     uint64
	)

	for _, n := range nodes {
		totalFree += n.FreeBytes
		slots += n.FreeBytes / req.VMMemoryBytes
	}

	var reasons []string

	if len(nodes) == 0 {
		reasons = append(reasons, "no online Proxmox node to place VMs on")
	} else if slots < uint64(req.Delta) {
		reasons = append(reasons, fmt.Sprintf("only %d of %d VMs with %d MiB fit on the free memory of nodes %s",
			slots, req.Delta, req.VMMemoryBytes/(1024*1024), nodeNames(nodes)))
	}

	needed := uint64(req.Delta) * req.VMMemoryBytes
	reserve := uint64(cfg.MinFreeMemoryGiB) * bytesPerGiB

	if len(nodes) > 0 && (totalFree < needed || totalFree-needed < reserve) {
		var left uint64
		if totalFree > needed {
			left = totalFree - needed
		}

		reasons = append(reasons, fmt.Sprintf("free memory after scale-up %d GiB < reserve %d GiB", left/bytesPerGiB, cfg.MinFreeMemoryGiB))
	}

	if len(reasons) == 0 {
		return Decision{Outcome: OutcomeAllowed}
	}

	if len(missing) > 0 {
		reasons = append(reasons, "offline or unknown nodes not counted: "+strings.Join(missing, ","))
	}

	reason := strings.Join(reasons, "; ")

	if cfg.CapacityGate == CapacityGateSoft {
		return Decision{Outcome: OutcomeWarnedSoft, Reason: reason}
	}

	return Decision{Outcome: OutcomeDeniedHard, Reason: reason}
}

func nodeNames(nodes []NodeMemory) string {
	names := make([]string, 0, len(nodes))
	for _, n := range nodes {
		names = append(names, n.Name)
	}

	return strings.Join(names, ",")
}
