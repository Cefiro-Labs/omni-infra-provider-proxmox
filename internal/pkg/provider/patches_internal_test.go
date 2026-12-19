// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestParseAdvertisedSubnets(t *testing.T) {
	t.Parallel()

	got, err := parseAdvertisedSubnets([]string{" 192.168.10.7/24 ", "", "fd00::1/64"})
	require.NoError(t, err)
	assert.Equal(t, []string{"192.168.10.0/24", "fd00::/64"}, got)

	_, err = parseAdvertisedSubnets([]string{"192.168.10.0"})
	require.ErrorContains(t, err, "not a valid CIDR")

	got, err = parseAdvertisedSubnets(nil)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestAdvertisedSubnetsPatchIsRoleAware(t *testing.T) {
	t.Parallel()

	_, _, ok := advertisedSubnetsConfigPatch("req", contractFormat(t, "v1.13.0"), nil, true)
	assert.False(t, ok, "no subnets, no patch")

	name, worker, ok := advertisedSubnetsConfigPatch("req", contractFormat(t, "v1.13.0"), []string{"10.0.0.0/24"}, false)
	require.True(t, ok)
	assert.Equal(t, "900-proxmox-subnets-req", name)

	var parsed map[string]any
	require.NoError(t, yaml.Unmarshal(worker, &parsed))
	assert.NotContains(t, parsed, "cluster", "etcd settings on a worker fail Talos validation")
	assert.Contains(t, string(worker), "validSubnets")

	_, cp, ok := advertisedSubnetsConfigPatch("req", contractFormat(t, "v1.13.0"), []string{"10.0.0.0/24"}, true)
	require.True(t, ok)
	require.NoError(t, yaml.Unmarshal(cp, &parsed))
	assert.Contains(t, parsed, "cluster")
	assert.Contains(t, string(cp), "advertisedSubnets")
}

func TestIsControlPlaneRequestSet(t *testing.T) {
	t.Parallel()

	assert.True(t, isControlPlaneRequestSet("prod-control-planes"))
	assert.False(t, isControlPlaneRequestSet("prod-workers"))
	assert.False(t, isControlPlaneRequestSet(""))
}

func TestLonghornProfile(t *testing.T) {
	t.Parallel()

	d := Data{WorkloadProfile: workloadProfileLonghorn, AdditionalDisks: []AdditionalDisk{{DiskSize: 100}}}
	d.ApplyWorkloadProfile()
	require.NoError(t, d.Validate())

	disks := d.EffectiveDisks()
	require.Len(t, disks, 2)
	assert.Empty(t, disks[0].VolumeName, "the boot disk is never used for Longhorn")
	assert.Equal(t, LonghornVolumeName, disks[1].VolumeName)
	assert.True(t, disks[1].SSD, "longhorn inherits the storage-node disk tuning")
	assert.Contains(t, d.EffectiveExtensions(), "siderolabs/iscsi-tools")
	assert.Contains(t, d.EffectiveExtensions(), "siderolabs/util-linux-tools")

	// An explicitly named longhorn disk is kept, and no other disk is renamed.
	named := Data{WorkloadProfile: workloadProfileLonghorn, Disks: []Disk{{Size: 20}, {Size: 50, VolumeName: "data"}, {Size: 100, VolumeName: "longhorn"}}}
	disks = named.EffectiveDisks()
	assert.Equal(t, "data", disks[1].VolumeName)
	assert.Equal(t, "longhorn", disks[2].VolumeName)

	noData := Data{WorkloadProfile: workloadProfileLonghorn}
	noData.ApplyWorkloadProfile()
	require.ErrorContains(t, noData.Validate(), "needs a data disk")

	_, patch := longhornConfigPatch("req", contractFormat(t, "v1.13.0"))

	var parsed map[string]any
	require.NoError(t, yaml.Unmarshal(patch, &parsed))
	assert.Contains(t, string(patch), "iscsi_tcp")
	assert.Contains(t, string(patch), "/var/lib/longhorn")

	// Other profiles do not name volumes.
	plain := Data{WorkloadProfile: "storage-node", AdditionalDisks: []AdditionalDisk{{DiskSize: 100}}}
	assert.Empty(t, plain.EffectiveDisks()[1].VolumeName)
}
