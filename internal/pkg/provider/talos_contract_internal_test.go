// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

func contractFormat(t *testing.T, version string) talosFormat {
	t.Helper()

	contract, err := config.ParseContractFromVersion(version)
	require.NoError(t, err)

	return talosFormat{contract: contract}
}

type cloudMode struct{}

func (cloudMode) String() string        { return "cloud" }
func (cloudMode) RequiresInstall() bool { return false }
func (cloudMode) InContainer() bool     { return false }

// validatePatches generates the config of a cluster created with the given Talos version, as Omni
// does, applies the patches and validates the result the way Talos does.
func validatePatches(t *testing.T, clusterVersion string, machineType machine.Type, patches ...[]byte) (config.Provider, error) {
	t.Helper()

	contract, err := config.ParseContractFromVersion(clusterVersion)
	require.NoError(t, err)

	input, err := generate.NewInput("test", "https://10.0.0.1:6443", "1.34.0", generate.WithVersionContract(contract))
	require.NoError(t, err)

	cfg, err := input.Config(machineType)
	require.NoError(t, err)

	loaded := make([]configpatcher.Patch, 0, len(patches))

	for _, raw := range patches {
		// Omni refuses some fields and documents in patches.
		require.NoError(t, omni.ValidateConfigPatch(raw))

		patch, loadErr := configpatcher.LoadPatch(raw)
		require.NoError(t, loadErr)

		loaded = append(loaded, patch)
	}

	out, err := configpatcher.Apply(configpatcher.WithConfig(cfg), loaded)
	if err != nil {
		return nil, err
	}

	if cfg, err = out.Config(); err != nil {
		return nil, err
	}

	_, err = cfg.ValidateAsClient(cloudMode{})

	return cfg, err
}

func TestConfigPatchesAreValidForEveryTalosFormat(t *testing.T) {
	t.Parallel()

	// The subtests run in parallel and normalising changes the data, so each gets its own.
	newData := func() Data {
		return Data{
			WorkloadProfile:   workloadProfileLonghorn,
			DNSServers:        []string{"1.1.1.1", "fd00::53"},
			DNSSearchDomains:  []string{"lan"},
			AdvertisedSubnets: []string{"10.10.0.0/24"},
			AdditionalDisks:   []AdditionalDisk{{DiskSize: 100, Filesystem: "ext4"}},
		}
	}

	for _, version := range []string{"v1.10.0", "v1.11.0", "v1.12.0", "v1.13.5", "v1.14.1", "v1.15.0"} {
		for _, machineType := range []machine.Type{machine.TypeWorker, machine.TypeControlPlane} {
			t.Run(version+"/"+machineType.String(), func(t *testing.T) {
				t.Parallel()

				data := newData()
				format := contractFormat(t, version)

				_, dns, ok := globalDNSConfigPatch("req", format, data)
				require.True(t, ok)

				_, subnets, ok := advertisedSubnetsConfigPatch("req", format, data.AdvertisedSubnets, machineType == machine.TypeControlPlane)
				require.True(t, ok)

				_, longhorn := longhornConfigPatch("req", format)

				disks := data.EffectiveDisks()
				_, volume := diskVolumeConfigPatch("req", disks[1])

				cfg, err := validatePatches(t, version, machineType, dns, subnets, longhorn, volume)
				require.NoError(t, err)

				// The settings must reach Talos, not just be accepted.
				require.Len(t, cfg.NetworkResolverConfig().Resolvers(), 2)
				assert.Equal(t, []string{"10.10.0.0/24"}, cfg.K8sNodeConfig().NodeIP().ValidSubnets())
				require.Len(t, cfg.UserVolumeConfigs(), 1)
				assert.Equal(t, "ext4", cfg.UserVolumeConfigs()[0].Filesystem().Type().String())
			})
		}
	}
}

