// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/luthermonson/go-proxmox"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v4"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/ha"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

func seedProvisionedMachine(
	t *testing.T,
	st state.State,
	setID, reqID, uuidStr string,
	vmid int32,
	appliedYAML, desiredYAML string,
	ready bool,
) (*infra.MachineRequest, *omni.MachineSetNode) {
	t.Helper()

	ctx := context.Background()

	req := infra.NewMachineRequest(reqID)
	req.Metadata().Labels().Set(omni.LabelInfraProviderID, "proxmox")
	req.Metadata().Labels().Set(omni.LabelMachineRequestSet, setID)
	req.TypedSpec().Value.ProviderData = desiredYAML
	require.NoError(t, st.Create(ctx, req))

	status := infra.NewMachineRequestStatus(reqID)
	status.TypedSpec().Value.Stage = specs.MachineRequestStatusSpec_PROVISIONED
	status.TypedSpec().Value.Id = uuidStr
	require.NoError(t, st.Create(ctx, status))

	machine := resources.NewMachine(resources.MachineExtension{}.ResourceDefinition().DefaultNamespace, reqID)
	machine.TypedSpec().Value.Vmid = vmid
	machine.TypedSpec().Value.Node = "pve1"
	machine.TypedSpec().Value.Uuid = uuidStr
	recordAppliedProviderData(machine, appliedYAML)
	require.NoError(t, st.Create(ctx, machine))

	cms := omni.NewClusterMachineStatus(uuidStr)
	cms.TypedSpec().Value.Ready = ready
	require.NoError(t, st.Create(ctx, cms))

	ms := omni.NewMachineSet(setID)
	msn := omni.NewMachineSetNode(uuidStr, ms)
	require.NoError(t, st.Create(ctx, msn))

	return req, msn
}

