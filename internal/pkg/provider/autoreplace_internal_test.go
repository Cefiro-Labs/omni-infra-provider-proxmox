// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider //nolint:testpackage // Exercises the recovery loop against a fake Proxmox API.

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/luthermonson/go-proxmox"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/observability"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/meta"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

const autoReplaceUUID = "6f1d3c1e-7b4a-4a83-9f63-3c8f1d6b2a11"

type fakeRecoveryAPI struct {
	vmStatus   atomic.Value // "running", "stopped" or "" (missing)
	nodeOnline atomic.Bool
	starts     atomic.Int32
}

func (f *fakeRecoveryAPI) status() string {
	if s, ok := f.vmStatus.Load().(string); ok {
		return s
	}

	return ""
}

func (f *fakeRecoveryAPI) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /nodes", func(w http.ResponseWriter, _ *http.Request) {
		status := "offline"
		if f.nodeOnline.Load() {
			status = "online"
		}

		respond(t, w, []map[string]any{{"node": "pve", "status": status}})
	})
	mux.HandleFunc("GET /cluster/resources", func(w http.ResponseWriter, _ *http.Request) {
		status := f.status()
		if status == "" {
			respond(t, w, []map[string]any{})

			return
		}

		respond(t, w, []map[string]any{{"type": "qemu", "vmid": 100, "node": "pve", "name": "worker", "status": status}})
	})
	mux.HandleFunc("GET /nodes/pve/status", func(w http.ResponseWriter, _ *http.Request) { respond(t, w, map[string]any{}) })
	mux.HandleFunc("GET /nodes/pve/qemu/100/status/current", func(w http.ResponseWriter, _ *http.Request) {
		status := f.status()
		respond(t, w, map[string]any{"vmid": 100, "status": status})
	})
	mux.HandleFunc("GET /nodes/pve/qemu/100/config", func(w http.ResponseWriter, _ *http.Request) {
		respond(t, w, map[string]any{"smbios1": "uuid=" + autoReplaceUUID})
	})
	mux.HandleFunc("POST /nodes/pve/qemu/100/status/start", func(w http.ResponseWriter, _ *http.Request) {
		f.starts.Add(1)
		respond(t, w, "UPID:pve:00000001:00000001:00000001:qmstart:100:omni@pve!provider:")
	})
	mux.HandleFunc("GET /nodes/pve/tasks/", func(w http.ResponseWriter, _ *http.Request) {
		respond(t, w, map[string]any{"node": "pve", "status": "stopped", "exitstatus": "OK"})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})

	return mux
}

type recoveryFixture struct {
	r   *autoReplacer
	api *fakeRecoveryAPI
	st  state.State
	now *time.Time
	m   *observability.Metrics
}

func newRecoveryFixture(t *testing.T, maxRecoveries int, haRegistered bool) *recoveryFixture {
	t.Helper()

	previous := taskPollInterval
	taskPollInterval = time.Millisecond

	t.Cleanup(func() { taskPollInterval = previous })

	api := &fakeRecoveryAPI{}
	api.vmStatus.Store("running")
	api.nodeOnline.Store(true)

	srv := httptest.NewServer(api.handler(t))
	t.Cleanup(srv.Close)

	st := state.WrapCore(inmem.NewState())
	ctx := t.Context()

	req := infra.NewMachineRequest("worker")
	req.Metadata().Labels().Set(omni.LabelInfraProviderID, meta.ProviderID)
	req.Metadata().Labels().Set(omni.LabelMachineRequestSet, "talos-workers")
	require.NoError(t, st.Create(ctx, req))

	status := infra.NewMachineRequestStatus("worker")
	status.TypedSpec().Value.Stage = specs.MachineRequestStatusSpec_PROVISIONED
	status.TypedSpec().Value.Id = autoReplaceUUID
	require.NoError(t, st.Create(ctx, status))

	machine := resources.NewMachine((resources.MachineExtension{}).ResourceDefinition().DefaultNamespace, "worker")
	machine.TypedSpec().Value.Vmid = 100
	machine.TypedSpec().Value.Node = "pve"
	machine.TypedSpec().Value.Uuid = autoReplaceUUID
	machine.TypedSpec().Value.HaRegistered = haRegistered
	require.NoError(t, st.Create(ctx, machine))

	require.NoError(t, st.Create(ctx, omni.NewMachineSetNode(autoReplaceUUID, omni.NewMachineSet("talos-workers"))))

	m := observability.NewMetrics()
	p := NewProvisioner(proxmox.NewClient(srv.URL), WithMachineState(st), WithMetrics(m))
	r := p.newAutoReplacer(AutoReplaceStates{Provider: st, Cluster: st}, zaptest.NewLogger(t), AutoReplaceConfig{Interval: time.Minute, MaxRecoveries: maxRecoveries})

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }

	return &recoveryFixture{r: r, api: api, st: st, now: &now, m: m}
}

