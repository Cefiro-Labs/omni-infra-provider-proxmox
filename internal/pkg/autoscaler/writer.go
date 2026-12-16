// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (internal/autoscaler), Copyright (c) 2026 Bear Binary, MIT License.

package autoscaler

import (
	"context"
	"errors"
	"fmt"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
)

// ScaleWriter grows a MachineSet's machine count.
type ScaleWriter struct {
	st state.State
}

// NewScaleWriter returns a ScaleWriter. The state must be able to update MachineSets (Operator role).
func NewScaleWriter(st state.State) *ScaleWriter {
	return &ScaleWriter{st: st}
}

// ErrAtOrAboveMax is returned when the increase would exceed the node group maximum.
var ErrAtOrAboveMax = errors.New("target size would exceed node group max")

// ErrRolloutInProgress is returned when a rolling replacement started between discovery and the write.
var ErrRolloutInProgress = errors.New("rolling replacement in progress; scaling deferred")

// IncreaseMachineCount sets the MachineSet machine count to its live value + delta.
//
// The bounds and the rollout check are evaluated again inside the update against the live
// resource, so a concurrent manual edit or a rollout that started after discovery is honored.
// The capacity gate is not run here; callers run CheckCapacity first.
func (w *ScaleWriter) IncreaseMachineCount(ctx context.Context, group NodeGroup, delta int) (int, error) {
	if delta <= 0 {
		return 0, fmt.Errorf("delta must be > 0, got %d", delta)
	}

	if group.Config == nil {
		return 0, fmt.Errorf("group %q: missing autoscaler config", group.ID)
	}

	if group.CurrentSize+delta > group.Config.Max {
		return 0, fmt.Errorf("%w: group %q current=%d delta=%d max=%d", ErrAtOrAboveMax, group.ID, group.CurrentSize, delta, group.Config.Max)
	}

	current, err := safe.StateGetByID[*omni.MachineSet](ctx, w.st, group.ID)
	if err != nil {
		return 0, fmt.Errorf("get MachineSet %q: %w", group.ID, err)
	}

	// Mirror the provider's rollout writes: Omni rejects an update whose owner differs from the resource's.
	updated, err := safe.StateUpdateWithConflicts(ctx, w.st, current.Metadata(), func(ms *omni.MachineSet) error {
		if raw, active := rolloutInProgress(ms.Metadata()); active {
			return fmt.Errorf("%w: group %q target size %q", ErrRolloutInProgress, group.ID, raw)
		}

		alloc := machineSetAllocation(ms)
		if alloc == nil {
			return fmt.Errorf("group %q: MachineSet has no machine allocation", group.ID)
		}

		liveNew := int(alloc.MachineCount) + delta
		if liveNew > group.Config.Max {
			return fmt.Errorf("%w: group %q live_current=%d delta=%d max=%d", ErrAtOrAboveMax, group.ID, alloc.MachineCount, delta, group.Config.Max)
		}

		alloc.MachineCount = uint32(liveNew)

		return nil
	}, state.WithUpdateOwner(current.Metadata().Owner()))
	if err != nil {
		return 0, fmt.Errorf("update MachineSet %q: %w", group.ID, err)
	}

	return int(machineSetAllocation(updated).MachineCount), nil
}