func TestRollingReplacementProvisionsNewThenDeprovisionsOld(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	const (
		setID       = "cluster-workers"
		oldProvider = "cores: 2\nmemory: 4096\n"
		newProvider = "cores: 4\nmemory: 8192\n"
	)

	ms := omni.NewMachineSet(setID)
	ms.TypedSpec().Value.MachineClass = &specs.MachineSetSpec_MachineAllocation{
		Name:         "proxmox-workers",
		MachineCount: 2,
	}
	require.NoError(t, st.Create(ctx, ms))

	req1, msn1 := seedProvisionedMachine(t, st, setID, "req-1", "uuid-1", 101, oldProvider, newProvider, true)
	req2, msn2 := seedProvisionedMachine(t, st, setID, "req-2", "uuid-2", 102, oldProvider, newProvider, true)

	cfg := MachineSetUpdaterConfig{
		Provisioner: NewProvisioner(nil),
		State:       st,
		ProviderID:  "proxmox",
		Strategy:    MachineSetUpdateStrategyReplace,
	}

	// Tick 1: should surge MachineSet from 2 -> 3 and record target-size=2 without tearing down old machines.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	msCur, err := safe.StateGetByID[*omni.MachineSet](ctx, st, setID)
	require.NoError(t, err)
	require.Equal(t, uint32(3), msCur.TypedSpec().Value.MachineClass.MachineCount)
	targetSize, ok := msCur.Metadata().Annotations().Get(rollingReplaceTargetSizeAnnotation)
	require.True(t, ok)
	require.Equal(t, "2", targetSize)

	gotMSN1, err := safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn1.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, resource.PhaseRunning, gotMSN1.Metadata().Phase())

	// Simulate Omni creating req-3 with the new ProviderData, still provisioning.
	req3 := infra.NewMachineRequest("req-3")
	req3.Metadata().Labels().Set(omni.LabelInfraProviderID, "proxmox")
	req3.Metadata().Labels().Set(omni.LabelMachineRequestSet, setID)
	req3.TypedSpec().Value.ProviderData = newProvider
	require.NoError(t, st.Create(ctx, req3))

	status3 := infra.NewMachineRequestStatus("req-3")
	status3.TypedSpec().Value.Stage = specs.MachineRequestStatusSpec_PROVISIONING
	require.NoError(t, st.Create(ctx, status3))

	// Tick 2: req-3 is still provisioning -> must wait and not tear down req-1.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	gotMSN1, err = safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn1.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, resource.PhaseRunning, gotMSN1.Metadata().Phase())

	// Mark req-3 as PROVISIONED + Ready with the new ProviderData applied.
	_, err = safe.StateUpdateWithConflicts(ctx, st, status3.Metadata(), func(s *infra.MachineRequestStatus) error {
		s.TypedSpec().Value.Stage = specs.MachineRequestStatusSpec_PROVISIONED
		s.TypedSpec().Value.Id = "uuid-3"

		return nil
	})
	require.NoError(t, err)

	machine3 := resources.NewMachine(resources.MachineExtension{}.ResourceDefinition().DefaultNamespace, "req-3")
	machine3.TypedSpec().Value.Vmid = 103
	machine3.TypedSpec().Value.Node = "pve1"
	machine3.TypedSpec().Value.Uuid = "uuid-3"
	recordAppliedProviderData(machine3, newProvider)
	require.NoError(t, st.Create(ctx, machine3))

	// Without a MachineSetNode the replacement has not joined the cluster yet: keep waiting.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	gotMSN1, err = safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn1.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, resource.PhaseRunning, gotMSN1.Metadata().Phase())

	require.NoError(t, st.Create(ctx, omni.NewMachineSetNode("uuid-3", ms)))

	cms3 := omni.NewClusterMachineStatus("uuid-3")
	cms3.TypedSpec().Value.Ready = true
	require.NoError(t, st.Create(ctx, cms3))

	// Tick 3: req-3 is ready -> should tear down req-1's MachineSetNode and restore MachineCount to 2.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	gotMSN1, err = safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn1.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, resource.PhaseTearingDown, gotMSN1.Metadata().Phase())

	msCur, err = safe.StateGetByID[*omni.MachineSet](ctx, st, setID)
	require.NoError(t, err)
	require.Equal(t, uint32(2), msCur.TypedSpec().Value.MachineClass.MachineCount)

	// The old request must not be torn down by the provider: Omni removes it when it scales
	// the MachineRequestSet down, otherwise it would create an extra replacement request.
	gotReq1, err := safe.StateGetByID[*infra.MachineRequest](ctx, st, "req-1")
	require.NoError(t, err)
	require.Equal(t, resource.PhaseRunning, gotReq1.Metadata().Phase())

	// While req-1 is still leaving the set, a new tick must not surge again.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	msCur, err = safe.StateGetByID[*omni.MachineSet](ctx, st, setID)
	require.NoError(t, err)
	require.Equal(t, uint32(2), msCur.TypedSpec().Value.MachineClass.MachineCount)

	// Simulate req-1 finishing deprovision and being deleted from Omni.
	require.NoError(t, st.Destroy(ctx, req1.Metadata()))
	require.NoError(t, st.Destroy(ctx, msn1.Metadata()))

	// Tick 4: req-2 is still outdated -> surge to 3 again.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	msCur, err = safe.StateGetByID[*omni.MachineSet](ctx, st, setID)
	require.NoError(t, err)
	require.Equal(t, uint32(3), msCur.TypedSpec().Value.MachineClass.MachineCount)

	// Simulate req-4 provisioned and ready with the new config.
	_, _ = seedProvisionedMachine(t, st, setID, "req-4", "uuid-4", 104, newProvider, newProvider, true)

	// Tick 5: req-4 is ready -> tears down req-2, restores count to 2, and removes target-size annotation.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	gotMSN2, err := safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn2.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, resource.PhaseTearingDown, gotMSN2.Metadata().Phase())
	require.NoError(t, st.Destroy(ctx, req2.Metadata()))

	msCur, err = safe.StateGetByID[*omni.MachineSet](ctx, st, setID)
	require.NoError(t, err)
	require.Equal(t, uint32(2), msCur.TypedSpec().Value.MachineClass.MachineCount)
	_, hasAnn := msCur.Metadata().Annotations().Get(rollingReplaceTargetSizeAnnotation)
	require.False(t, hasAnn)
}

func TestInPlaceStrategyRejectsCreationOnlyChangeByDefault(t *testing.T) {
	t.Parallel()

	require.Equal(t, uint32(1), runInPlaceCreationOnlyChange(t, ""),
		"in-place strategy must leave VMs untouched when a change requires reprovisioning")
	require.Equal(t, uint32(1), runInPlaceCreationOnlyChange(t, "rollout:\n  in_place_fallback: none\n"))
}

func TestInPlaceStrategyFallsBackToRollingReplacementWhenEnabled(t *testing.T) {
	t.Parallel()

	require.Equal(t, uint32(2), runInPlaceCreationOnlyChange(t, "rollout:\n  in_place_fallback: rolling\n"),
		"in-place strategy with in_place_fallback: rolling must surge a replacement")
}

