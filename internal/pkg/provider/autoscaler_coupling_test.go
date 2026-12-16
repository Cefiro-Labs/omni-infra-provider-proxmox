// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider"
)

// The autoscaler pauses a MachineSet while a rolling replacement holds this annotation; renaming
// it on one side only would let the autoscaler grow a MachineSet the rollout then shrinks back.
func TestAutoscalerRolloutAnnotationMatches(t *testing.T) {
	t.Parallel()

	assert.Equal(t, provider.RollingReplaceTargetSizeAnnotation, autoscaler.RolloutTargetSizeAnnotation)
}