func (f *recoveryFixture) tick(t *testing.T) {
	t.Helper()

	*f.now = f.now.Add(time.Minute)
	require.NoError(t, f.r.runOnce(t.Context()))
}

func (f *recoveryFixture) machineSetNodePhase(t *testing.T) resource.Phase {
	t.Helper()

	msn, err := f.st.Get(t.Context(), omni.NewMachineSetNode(autoReplaceUUID, omni.NewMachineSet("talos-workers")).Metadata())
	require.NoError(t, err)

	return msn.Metadata().Phase()
}

func TestAutoReplaceRestartsThenReplacesStoppedVM(t *testing.T) {
	f := newRecoveryFixture(t, 2, false)

	f.tick(t)
	assert.Zero(t, f.api.starts.Load(), "a running VM is left alone")

	f.api.vmStatus.Store("stopped")

	f.tick(t)
	assert.Zero(t, f.api.starts.Load(), "the first stopped observation only arms the recovery")

	f.tick(t)
	assert.EqualValues(t, 1, f.api.starts.Load())

	f.tick(t)
	f.tick(t)
	assert.EqualValues(t, 2, f.api.starts.Load())
	assert.Equal(t, resource.PhaseRunning, f.machineSetNodePhase(t))

	f.tick(t)
	f.tick(t)
	assert.EqualValues(t, 2, f.api.starts.Load(), "after MaxRecoveries starts the machine is replaced instead")
	assert.Equal(t, resource.PhaseTearingDown, f.machineSetNodePhase(t))
	assert.InDelta(t, 1, testutil.ToFloat64(f.m.AutoReplacements.WithLabelValues("stopped")), 0)
}

func TestAutoReplaceForgetsFailuresAfterSteadyRun(t *testing.T) {
	f := newRecoveryFixture(t, 1, false)

	f.api.vmStatus.Store("stopped")
	f.tick(t)
	f.tick(t)
	require.EqualValues(t, 1, f.api.starts.Load())

	f.api.vmStatus.Store("running")

	for range 16 {
		f.tick(t)
	}

	f.api.vmStatus.Store("stopped")
	f.tick(t)
	f.tick(t)
	assert.EqualValues(t, 2, f.api.starts.Load(), "a VM that ran steadily gets a fresh recovery budget")
	assert.Equal(t, resource.PhaseRunning, f.machineSetNodePhase(t))
}

func TestAutoReplaceReplacesMissingVM(t *testing.T) {
	f := newRecoveryFixture(t, 2, false)

	f.api.vmStatus.Store("")

	f.tick(t)
	f.tick(t)
	assert.Equal(t, resource.PhaseRunning, f.machineSetNodePhase(t))

	f.tick(t)
	assert.Equal(t, resource.PhaseTearingDown, f.machineSetNodePhase(t))
	assert.Zero(t, f.api.starts.Load())
}

func TestAutoReplaceLeavesHAAndOfflineNodesAlone(t *testing.T) {
	t.Run("HA", func(t *testing.T) {
		f := newRecoveryFixture(t, 1, true)
		f.api.vmStatus.Store("stopped")

		for range 6 {
			f.tick(t)
		}

		assert.Zero(t, f.api.starts.Load())
		assert.Equal(t, resource.PhaseRunning, f.machineSetNodePhase(t))
	})

	t.Run("offline node", func(t *testing.T) {
		f := newRecoveryFixture(t, 1, false)
		f.api.vmStatus.Store("")
		f.api.nodeOnline.Store(false)

		for range 6 {
			f.tick(t)
		}

		assert.Equal(t, resource.PhaseRunning, f.machineSetNodePhase(t))
	})
}

func TestAutoReplaceSkipsBusySet(t *testing.T) {
	f := newRecoveryFixture(t, 1, false)

	other := infra.NewMachineRequest("worker-2")
	other.Metadata().Labels().Set(omni.LabelInfraProviderID, meta.ProviderID)
	other.Metadata().Labels().Set(omni.LabelMachineRequestSet, "talos-workers")
	require.NoError(t, f.st.Create(t.Context(), other)) // not provisioned yet: the set is busy

	f.api.vmStatus.Store("")

	for range 6 {
		f.tick(t)
	}

	assert.Equal(t, resource.PhaseRunning, f.machineSetNodePhase(t))
}

func TestAutoReplaceSkipsLockedMachine(t *testing.T) {
	f := newRecoveryFixture(t, 1, false)
	f.api.vmStatus.Store("stopped")

	unlock := f.r.p.lockMachine("worker")

	for range 4 {
		f.tick(t)
	}

	unlock()

	assert.Zero(t, f.api.starts.Load(), "an in-place update holding the machine lock must not race a start")
}