// runInPlaceCreationOnlyChange changes a creation-only field (firmware) under the in-place
// strategy and returns the MachineSet count after one sync tick (2 means a replacement surged).
func runInPlaceCreationOnlyChange(t *testing.T, rollout string) uint32 {
	t.Helper()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	const (
		setID       = "cluster-workers"
		oldProvider = "bios: seabios\ncores: 2\n"
	)

	newProvider := "bios: ovmf\ncores: 2\n" + rollout

	ms := omni.NewMachineSet(setID)
	ms.TypedSpec().Value.MachineClass = &specs.MachineSetSpec_MachineAllocation{
		Name:         "proxmox-workers",
		MachineCount: 1,
	}
	require.NoError(t, st.Create(ctx, ms))

	seedProvisionedMachine(t, st, setID, "req-1", "uuid-1", 101, oldProvider, newProvider, true)

	cfg := MachineSetUpdaterConfig{
		Provisioner: NewProvisioner(nil),
		State:       st,
		ProviderID:  "proxmox",
		Strategy:    MachineSetUpdateStrategyLive,
	}

	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	msCur, err := safe.StateGetByID[*omni.MachineSet](ctx, st, setID)
	require.NoError(t, err)

	return msCur.TypedSpec().Value.MachineClass.MachineCount
}

func TestRolloutInPlaceFallbackValidation(t *testing.T) {
	t.Parallel()

	for _, v := range []string{"", "none", "rolling", "Rolling"} {
		require.NoError(t, (&RolloutConfig{Strategy: "in-place", InPlaceFallback: v}).Validate(), v)
	}

	require.Error(t, (&RolloutConfig{Strategy: "in-place", InPlaceFallback: "recreate"}).Validate())
}

func TestParseMachineSetUpdateStrategy(t *testing.T) {
	t.Parallel()

	s, err := ParseMachineSetUpdateStrategy("")
	require.NoError(t, err)
	require.Equal(t, MachineSetUpdateStrategyRolling, s)

	s, err = ParseMachineSetUpdateStrategy("replace")
	require.NoError(t, err)
	require.Equal(t, MachineSetUpdateStrategyRolling, s)

	s, err = ParseMachineSetUpdateStrategy("recreate")
	require.NoError(t, err)
	require.Equal(t, MachineSetUpdateStrategyRecreate, s)

	s, err = ParseMachineSetUpdateStrategy("live")
	require.NoError(t, err)
	require.Equal(t, MachineSetUpdateStrategyInPlace, s)

	s, err = ParseMachineSetUpdateStrategy("on-delete")
	require.NoError(t, err)
	require.Equal(t, MachineSetUpdateStrategyOnDelete, s)

	_, err = ParseMachineSetUpdateStrategy("invalid")
	require.Error(t, err)
}

func TestSchedulerCrossSetReservationsForBinpackAndFewerVMs(t *testing.T) {
	t.Parallel()

	s := newSchedulerWithClock(func() time.Time { return time.Unix(1000, 0) }, time.Hour)

	const gib = 1024 * 1024 * 1024

	// Binpack: two different sets requesting 6 GiB each on nodes with 10 GiB free.
	nodes1 := []nodeStatus{
		{Name: "pve1", FreeMem: 10 * gib},
		{Name: "pve2", FreeMem: 10 * gib},
	}
	picked1 := s.pick(nodes1, "set-a", "req-a1", 6*gib, strategyBinpack, nil)
	require.Equal(t, "pve1", picked1.Name)

	nodes2 := []nodeStatus{
		{Name: "pve1", FreeMem: 10 * gib},
		{Name: "pve2", FreeMem: 10 * gib},
	}
	picked2 := s.pick(nodes2, "set-b", "req-b1", 6*gib, strategyBinpack, nil)
	require.Equal(t, "pve2", picked2.Name, "binpack must account for in-flight memory reservations from other sets")

	// Fewer-VMs: two different sets on equal nodes should distribute across nodes.
	s2 := newSchedulerWithClock(func() time.Time { return time.Unix(1000, 0) }, time.Hour)
	f1 := s2.pick([]nodeStatus{{Name: "pve1", TotalVMs: 1, MemoryFree: 0.5}, {Name: "pve2", TotalVMs: 1, MemoryFree: 0.5}}, "set-a", "req-1", 4*gib, strategyFewerVMs, nil)
	f2 := s2.pick([]nodeStatus{{Name: "pve1", TotalVMs: 1, MemoryFree: 0.5}, {Name: "pve2", TotalVMs: 1, MemoryFree: 0.5}}, "set-b", "req-2", 4*gib, strategyFewerVMs, nil)
	require.NotEqual(t, f1.Name, f2.Name, "fewer-vms must account for in-flight VM reservations from other sets")
}

