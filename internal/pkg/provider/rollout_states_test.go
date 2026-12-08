// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

// infraProviderOnlyState mimics Omni's authorization for an infra provider key: it can only
// see infra resources and the provider namespace, everything else is PermissionDenied.
type infraProviderOnlyState struct {
	state.State
}

func (s infraProviderOnlyState) allowed(ptr resource.Pointer) bool {
	switch ptr.Type() {
	case infra.MachineRequestType, infra.MachineRequestStatusType:
		return true
	}

	return ptr.Namespace() == resources.MachineExtension{}.ResourceDefinition().DefaultNamespace
}

func (s infraProviderOnlyState) Get(ctx context.Context, ptr resource.Pointer, opts ...state.GetOption) (resource.Resource, error) {
	if !s.allowed(ptr) {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed")
	}

	return s.State.Get(ctx, ptr, opts...)
}

func (s infraProviderOnlyState) Update(ctx context.Context, res resource.Resource, opts ...state.UpdateOption) error {
	if !s.allowed(res.Metadata()) {
		return status.Errorf(codes.PermissionDenied, "not allowed")
	}

	return s.State.Update(ctx, res, opts...)
}

// seedOmniSingleNodeSet creates the resources the way Omni lays them out: the MachineRequestSet has
// the MachineSet's ID, and its MachineRequests only carry the provider and request set labels.
func seedOmniSingleNodeSet(t *testing.T, st state.State, setID, oldProvider, newProvider string) *omni.MachineSet {
	t.Helper()

	ctx := t.Context()

	mc := omni.NewMachineClass("proxmox-small")
	mc.TypedSpec().Value.AutoProvision = &specs.MachineClassSpec_Provision{ProviderId: "proxmox", ProviderData: newProvider}
	require.NoError(t, st.Create(ctx, mc))

	ms := omni.NewMachineSet(setID)
	ms.TypedSpec().Value.MachineClass = &specs.MachineSetSpec_MachineAllocation{Name: "proxmox-small", MachineCount: 1}
	require.NoError(t, st.Create(ctx, ms))

	mrs := omni.NewMachineRequestSet(setID)
	mrs.TypedSpec().Value.MachineCount = 1
	mrs.TypedSpec().Value.ProviderData = newProvider
	require.NoError(t, st.Create(ctx, mrs))

	seedProvisionedMachine(t, st, setID, "req-1", "uuid-1", 101, oldProvider, oldProvider, true)

	return ms
}

func TestRolloutWithInfraProviderKeyOnlyDoesNotPretendNothingChanged(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	inner := state.WrapCore(inmem.NewState())
	ms := seedOmniSingleNodeSet(t, inner, "talos-workers", "cores: 2\n", "cores: 4\n")

	st := infraProviderOnlyState{State: inner}

	cfg := MachineSetUpdaterConfig{
		Provisioner: NewProvisioner(nil),
		State:       st,
		ProviderID:  "proxmox",
		Strategy:    MachineSetUpdateStrategyRolling,
	}

	// Must not fail the whole sync, and must not touch the MachineSet it cannot read.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	msCur, err := safe.StateGetByID[*omni.MachineSet](ctx, inner, ms.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, uint32(1), msCur.TypedSpec().Value.MachineClass.MachineCount)
}

func TestRolloutUsesSeparateClusterStateForOmniResources(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	inner := state.WrapCore(inmem.NewState())
	ms := seedOmniSingleNodeSet(t, inner, "talos-workers", "cores: 2\n", "cores: 4\n")

	cfg := MachineSetUpdaterConfig{
		Provisioner:  NewProvisioner(nil),
		State:        infraProviderOnlyState{State: inner},
		ClusterState: inner,
		ProviderID:   "proxmox",
		Strategy:     MachineSetUpdateStrategyRolling,
	}

	// The MachineRequest still has the old ProviderData (Omni never rewrites it); the change is
	// detected through the MachineRequestSet and the 1-node set is surged to 2.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	msCur, err := safe.StateGetByID[*omni.MachineSet](ctx, inner, ms.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, uint32(2), msCur.TypedSpec().Value.MachineClass.MachineCount)

	target, ok := msCur.Metadata().Annotations().Get(rollingReplaceTargetSizeAnnotation)
	require.True(t, ok)
	require.Equal(t, "1", target)
}

func TestIsPermissionDenied(t *testing.T) {
	t.Parallel()

	require.True(t, isPermissionDenied(status.Error(codes.PermissionDenied, "nope")))
	require.False(t, isPermissionDenied(status.Error(codes.NotFound, "nope")))
	require.False(t, isPermissionDenied(nil))
}

func TestControlPlaneSetsNeverRecreateInPlace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	ms := omni.NewMachineSet("talos-control-planes")
	ms.Metadata().Labels().Set(omni.LabelControlPlaneRole, "")
	ms.Metadata().Annotations().Set(rolloutStrategyAnnotation, "recreate")
	ms.TypedSpec().Value.MachineClass = &specs.MachineSetSpec_MachineAllocation{Name: "proxmox-cp", MachineCount: 1}
	require.NoError(t, st.Create(ctx, ms))

	seedProvisionedMachine(t, st, ms.Metadata().ID(), "cp-1", "uuid-cp-1", 101, "cores: 2\n", "cores: 4\n", true)

	cfg := MachineSetUpdaterConfig{
		Provisioner: NewProvisioner(nil),
		State:       st,
		ProviderID:  "proxmox",
		Strategy:    MachineSetUpdateStrategyRolling,
	}

	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	// The only control plane node must stay until its replacement is ready: surge instead.
	req, err := safe.StateGetByID[*infra.MachineRequest](ctx, st, "cp-1")
	require.NoError(t, err)
	require.Equal(t, resource.PhaseRunning, req.Metadata().Phase())

	msCur, err := safe.StateGetByID[*omni.MachineSet](ctx, st, ms.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, uint32(2), msCur.TypedSpec().Value.MachineClass.MachineCount)
}
