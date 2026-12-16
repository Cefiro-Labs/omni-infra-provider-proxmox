// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"fmt"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// seedScaledDownSet lays out a 3-machine worker set the user has just scaled to 0 in Omni, before
// Omni has started removing the nodes. annotations are left on the MachineSet as an interrupted
// rollout would leave them. The MachineRequestSet asks for "cores: 4"; applied is what the VMs run.
func seedScaledDownSet(t *testing.T, applied string, annotations map[string]string) (state.State, string) {
	t.Helper()

	const setID = "talos-workers"

	st := state.WrapCore(inmem.NewState())

	ms := omni.NewMachineSet(setID)
	ms.TypedSpec().Value.MachineAllocation = &specs.MachineSetSpec_MachineAllocation{Name: "proxmox-workers", MachineCount: 0}

	for k, v := range annotations {
		ms.Metadata().Annotations().Set(k, v)
	}

	require.NoError(t, st.Create(t.Context(), ms))

	mrs := omni.NewMachineRequestSet(setID)
	mrs.TypedSpec().Value.MachineCount = 3
	mrs.TypedSpec().Value.ProviderData = "cores: 4\n"
	require.NoError(t, st.Create(t.Context(), mrs))

	for i := 1; i <= 3; i++ {
		seedProvisionedMachine(t, st, setID, fmt.Sprintf("req-%d", i), fmt.Sprintf("uuid-%d", i), int32(100+i), applied, applied, true)
	}

	return st, setID
}

func syncOnce(t *testing.T, st state.State) {
	t.Helper()

	require.NoError(t, syncProvisionedMachines(t.Context(), MachineSetUpdaterConfig{
		Provisioner:  NewProvisioner(nil),
		State:        st,
		ClusterState: st,
		ProviderID:   "proxmox",
		Strategy:     MachineSetUpdateStrategyRolling,
	}, zaptest.NewLogger(t)))
}

func requireUserScaleKept(t *testing.T, st state.State, setID string) {
	t.Helper()

	ms, err := safe.StateGetByID[*omni.MachineSet](t.Context(), st, setID)
	require.NoError(t, err)

	assert.Equal(t, uint32(0), machineSetAllocation(ms).MachineCount, "the user's scale down must not be undone")

	_, hasTarget := ms.Metadata().Annotations().Get(rollingReplaceTargetSizeAnnotation)
	assert.False(t, hasTarget, "an abandoned rollout must release the MachineSet")

	for i := 1; i <= 3; i++ {
		req, err := safe.StateGetByID[*infra.MachineRequest](t.Context(), st, fmt.Sprintf("req-%d", i))
		require.NoError(t, err)
		assert.Equal(t, resource.PhaseRunning, req.Metadata().Phase(), "the provider must leave the scale down to Omni")
	}
}

func TestScaleToZeroAfterFinishedRolloutLeftoverIsKept(t *testing.T) {
	t.Parallel()

	st, setID := seedScaledDownSet(t, "cores: 4\n", map[string]string{rollingReplaceTargetSizeAnnotation: "3"})

	for range 3 {
		syncOnce(t, st)
	}

	requireUserScaleKept(t, st, setID)
}

func TestScaleToZeroDuringRolloutIsKept(t *testing.T) {
	t.Parallel()

	st, setID := seedScaledDownSet(t, "cores: 2\n", map[string]string{rollingReplaceTargetSizeAnnotation: "3"})

	for range 3 {
		syncOnce(t, st)
	}

	requireUserScaleKept(t, st, setID)
}

func TestScaleToZeroWithOutdatedMachinesIsKept(t *testing.T) {
	t.Parallel()

	st, setID := seedScaledDownSet(t, "cores: 2\n", nil)

	for range 3 {
		syncOnce(t, st)
	}

	requireUserScaleKept(t, st, setID)
}

func TestScaleDownBelowRecordedSurgeAbandonsRollout(t *testing.T) {
	t.Parallel()

	// The provider surged 3 -> 4 and recorded it; the user then scaled to 0.
	st, setID := seedScaledDownSet(t, "cores: 2\n", map[string]string{
		rollingReplaceTargetSizeAnnotation:   "3",
		rollingReplaceExpectedSizeAnnotation: "4",
	})

	syncOnce(t, st)

	requireUserScaleKept(t, st, setID)
}

func TestScaleToZeroWithRecreateStrategyLeavesRequestsToOmni(t *testing.T) {
	t.Parallel()

	st, setID := seedScaledDownSet(t, "cores: 2\n", map[string]string{rolloutStrategyAnnotation: "recreate"})

	syncOnce(t, st)

	requireUserScaleKept(t, st, setID)
}
