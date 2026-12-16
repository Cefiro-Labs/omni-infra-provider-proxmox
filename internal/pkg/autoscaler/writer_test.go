// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (internal/autoscaler), Copyright (c) 2026 Bear Binary, MIT License.

package autoscaler_test

import (
	"testing"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler"
)

func group(id string, current, maxSize int) autoscaler.NodeGroup {
	return autoscaler.NodeGroup{ID: id, CurrentSize: current, Config: &autoscaler.Config{Min: 0, Max: maxSize}}
}

func TestIncreaseMachineCount(t *testing.T) {
	t.Parallel()

	st := newState()
	seedMachineSet(t, st, "ms", "workers", 2, setOpts{})
	seedMachineSet(t, st, "legacy", "workers", 1, setOpts{legacyField: true})

	w := autoscaler.NewScaleWriter(st)

	newSize, err := w.IncreaseMachineCount(t.Context(), group("ms", 2, 5), 2)
	require.NoError(t, err)
	assert.Equal(t, 4, newSize)
	assert.Equal(t, uint32(4), getMachineCount(t, st, "ms"))

	newSize, err = w.IncreaseMachineCount(t.Context(), group("legacy", 1, 5), 1)
	require.NoError(t, err)
	assert.Equal(t, 2, newSize)
	assert.Equal(t, uint32(2), getMachineCount(t, st, "legacy"))
}

func TestIncreaseMachineCountRejections(t *testing.T) {
	t.Parallel()

	st := newState()
	seedMachineSet(t, st, "ms", "workers", 2, setOpts{})
	seedMachineSet(t, st, "rolling", "workers", 4, setOpts{annotations: map[string]string{autoscaler.RolloutTargetSizeAnnotation: "3"}})

	w := autoscaler.NewScaleWriter(st)

	_, err := w.IncreaseMachineCount(t.Context(), group("ms", 2, 3), 2)
	require.ErrorIs(t, err, autoscaler.ErrAtOrAboveMax)

	_, err = w.IncreaseMachineCount(t.Context(), group("ms", 2, 3), 0)
	require.ErrorContains(t, err, "delta must be > 0")

	// Discovery saw 1 machine, but the live count was raised to 3 meanwhile: the live value wins.
	_, err = safe.StateUpdateWithConflicts(t.Context(), st, omni.NewMachineSet("ms").Metadata(), func(ms *omni.MachineSet) error {
		ms.TypedSpec().Value.MachineAllocation.MachineCount = 3

		return nil
	})
	require.NoError(t, err)

	_, err = w.IncreaseMachineCount(t.Context(), group("ms", 1, 3), 1)
	require.ErrorIs(t, err, autoscaler.ErrAtOrAboveMax)

	// A rolling replacement started after discovery: the write is deferred, the count is untouched.
	_, err = w.IncreaseMachineCount(t.Context(), group("rolling", 4, 10), 1)
	require.ErrorIs(t, err, autoscaler.ErrRolloutInProgress)
	assert.Equal(t, uint32(4), getMachineCount(t, st, "rolling"))
	assert.Equal(t, uint32(3), getMachineCount(t, st, "ms"))
}

func TestIncreaseMachineCountKeepsOwner(t *testing.T) {
	t.Parallel()

	st := newState()

	ms := omni.NewMachineSet("owned")
	ms.Metadata().Labels().Set(omni.LabelCluster, testCluster)
	ms.TypedSpec().Value.MachineAllocation = &specs.MachineSetSpec_MachineAllocation{Name: "workers", MachineCount: 1}

	require.NoError(t, st.Create(t.Context(), ms, state.WithCreateOwner("SomeController")))

	newSize, err := autoscaler.NewScaleWriter(st).IncreaseMachineCount(t.Context(), group("owned", 1, 5), 1)
	require.NoError(t, err)
	assert.Equal(t, 2, newSize)
}
