// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package autoscaler

import (
	"strconv"

	"github.com/cosi-project/runtime/pkg/resource"
)

// RolloutTargetSizeAnnotation is written by the provider's rolling replacement on a MachineSet
// while it surges MachineCount above the size the operator asked for, and removed (with
// MachineCount restored to it) when the rollout finishes.
//
// It must match rollingReplaceTargetSizeAnnotation in internal/pkg/provider; a test in that
// package asserts the two are equal. The autoscaler does not import the provider rollout code,
// the annotation is the whole contract.
//
// Scaling a MachineSet while it is set would be undone: the rollout restores MachineCount to
// the saved target size when it completes. The autoscaler therefore pauses such node groups.
const RolloutTargetSizeAnnotation = "proxmox.omni.siderolabs.io/rolling-replace-target-size"

// rolloutInProgress mirrors the provider's readTargetSizeAnnotation: only a positive integer
// target size marks an active rolling replacement, anything else is ignored by the rollout
// and therefore by the autoscaler too.
func rolloutInProgress(md *resource.Metadata) (string, bool) {
	raw, ok := md.Annotations().Get(RolloutTargetSizeAnnotation)
	if !ok {
		return "", false
	}

	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return raw, false
	}

	return raw, true
}