func TestParseDiskSizeBytesHandlesSubGiBAndFractionalSizes(t *testing.T) {
	t.Parallel()

	bytes, ok := parseDiskSizeBytes("local-lvm:vm-100-disk-0,size=512M")
	require.True(t, ok)
	require.Equal(t, uint64(512*1024*1024), bytes)

	bytes, ok = parseDiskSizeBytes("local-lvm:vm-100-disk-0,size=10.5G")
	require.True(t, ok)
	require.Equal(t, uint64(10.5*1024*1024*1024), bytes)

	bytes, ok = parseDiskSizeBytes("local-lvm:vm-100-disk-0,size=1.5T")
	require.True(t, ok)
	require.Equal(t, uint64(1.5*1024*1024*1024*1024), bytes)

	bytes, ok = parseDiskSizeBytes("local-lvm:vm-100-disk-0,size=102400K")
	require.True(t, ok)
	require.Equal(t, uint64(102400*1024), bytes)

	_, ok = parseDiskSizeBytes("local-lvm:vm-100-disk-0,ssd=1")
	require.False(t, ok)
}

func TestBuildRemovedConfigKeysDeletesClearedOptionalFields(t *testing.T) {
	t.Parallel()

	units := 200
	cfg := &proxmox.VirtualMachineConfig{
		Rng0:     "source=/dev/urandom",
		CPUUnits: &units,
		VGA:      "serial0",
	}

	prev := &Data{
		StartupOrder:  "order=1",
		WatchdogModel: "i6300esb",
	}

	f := false
	desired := Data{
		RNG: &f,
	}

	got := buildRemovedConfigKeys(cfg, desired, prev, 1, 0, 0, deviceSlotCounts{"net": 1})
	require.Equal(t, "cpuunits,rng0,startup,vga,watchdog", got)
}

func TestValidateLiveUpdateAllowsExplicitDefaultsAndReorderedExtensions(t *testing.T) {
	t.Parallel()

	previous := "cores: 2\ntalos_extensions:\n  - ext-a\n  - ext-b\n"

	tBool := true
	desired := Data{
		Cores:           4,
		SCSIHW:          "virtio-scsi-single",
		Balloon:         &tBool,
		TalosExtensions: []string{"ext-b", "ext-a"},
	}
	desired.ApplyWorkloadProfile()

	_, err := validateLiveUpdate(previous, desired)
	require.NoError(t, err)
}

func TestDataNormalizeEffectiveNICsAndStorageNodeAdditionalDisks(t *testing.T) {
	t.Parallel()

	raw := `
workload_profile: storage-node
network:
  nics:
    - bridge: vmbr1
additional_disks:
  - disk_size: 50
`
	var d Data
	require.NoError(t, yaml.Unmarshal([]byte(raw), &d))

	// EffectiveNICs works even without prior Normalize() call.
	nics := d.EffectiveNICs()
	require.Len(t, nics, 1)
	require.Equal(t, "vmbr1", nics[0].Bridge)

	// storage-node defaults apply to additional_disks too.
	disks := d.EffectiveDisks()
	require.Len(t, disks, 2)
	require.True(t, disks[1].SSD)
	require.True(t, disks[1].Discard)
	require.True(t, disks[1].IOThread)
	require.Equal(t, "none", disks[1].Cache)
	require.Equal(t, "io_uring", disks[1].AIO)
}

func TestValidationNewChecks(t *testing.T) {
	t.Parallel()

	neg := -1

	cases := []struct {
		name string
		data Data
		want string
	}{
		{
			name: "negative replication rate limit",
			data: Data{Replication: &ReplicationConfig{Enabled: true, RateLimit: -5}},
			want: "replication.rate_limit",
		},
		{
			name: "replication target equals target node",
			data: Data{Node: "pve1", Replication: &ReplicationConfig{Enabled: true, TargetNode: "pve1"}},
			want: "replication.target_node",
		},
		{
			name: "negative ha max_restart",
			data: Data{HA: &ha.Config{MaxRestart: &neg}},
			want: "ha.max_restart",
		},
		{
			name: "invalid firewall policy",
			data: Data{FirewallOptions: &VMFirewallOptions{PolicyIn: "ALLOW"}},
			want: "firewall_options.policy_in",
		},
		{
			name: "negative bond MTU",
			data: Data{
				NICs:  []NIC{{Bridge: "vmbr0"}, {Bridge: "vmbr1"}},
				Bonds: []NetBond{{Name: "bond0", Interfaces: []string{"eth0", "eth1"}, MTU: -1}},
			},
			want: "MTU must be nonnegative",
		},
		{
			name: "duplicate trimmed bond names",
			data: Data{
				NICs: []NIC{{Bridge: "vmbr0"}, {Bridge: "vmbr1"}},
				Bonds: []NetBond{
					{Name: "bond0", Interfaces: []string{"eth0"}},
					{Name: " bond0 ", Interfaces: []string{"eth1"}},
				},
			},
			want: "duplicate bond name",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.data.ApplyWorkloadProfile()
			require.ErrorContains(t, tc.data.Validate(), tc.want)
		})
	}

	// Two unnamed bonds should be valid (assigned bond0, bond1).
	validUnnamed := Data{
		NICs: []NIC{{Bridge: "vmbr0"}, {Bridge: "vmbr1"}},
		Bonds: []NetBond{
			{Interfaces: []string{"eth0"}},
			{Interfaces: []string{"eth1"}},
		},
	}
	validUnnamed.ApplyWorkloadProfile()
	require.NoError(t, validUnnamed.Validate())
}

