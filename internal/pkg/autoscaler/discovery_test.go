// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (internal/autoscaler), Copyright (c) 2026 Bear Binary, MIT License.

package autoscaler_test

import (
	"testing"

	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler"
)

func TestDiscoverEmptyCluster(t *testing.T) {
	t.Parallel()

	groups, err := autoscaler.NewDiscoverer(newState(), testCluster, testProvider, nil, zaptest.NewLogger(t)).Discover(t.Context())
	require.NoError(t, err)
	assert.Empty(t, groups)
}

func TestDiscoverClassifiesMachineSets(t *testing.T) {
	t.Parallel()

	st := newState()
	nodeGroups := map[string][]string{"rack-a": {"pve1", "pve2"}}

	seedMachineClass(t, st, "workers", testProvider, "memory: 8192\nnode_group: rack-a\n", optIn("1", "5"))
	seedMachineClass(t, st, "grouped", testProvider, "compute:\n  memory: 2048\n", optIn("0", "3", autoscaler.AnnotationAutoscaleNodes, "pve3"))
	seedMachineClass(t, st, "defaults", testProvider, "", optIn("1", "2"))
	seedMachineClass(t, st, "plain", testProvider, "", nil)
	seedMachineClass(t, st, "other-provider", "truenas", "", optIn("1", "2"))
	seedMachineClass(t, st, "bad-annotations", testProvider, "", optIn("3", "1"))
	seedMachineClass(t, st, "unknown-group", testProvider, "", optIn("1", "2", autoscaler.AnnotationAutoscaleNodeGroup, "nope"))
	seedMachineClass(t, st, "bad-data", testProvider, "memory: [", optIn("1", "2"))

	seedMachineSet(t, st, "ms-workers", "workers", 2, setOpts{})
	seedMachineSet(t, st, "ms-grouped", "grouped", 1, setOpts{legacyField: true})
	seedMachineSet(t, st, "ms-defaults", "defaults", 1, setOpts{})
	seedMachineSet(t, st, "ms-cp", "workers", 3, setOpts{controlPlane: true})
	seedMachineSet(t, st, "ms-plain", "plain", 1, setOpts{})
	seedMachineSet(t, st, "ms-other-provider", "other-provider", 1, setOpts{})
	seedMachineSet(t, st, "ms-bad-annotations", "bad-annotations", 1, setOpts{})
	seedMachineSet(t, st, "ms-unknown-group", "unknown-group", 1, setOpts{})
	seedMachineSet(t, st, "ms-bad-data", "bad-data", 1, setOpts{})
	seedMachineSet(t, st, "ms-unlimited", "workers", 0, setOpts{allocType: specs.MachineSetSpec_MachineAllocation_Unlimited})
	seedMachineSet(t, st, "ms-missing-class", "missing", 1, setOpts{})
	seedMachineSet(t, st, "ms-other-cluster", "workers", 1, setOpts{cluster: "other"})

	groups, err := autoscaler.NewDiscoverer(st, testCluster, testProvider, nodeGroups, zaptest.NewLogger(t)).Discover(t.Context())
	require.NoError(t, err)

	byID := map[string]autoscaler.NodeGroup{}
	for _, g := range groups {
		byID[g.ID] = g
	}

	require.Len(t, byID, 3, "only the opted-in, valid worker MachineSets of this cluster are node groups")

	workers := byID["ms-workers"]
	assert.Equal(t, 2, workers.CurrentSize)
	assert.Equal(t, uint64(8192)*1024*1024, workers.VMMemoryBytes)
	assert.Equal(t, []string{"pve1", "pve2"}, workers.CapacityNodes, "class node_group defined in the config file")
	assert.False(t, workers.Paused)

	grouped := byID["ms-grouped"]
	assert.Equal(t, uint64(2048)*1024*1024, grouped.VMMemoryBytes, "grouped compute section is normalized")
	assert.Equal(t, []string{"pve3"}, grouped.CapacityNodes)
	assert.Equal(t, 1, grouped.CurrentSize, "legacy MachineClass allocation field is read")

	defaults := byID["ms-defaults"]
	assert.Equal(t, uint64(4096)*1024*1024, defaults.VMMemoryBytes, "provider default memory")
	assert.Empty(t, defaults.CapacityNodes)
}

func TestDiscoverPausesDuringRollingReplacement(t *testing.T) {
	t.Parallel()

	st := newState()

	seedMachineClass(t, st, "workers", testProvider, "", optIn("1", "5"))
	seedMachineSet(t, st, "ms-rolling", "workers", 4, setOpts{annotations: map[string]string{autoscaler.RolloutTargetSizeAnnotation: "3"}})
	seedMachineSet(t, st, "ms-garbage", "workers", 2, setOpts{annotations: map[string]string{autoscaler.RolloutTargetSizeAnnotation: "x"}})

	groups, err := autoscaler.NewDiscoverer(st, testCluster, testProvider, nil, zaptest.NewLogger(t)).Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, groups, 2)

	for _, g := range groups {
		switch g.ID {
		case "ms-rolling":
			assert.True(t, g.Paused)
			assert.Equal(t, 4, g.Config.Min)
			assert.Equal(t, 4, g.Config.Max)
		case "ms-garbage":
			assert.False(t, g.Paused, "the provider ignores a non-numeric target size, so does the autoscaler")
			assert.Equal(t, 5, g.Config.Max)
		}
	}
}