// The format of 5.2.0 and older is what made machines of new Talos 1.14 clusters fail.
func TestLegacyPatchesAreRejectedByTalos114(t *testing.T) {
	t.Parallel()

	legacy := contractFormat(t, "v1.13.0")

	_, dns, _ := globalDNSConfigPatch("req", legacy, Data{DNSServers: []string{"1.1.1.1"}})
	_, subnets, _ := advertisedSubnetsConfigPatch("req", legacy, []string{"10.10.0.0/24"}, false)
	_, longhorn := longhornConfigPatch("req", legacy)

	for _, patch := range [][]byte{dns, subnets, longhorn} {
		_, err := validatePatches(t, "v1.14.1", machine.TypeWorker, patch)
		require.ErrorContains(t, err, "already set in v1alpha1 config")
	}
}

func newClusterState(t *testing.T, initialVersion string) state.State {
	t.Helper()

	st := state.WrapCore(inmem.NewState())

	machineSet := omni.NewMachineSet("prod-control-planes")
	machineSet.Metadata().Labels().Set(omni.LabelCluster, "prod")
	require.NoError(t, st.Create(t.Context(), machineSet))

	if initialVersion != "" {
		version := omni.NewClusterConfigVersion("prod")
		version.TypedSpec().Value.Version = initialVersion
		require.NoError(t, st.Create(t.Context(), version))
	}

	return st
}

func talosContext(setID, talosVersion string) provision.Context[*resources.Machine] {
	req := infra.NewMachineRequest("req")
	req.TypedSpec().Value.TalosVersion = talosVersion

	if setID != "" {
		req.Metadata().Labels().Set(omni.LabelMachineRequestSet, setID)
	}

	return provision.NewContext(req, infra.NewMachineRequestStatus("req"), resources.NewMachine("default", "req"), provision.ConnectionParams{}, nil, nil)
}

type failingState struct {
	state.State
	err error
}

func (s failingState) Get(context.Context, resource.Pointer, ...state.GetOption) (resource.Resource, error) {
	return nil, s.err
}

func TestResolveTalosFormat(t *testing.T) {
	t.Parallel()

	const setID = "prod-control-planes"

	for name, tc := range map[string]struct {
		state     state.State
		setID     string
		contract  string
		wantErr   string
		talos     string
		assumed   bool
		ambiguous bool
	}{
		"upgraded cluster keeps its original format": {state: newClusterState(t, "v1.13.2"), setID: setID, talos: "v1.14.1", contract: "v1.13"},
		"new cluster":                {state: newClusterState(t, "v1.14.1"), setID: setID, talos: "v1.14.1", contract: "v1.14"},
		"version not recorded":       {state: newClusterState(t, ""), setID: setID, talos: "1.14.1", contract: "v1.14", assumed: true, ambiguous: true},
		"no operator key":            {setID: setID, talos: "v1.14.1", contract: "v1.14", assumed: true, ambiguous: true},
		"no operator key, old Talos": {setID: setID, talos: "v1.13.0", contract: "v1.13", assumed: true},
		"no request set":             {state: newClusterState(t, "v1.13.2"), talos: "v1.14.1", contract: "v1.14", assumed: true, ambiguous: true},
		"key without access": {
			state: failingState{err: status.Error(codes.PermissionDenied, "no")}, setID: setID, talos: "v1.14.1",
			contract: "v1.14", assumed: true, ambiguous: true,
		},
		"Omni unreachable is retried":          {state: failingState{err: errors.New("unavailable")}, setID: setID, talos: "v1.14.1", wantErr: "unavailable"},
		"unreadable Talos version is an error": {setID: setID, talos: "latest", wantErr: "cannot choose the Talos config format"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := NewProvisioner(nil, WithClusterState(tc.state))

			got, err := p.resolveTalosFormat(t.Context(), zap.NewNop(), talosContext(tc.setID, tc.talos))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.contract, got.contract.String())
			assert.Equal(t, tc.assumed, got.assumed)
			assert.Equal(t, tc.ambiguous, got.ambiguous())
		})
	}
}