func TestRestoreIPAllocationsIgnoresCorruptedUnrelatedMachine(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	broken := resources.NewMachine(resources.MachineExtension{}.ResourceDefinition().DefaultNamespace, "broken-machine")
	broken.TypedSpec().Value.Vmid = 101
	broken.Metadata().Annotations().Set(ipAllocationsAnnotation, "null")
	require.NoError(t, st.Create(ctx, broken))

	healthy := resources.NewMachine(resources.MachineExtension{}.ResourceDefinition().DefaultNamespace, "healthy-machine")
	healthy.TypedSpec().Value.Vmid = 102
	raw, err := json.Marshal(map[string]ipAllocation{
		"nic0": {Pool: "10.0.0.10-10.0.0.20/24", Address: "10.0.0.10/24"},
	})
	require.NoError(t, err)
	healthy.Metadata().Annotations().Set(ipAllocationsAnnotation, string(raw))
	require.NoError(t, st.Create(ctx, healthy))

	prov := NewProvisioner(nil, WithMachineState(st))
	require.NoError(t, prov.restoreIPAllocations(ctx, zap.NewNop(), "new-machine"))

	addr, err := prov.ipAllocator.Allocate("10.0.0.10-10.0.0.20/24", "new-machine/nic0")
	require.NoError(t, err)
	require.NotEqual(t, "10.0.0.10/24", addr)
}

func TestPickReplicationTargetNodeSkipsOfflineGroupNodes(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nodes" {
			respond(t, w, []map[string]any{
				{"node": "pve1", "status": "online"},
				{"node": "pve2", "status": "offline"},
				{"node": "pve3", "status": "online"},
			})

			return
		}

		http.NotFound(w, r)
	}))
	defer server.Close()

	prov := NewProvisioner(
		proxmox.NewClient(server.URL),
		WithCustomNodeGroups(map[string][]string{"rack-a": {"pve1", "pve2", "pve3"}}),
	)

	target := prov.pickReplicationTargetNode(context.Background(), "pve1", Data{NodeGroup: "rack-a"})
	require.Equal(t, "pve3", target)
}

