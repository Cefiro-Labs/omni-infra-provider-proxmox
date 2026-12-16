// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (internal/autoscaler), Copyright (c) 2026 Bear Binary, MIT License.

// Package autoscaler implements the experimental Kubernetes Cluster Autoscaler
// external-gRPC cloud provider for Omni MachineSets backed by Proxmox VMs.
//
// It ships as the `autoscaler` subcommand of the provider binary. Opt-in is per
// MachineClass via the proxmox.omni.siderolabs.io/autoscale-* annotations; a class
// without both the min and max annotations is never discovered as a node group.
//
// Status: EXPERIMENTAL. Scale-up only. See docs/autoscaler.md.
package autoscaler

import (
	"fmt"
	"strconv"
	"strings"
)

// Annotation keys read from Omni MachineClass resources.
const (
	// AnnotationAutoscaleMin is the node group minimum. Required, integer >= 0.
	AnnotationAutoscaleMin = "proxmox.omni.siderolabs.io/autoscale-min"

	// AnnotationAutoscaleMax is the node group maximum. Required, integer >= min.
	AnnotationAutoscaleMax = "proxmox.omni.siderolabs.io/autoscale-max"

	// AnnotationAutoscaleCapacityGate selects the capacity check policy: "hard" (default) or "soft".
	// Unknown values fail the parse and skip the node group.
	AnnotationAutoscaleCapacityGate = "proxmox.omni.siderolabs.io/autoscale-capacity-gate"

	// AnnotationAutoscaleMinFreeMemoryGiB is the free memory (GiB, summed over the measured Proxmox nodes)
	// that must remain after the new VMs are placed. Optional; "0" disables the memory check entirely.
	AnnotationAutoscaleMinFreeMemoryGiB = "proxmox.omni.siderolabs.io/autoscale-min-free-memory-gib"

	// AnnotationAutoscaleNodeGroup restricts capacity measurement to a node group declared in the
	// provider config file (proxmox.nodeGroups). Optional, mutually exclusive with AnnotationAutoscaleNodes.
	AnnotationAutoscaleNodeGroup = "proxmox.omni.siderolabs.io/autoscale-node-group"

	// AnnotationAutoscaleNodes restricts capacity measurement to a comma-separated list of Proxmox nodes.
	// Optional, mutually exclusive with AnnotationAutoscaleNodeGroup.
	AnnotationAutoscaleNodes = "proxmox.omni.siderolabs.io/autoscale-nodes"
)

// CapacityGate selects how strict the capacity check is on scale-up.
type CapacityGate string

const (
	// CapacityGateHard refuses scale-up when the capacity check fails.
	CapacityGateHard CapacityGate = "hard"

	// CapacityGateSoft logs a warning and scales up anyway.
	CapacityGateSoft CapacityGate = "soft"
)

// DefaultMinFreeMemoryGiB is the free-memory reserve applied when the annotation is absent.
const DefaultMinFreeMemoryGiB = 8

// Config is the validated autoscaling configuration of one MachineClass.
type Config struct {
	CapacityGate     CapacityGate
	NodeGroup        string
	Nodes            []string
	Min              int
	Max              int
	MinFreeMemoryGiB int
}

// IsAutoscaleOptIn reports whether the annotations carry the min or max autoscale annotation.
func IsAutoscaleOptIn(annotations map[string]string) bool {
	_, hasMin := annotations[AnnotationAutoscaleMin]
	_, hasMax := annotations[AnnotationAutoscaleMax]

	return hasMin || hasMax
}

// ParseMachineClassAutoscaleConfig reads the autoscale annotations of a MachineClass.
//
// It returns (nil, nil) when the class is not opted in. Missing or malformed annotations on an
// opted-in class are an error: scaling to a size the operator did not ask for is worse than
// skipping the node group.
func ParseMachineClassAutoscaleConfig(annotations map[string]string) (*Config, error) {
	if !IsAutoscaleOptIn(annotations) {
		return nil, nil //nolint:nilnil
	}

	minStr, okMin := annotations[AnnotationAutoscaleMin]
	maxStr, okMax := annotations[AnnotationAutoscaleMax]

	if !okMin {
		return nil, fmt.Errorf("%s is required when %s is set", AnnotationAutoscaleMin, AnnotationAutoscaleMax)
	}

	if !okMax {
		return nil, fmt.Errorf("%s is required when %s is set", AnnotationAutoscaleMax, AnnotationAutoscaleMin)
	}

	minVal, err := parseNonNegativeInt(AnnotationAutoscaleMin, minStr)
	if err != nil {
		return nil, err
	}

	maxVal, err := parseNonNegativeInt(AnnotationAutoscaleMax, maxStr)
	if err != nil {
		return nil, err
	}

	if maxVal < minVal {
		return nil, fmt.Errorf("%s (%d) must be >= %s (%d)", AnnotationAutoscaleMax, maxVal, AnnotationAutoscaleMin, minVal)
	}

	gate, err := parseCapacityGate(annotations[AnnotationAutoscaleCapacityGate])
	if err != nil {
		return nil, err
	}

	minFreeMemoryGiB := DefaultMinFreeMemoryGiB

	if raw, ok := annotations[AnnotationAutoscaleMinFreeMemoryGiB]; ok {
		if minFreeMemoryGiB, err = parseNonNegativeInt(AnnotationAutoscaleMinFreeMemoryGiB, raw); err != nil {
			return nil, err
		}
	}

	nodeGroup := strings.TrimSpace(annotations[AnnotationAutoscaleNodeGroup])

	nodes, err := parseNodeList(annotations[AnnotationAutoscaleNodes])
	if err != nil {
		return nil, err
	}

	if nodeGroup != "" && len(nodes) > 0 {
		return nil, fmt.Errorf("%s and %s are mutually exclusive", AnnotationAutoscaleNodeGroup, AnnotationAutoscaleNodes)
	}

	return &Config{
		Min:              minVal,
		Max:              maxVal,
		CapacityGate:     gate,
		MinFreeMemoryGiB: minFreeMemoryGiB,
		NodeGroup:        nodeGroup,
		Nodes:            nodes,
	}, nil
}

func parseNonNegativeInt(annotation, raw string) (int, error) {
	raw = strings.TrimSpace(raw)

	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s %q: %w", annotation, raw, err)
	}

	if n < 0 {
		return 0, fmt.Errorf("%s %q: must be >= 0", annotation, raw)
	}

	return n, nil
}

func parseCapacityGate(raw string) (CapacityGate, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", string(CapacityGateHard):
		return CapacityGateHard, nil
	case string(CapacityGateSoft):
		return CapacityGateSoft, nil
	default:
		return "", fmt.Errorf("%s %q: want %q or %q", AnnotationAutoscaleCapacityGate, v, CapacityGateHard, CapacityGateSoft)
	}
}

func parseNodeList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}

	var nodes []string

	for part := range strings.SplitSeq(raw, ",") {
		node := strings.TrimSpace(part)
		if node == "" {
			return nil, fmt.Errorf("%s %q: empty node name", AnnotationAutoscaleNodes, raw)
		}

		nodes = append(nodes, node)
	}

	return nodes, nil
}
