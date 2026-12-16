// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (internal/autoscaler), Copyright (c) 2026 Bear Binary, MIT License.

package autoscaler_test

import (
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/stretchr/testify/require"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler"
)

const (
	testCluster  = "talos-home"
	testProvider = "proxmox"
)

func newState() state.State {
	return state.WrapCore(inmem.NewState())
}

func optIn(minSize, maxSize string, extra ...string) map[string]string {
	a := map[string]string{autoscaler.AnnotationAutoscaleMin: minSize, autoscaler.AnnotationAutoscaleMax: maxSize}

	for i := 0; i+1 < len(extra); i += 2 {
		a[extra[i]] = extra[i+1]
	}

	return a
}

func seedMachineClass(t *testing.T, st state.State, name, providerID, providerData string, annotations map[string]string) {
	t.Helper()

	mc := omni.NewMachineClass(name)
	mc.TypedSpec().Value.AutoProvision = &specs.MachineClassSpec_Provision{ProviderId: providerID, ProviderData: providerData}

	for k, v := range annotations {
		mc.Metadata().Annotations().Set(k, v)
	}

	require.NoError(t, st.Create(t.Context(), mc))
}

type setOpts struct {
	annotations  map[string]string
	cluster      string
	allocType    specs.MachineSetSpec_MachineAllocation_Type
	legacyField  bool
	controlPlane bool
}

func seedMachineSet(t *testing.T, st state.State, id, machineClass string, count uint32, opts setOpts) {
	t.Helper()

	ms := omni.NewMachineSet(id)
	ms.Metadata().Labels().Set(omni.LabelCluster, cmpOr(opts.cluster, testCluster))

	if opts.controlPlane {
		ms.Metadata().Labels().Set(omni.LabelControlPlaneRole, "")
	} else {
		ms.Metadata().Labels().Set(omni.LabelWorkerRole, "")
	}

	for k, v := range opts.annotations {
		ms.Metadata().Annotations().Set(k, v)
	}

	alloc := &specs.MachineSetSpec_MachineAllocation{Name: machineClass, MachineCount: count, AllocationType: opts.allocType}

	if opts.legacyField {
		ms.TypedSpec().Value.MachineClass = alloc //nolint:staticcheck
	} else {
		ms.TypedSpec().Value.MachineAllocation = alloc
	}

	require.NoError(t, st.Create(t.Context(), ms))
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}

	return b
}

// seedMachine registers a machine of a MachineSet with its Kubernetes node name, as Omni does.
func seedMachine(t *testing.T, st state.State, machineID, setID, cluster, nodename string) {
	t.Helper()

	ms := omni.NewMachineSet(setID)

	msn := omni.NewMachineSetNode(machineID, ms)
	msn.Metadata().Labels().Set(omni.LabelCluster, cluster)

	require.NoError(t, st.Create(t.Context(), msn))

	identity := omni.NewClusterMachineIdentity(machineID)
	identity.TypedSpec().Value.Nodename = nodename

	require.NoError(t, st.Create(t.Context(), identity))
}

func getMachineCount(t *testing.T, st state.State, id string) uint32 {
	t.Helper()

	ms, err := st.Get(t.Context(), omni.NewMachineSet(id).Metadata())
	require.NoError(t, err)

	spec := ms.(*omni.MachineSet).TypedSpec().Value //nolint:forcetypeassert,errcheck
	if legacy := spec.MachineClass; legacy != nil { //nolint:staticcheck
		return legacy.MachineCount
	}

	return spec.MachineAllocation.MachineCount
}