func TestApplyClonedVMConfigAppliesSystemOptions(t *testing.T) {
	t.Parallel()

	var capturedBody map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/nodes/pve1/qemu/200/config":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&capturedBody))
			respond(t, w, "UPID:pve1:00000001:00000001:00000001:qmconfig:200:root@pam:")
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tasks/") && strings.HasSuffix(r.URL.Path, "/status"):
			respond(t, w, map[string]any{"status": "stopped", "exitstatus": "OK"})
		case r.Method == http.MethodGet && r.URL.Path == "/nodes/pve1/status":
			respond(t, w, map[string]any{"node": "pve1"})
		case r.Method == http.MethodGet && r.URL.Path == "/nodes/pve1/storage":
			respond(t, w, []map[string]any{
				{"storage": "local-lvm", "content": "images", "enabled": 1, "active": 1},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	origInterval := taskPollInterval
	taskPollInterval = time.Millisecond

	defer func() { taskPollInterval = origInterval }()

	px := proxmox.NewClient(server.URL)
	vm := new(proxmox.VirtualMachine)
	vm.New(px, "pve1", 200)
	vm.VirtualMachineConfig = &proxmox.VirtualMachineConfig{
		SCSIs: map[string]string{"scsi0": "local-lvm:vm-200-disk-0,size=20G"},
	}

	prov := NewProvisioner(px)
	machine := resources.NewMachine(resource.Namespace("default"), "clone-req")
	machine.TypedSpec().Value.Uuid = "uuid-clone"

	data := Data{
		SerialConsole: true,
		VGA:           "serial0",
		MachineType:   "q35",
		SCSIHW:        "virtio-scsi-single",
		Hugepages:     "2MB",
	}
	data.ApplyWorkloadProfile()

	req := infra.NewMachineRequest("clone-req")
	pctx := provision.NewContext(req, infra.NewMachineRequestStatus("clone-req"), machine, provision.ConnectionParams{}, nil, nil)
	require.NoError(t, prov.applyClonedVMConfigAndResize(context.Background(), zap.NewNop(), pctx, vm, data))

	require.Equal(t, "socket", capturedBody["serial0"])
	require.Equal(t, "serial0", capturedBody["vga"])
	require.Equal(t, "q35", capturedBody["machine"])
	require.Equal(t, "virtio-scsi-single", capturedBody["scsihw"])
	require.Equal(t, "2", capturedBody["hugepages"])
}

func TestSingleNodeMachineSetRollingReplaceWhenMachineClassChangesWithoutMutatingOldRequest(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	const (
		msID        = "prod-workers"
		mrsID       = "mrs-prod-workers"
		className   = "proxmox-small"
		oldProvider = "cores: 2\nmemory: 4096\n"
		newProvider = "cores: 4\nmemory: 8192\n"
	)

	// MachineClass was updated to newProvider, while the existing MachineRequest
	// still carries oldProvider (real Omni behavior on already-provisioned requests).
	mc := omni.NewMachineClass(className)
	mc.TypedSpec().Value.AutoProvision = &specs.MachineClassSpec_Provision{
		ProviderId:   "proxmox",
		ProviderData: newProvider,
	}
	require.NoError(t, st.Create(ctx, mc))

	ms := omni.NewMachineSet(msID)
	ms.TypedSpec().Value.MachineClass = &specs.MachineSetSpec_MachineAllocation{
		Name:         className,
		MachineCount: 1,
	}
	require.NoError(t, st.Create(ctx, ms))

	mrs := omni.NewMachineRequestSet(mrsID)
	mrs.Metadata().Labels().Set(omni.LabelMachineSet, msID)
	mrs.TypedSpec().Value.MachineCount = 1
	mrs.TypedSpec().Value.ProviderData = newProvider
	require.NoError(t, st.Create(ctx, mrs))

	// Existing single node still has oldProvider on both Machine and MachineRequest.
	req1, msn1 := seedProvisionedMachine(t, st, mrsID, "req-1", "uuid-1", 101, oldProvider, oldProvider, true)
	_, err := safe.StateUpdateWithConflicts(ctx, st, req1.Metadata(), func(r *infra.MachineRequest) error {
		r.Metadata().Labels().Set(omni.LabelMachineSet, msID)
		r.Metadata().Labels().Set(omni.LabelMachineClassName, className)

		return nil
	})
	require.NoError(t, err)

	cfg := MachineSetUpdaterConfig{
		Provisioner: NewProvisioner(nil),
		State:       st,
		ProviderID:  "proxmox",
		Strategy:    MachineSetUpdateStrategyReplace,
	}

	// Tick 1: detects MachineClass update and surges 1-node MachineSet to 2.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	msCur, err := safe.StateGetByID[*omni.MachineSet](ctx, st, msID)
	require.NoError(t, err)
	require.Equal(t, uint32(2), msCur.TypedSpec().Value.MachineClass.MachineCount)

	// Simulate Omni provisioning the extra node (req-2) with newProvider.
	req2, _ := seedProvisionedMachine(t, st, mrsID, "req-2", "uuid-2", 102, newProvider, newProvider, true)
	_, err = safe.StateUpdateWithConflicts(ctx, st, req2.Metadata(), func(r *infra.MachineRequest) error {
		r.Metadata().Labels().Set(omni.LabelMachineSet, msID)
		r.Metadata().Labels().Set(omni.LabelMachineClassName, className)

		return nil
	})
	require.NoError(t, err)

	// Tick 2: extra node is ready -> tears down old node and restores MachineCount to 1.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	gotMSN1, err := safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn1.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, resource.PhaseTearingDown, gotMSN1.Metadata().Phase())

	msCur, err = safe.StateGetByID[*omni.MachineSet](ctx, st, msID)
	require.NoError(t, err)
	require.Equal(t, uint32(1), msCur.TypedSpec().Value.MachineClass.MachineCount)
	_, hasAnn := msCur.Metadata().Annotations().Get(rollingReplaceTargetSizeAnnotation)
	require.False(t, hasAnn)
}

type deniedClusterMachineState struct {
	state.State
}

func (s deniedClusterMachineState) Get(ctx context.Context, ptr resource.Pointer, opts ...state.GetOption) (resource.Resource, error) {
	if ptr.Type() == omni.ClusterMachineStatusType {
		return nil, context.DeadlineExceeded
	}

	return s.State.Get(ctx, ptr, opts...)
}

func TestIsClusterMachineReadyRequiresAReadyClusterMachine(t *testing.T) {
	t.Parallel()

	// A read error must not let a rollout delete the old machine early.
	st := deniedClusterMachineState{State: state.WrapCore(inmem.NewState())}
	require.False(t, isClusterMachineReady(context.Background(), st, zap.NewNop(), "uuid-1"))

	// A replacement that has not joined its cluster yet is not ready.
	empty := state.WrapCore(inmem.NewState())
	require.False(t, isClusterMachineReady(context.Background(), empty, zap.NewNop(), "uuid-1"))
}

func TestRolloutRecreateStrategyTearsDownOldNodesFirst(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	const (
		setID       = "gpu-workers"
		oldProvider = "cores: 4\n"
		newProvider = "cores: 8\n"
	)

	ms := omni.NewMachineSet(setID)
	ms.Metadata().Annotations().Set(rolloutStrategyAnnotation, "recreate")
	ms.TypedSpec().Value.MachineClass = &specs.MachineSetSpec_MachineAllocation{
		Name:         "proxmox-gpu",
		MachineCount: 2,
	}
	require.NoError(t, st.Create(ctx, ms))

	_, msn1 := seedProvisionedMachine(t, st, setID, "req-1", "uuid-1", 101, oldProvider, newProvider, true)
	_, msn2 := seedProvisionedMachine(t, st, setID, "req-2", "uuid-2", 102, oldProvider, newProvider, true)

	cfg := MachineSetUpdaterConfig{
		Provisioner: NewProvisioner(nil),
		State:       st,
		ProviderID:  "proxmox",
		Strategy:    MachineSetUpdateStrategyRolling,
	}

	// Recreate with default max_unavailable=0 tears down ALL outdated machine requests without surging
	// MachineCount, so that Omni creates replacement requests from the updated MachineRequestSet.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	msCur, err := safe.StateGetByID[*omni.MachineSet](ctx, st, setID)
	require.NoError(t, err)
	require.Equal(t, uint32(2), msCur.TypedSpec().Value.MachineClass.MachineCount)

	for _, reqID := range []string{"req-1", "req-2"} {
		gotReq, getErr := safe.StateGetByID[*infra.MachineRequest](ctx, st, reqID)
		require.NoError(t, getErr)
		require.Equal(t, resource.PhaseTearingDown, gotReq.Metadata().Phase())
	}

	// The MachineSetNodes are left to Omni: tearing them down would only make the old,
	// still available machines rejoin the set.
	for _, msn := range []*omni.MachineSetNode{msn1, msn2} {
		got, getErr := safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn.Metadata().ID())
		require.NoError(t, getErr)
		require.Equal(t, resource.PhaseRunning, got.Metadata().Phase())
	}
}

func TestRolloutRollingWithMaxSurge2AndMachineSetAnnotations(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	const (
		setID       = "app-workers"
		oldProvider = "cores: 2\n"
		newProvider = "cores: 4\nrollout:\n  strategy: rolling\n  max_surge: 1\n"
	)

	ms := omni.NewMachineSet(setID)
	// MachineSet annotation overrides MachineClass max_surge: 1 -> 2.
	ms.Metadata().Annotations().Set(rolloutMaxSurgeAnnotation, "2")
	ms.TypedSpec().Value.MachineClass = &specs.MachineSetSpec_MachineAllocation{
		Name:         "proxmox-app",
		MachineCount: 3,
	}
	require.NoError(t, st.Create(ctx, ms))

	_, msn1 := seedProvisionedMachine(t, st, setID, "req-1", "uuid-1", 101, oldProvider, newProvider, true)
	_, msn2 := seedProvisionedMachine(t, st, setID, "req-2", "uuid-2", 102, oldProvider, newProvider, true)
	_, msn3 := seedProvisionedMachine(t, st, setID, "req-3", "uuid-3", 103, oldProvider, newProvider, true)

	cfg := MachineSetUpdaterConfig{
		Provisioner: NewProvisioner(nil),
		State:       st,
		ProviderID:  "proxmox",
		Strategy:    MachineSetUpdateStrategyRolling,
	}

	// Tick 1: surges 3 -> 5 (max_surge=2).
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	msCur, err := safe.StateGetByID[*omni.MachineSet](ctx, st, setID)
	require.NoError(t, err)
	require.Equal(t, uint32(5), msCur.TypedSpec().Value.MachineClass.MachineCount)

	// Simulate 2 replacement machines provisioned & ready.
	seedProvisionedMachine(t, st, setID, "req-4", "uuid-4", 104, newProvider, newProvider, true)
	seedProvisionedMachine(t, st, setID, "req-5", "uuid-5", 105, newProvider, newProvider, true)

	// Tick 2: tears down 2 old nodes (req-1, req-2), keeps req-3 running, restores count to 3.
	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	got1, err := safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn1.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, resource.PhaseTearingDown, got1.Metadata().Phase())

	got2, err := safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn2.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, resource.PhaseTearingDown, got2.Metadata().Phase())

	got3, err := safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn3.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, resource.PhaseRunning, got3.Metadata().Phase())

	msCur, err = safe.StateGetByID[*omni.MachineSet](ctx, st, setID)
	require.NoError(t, err)
	require.Equal(t, uint32(3), msCur.TypedSpec().Value.MachineClass.MachineCount)
}

