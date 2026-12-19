// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"fmt"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"go.uber.org/zap"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

// talosFormat tells which machine config format a cluster uses.
//
// Talos 1.14 moved the kubelet, node and DNS settings (and 1.15 the etcd ones) out of the v1alpha1
// document into their own documents, and rejects a machine config that uses both places. Omni
// generates configs in the format of the Talos version the cluster was created with, so a cluster
// created with 1.13 keeps the old format after an upgrade to 1.14.
type talosFormat struct {
	contract *config.VersionContract
	// assumed is set when the version the cluster was created with could not be read, and the
	// Talos version of the machine is used instead.
	assumed bool
}

func (f talosFormat) kubernetesDocuments() bool {
	return f.contract.MultidocKubernetesConfigSupported()
}

func (f talosFormat) resolverDocument() bool { return f.contract.HostDNSMultidocConfig() }

func (f talosFormat) etcdDocuments() bool { return f.contract.EtcdMultidocConfig() }

// ambiguous reports that the cluster may have been created with an older Talos version, whose
// config format rejects the documents this format uses.
func (f talosFormat) ambiguous() bool { return f.assumed && f.kubernetesDocuments() }

// WithClusterState sets the Omni state opened with an Operator key. The infra provider key cannot
// read clusters, so without it the config format is derived from the machine's Talos version.
func WithClusterState(st state.State) ProvisionerOption {
	return func(p *Provisioner) { p.clusterState = st }
}

// resolveTalosFormat finds the machine config format of the cluster the machine is created for.
func (p *Provisioner) resolveTalosFormat(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) (talosFormat, error) {
	machineContract, err := config.ParseContractFromVersion(pctx.GetTalosVersion())
	if err != nil {
		return talosFormat{}, fmt.Errorf("cannot choose the Talos config format: %w", err)
	}

	setID, ok := pctx.GetMachineRequestSetID()
	if !ok || p.clusterState == nil {
		return talosFormat{contract: machineContract, assumed: true}, nil
	}

	version, err := clusterInitialTalosVersion(ctx, p.clusterState, setID)

	switch {
	case err == nil && version != "":
		contract, parseErr := config.ParseContractFromVersion(version)
		if parseErr != nil {
			return talosFormat{}, fmt.Errorf("cannot choose the Talos config format: %w", parseErr)
		}

		return talosFormat{contract: contract}, nil
	case err == nil, state.IsNotFoundError(err), isPermissionDenied(err):
		logger.Debug("cannot read the Talos version the cluster was created with; using the machine's version",
			zap.String("machineRequestSet", setID), zap.Error(err))

		return talosFormat{contract: machineContract, assumed: true}, nil
	default:
		// The patches are created once per machine: retry rather than guess on a transient error.
		return talosFormat{}, fmt.Errorf("failed to read the Talos version the cluster of %q was created with: %w", setID, err)
	}
}

// clusterInitialTalosVersion returns the Talos version a MachineRequestSet's cluster was created
// with, or "" when the set belongs to no cluster.
func clusterInitialTalosVersion(ctx context.Context, st state.State, setID string) (string, error) {
	machineSetID := setID

	// Omni gives both resources the same ID; a label wins when there is one.
	if mrs, err := safe.StateGetByID[*omni.MachineRequestSet](ctx, st, setID); err == nil {
		if id, ok := mrs.Metadata().Labels().Get(omni.LabelMachineSet); ok && id != "" {
			machineSetID = id
		}
	} else if !state.IsNotFoundError(err) {
		return "", err
	}

	machineSet, err := safe.StateGetByID[*omni.MachineSet](ctx, st, machineSetID)
	if err != nil {
		return "", err
	}

	cluster, ok := machineSet.Metadata().Labels().Get(omni.LabelCluster)
	if !ok || cluster == "" {
		return "", nil
	}

	configVersion, err := safe.StateGetByID[*omni.ClusterConfigVersion](ctx, st, cluster)
	if err != nil {
		return "", err
	}

	return configVersion.TypedSpec().Value.Version, nil
}