func TestRolloutRollingZeroSurgeAndOnDelete(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	// 1. max_surge=0, max_unavailable=1 tears down 1 node at a time without surging.
	ms := omni.NewMachineSet("zero-surge")
	ms.Metadata().Annotations().Set(rolloutStrategyAnnotation, "rolling")
	ms.Metadata().Annotations().Set(rolloutMaxSurgeAnnotation, "0")
	ms.Metadata().Annotations().Set(rolloutMaxUnavailableAnnotation, "1")
	ms.TypedSpec().Value.MachineClass = &specs.MachineSetSpec_MachineAllocation{Name: "cls", MachineCount: 2}
	require.NoError(t, st.Create(ctx, ms))

	_, msn1 := seedProvisionedMachine(t, st, "zero-surge", "zs-1", "uuid-zs-1", 201, "cores: 2\n", "cores: 4\n", true)
	_, msn2 := seedProvisionedMachine(t, st, "zero-surge", "zs-2", "uuid-zs-2", 202, "cores: 2\n", "cores: 4\n", true)

	// 2. on-delete leaves existing outdated machines untouched.
	msOD := omni.NewMachineSet("on-delete-set")
	msOD.Metadata().Annotations().Set(rolloutStrategyAnnotation, "on-delete")
	msOD.TypedSpec().Value.MachineClass = &specs.MachineSetSpec_MachineAllocation{Name: "cls-od", MachineCount: 1}
	require.NoError(t, st.Create(ctx, msOD))

	_, msnOD := seedProvisionedMachine(t, st, "on-delete-set", "od-1", "uuid-od-1", 203, "cores: 2\n", "cores: 4\n", true)

	cfg := MachineSetUpdaterConfig{
		Provisioner: NewProvisioner(nil),
		State:       st,
		ProviderID:  "proxmox",
		Strategy:    MachineSetUpdateStrategyRolling,
	}

	require.NoError(t, syncProvisionedMachines(ctx, cfg, zap.NewNop()))

	got1, err := safe.StateGetByID[*infra.MachineRequest](ctx, st, "zs-1")
	require.NoError(t, err)
	require.Equal(t, resource.PhaseTearingDown, got1.Metadata().Phase())

	got2, err := safe.StateGetByID[*infra.MachineRequest](ctx, st, "zs-2")
	require.NoError(t, err)
	require.Equal(t, resource.PhaseRunning, got2.Metadata().Phase())

	for _, msn := range []*omni.MachineSetNode{msn1, msn2} {
		gotMSN, getErr := safe.StateGetByID[*omni.MachineSetNode](ctx, st, msn.Metadata().ID())
		require.NoError(t, getErr)
		require.Equal(t, resource.PhaseRunning, gotMSN.Metadata().Phase())
	}

	gotOD, err := safe.StateGetByID[*omni.MachineSetNode](ctx, st, msnOD.Metadata().ID())
	require.NoError(t, err)
	require.Equal(t, resource.PhaseRunning, gotOD.Metadata().Phase())
}

func TestRolloutNativeMaxParallelismHashExclusionAndValidation(t *testing.T) {
	t.Parallel()

	// Editing rollout settings alone must not change the ProviderData hash.
	require.Equal(t,
		hashProviderData("cores: 2\nmemory: 4096\n"),
		hashProviderData("cores: 2\nmemory: 4096\nrollout:\n  strategy: recreate\n  max_surge: 0\n"),
	)

	// Native Omni MachineSet Rolling MaxParallelism sets default max_surge.
	ms := omni.NewMachineSet("native-set")
	ms.TypedSpec().Value.UpdateStrategy = specs.MachineSetSpec_Rolling
	ms.TypedSpec().Value.UpdateStrategyConfig = &specs.MachineSetSpec_UpdateStrategyConfig{
		Rolling: &specs.MachineSetSpec_RollingUpdateStrategyConfig{MaxParallelism: 3},
	}

	policy := resolveRolloutPolicy(&setReplacementTarget{machineSet: ms}, "", MachineSetUpdateStrategyRolling, zap.NewNop())
	require.Equal(t, 3, policy.maxSurge)

	// Validation rejects invalid rollout configs.
	zero := 0
	neg := -1

	require.ErrorContains(t, (&RolloutConfig{Strategy: "bogus"}).Validate(), "rollout.strategy")
	require.ErrorContains(t, (&RolloutConfig{MaxSurge: &neg}).Validate(), "max_surge")
	require.ErrorContains(t, (&RolloutConfig{MaxUnavailable: &neg}).Validate(), "max_unavailable")
	require.ErrorContains(t, (&RolloutConfig{Strategy: "rolling", MaxSurge: &zero, MaxUnavailable: &zero}).Validate(), "cannot both be 0")
	require.NoError(t, (&RolloutConfig{Strategy: "recreate", MaxSurge: &zero, MaxUnavailable: &zero}).Validate())
}
