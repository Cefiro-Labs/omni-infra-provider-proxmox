// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider //nolint:testpackage // Exercises the cleaner against a fake Proxmox API.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/luthermonson/go-proxmox"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/meta"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

func TestIsOrphanVM(t *testing.T) {
	t.Parallel()

	owner := providerOwnershipTag()
	require.Equal(t, "omni-provider.proxmox", owner)

	live := liveState{
		requestIDs: map[string]bool{"live": true},
		machineIDs: map[string]bool{"machine-only": true},
		vmids:      map[int]bool{150: true},
	}

	for _, tc := range []struct {
		vm   *proxmox.ClusterResource
		name string
		want bool
	}{
		{name: "orphan", vm: &proxmox.ClusterResource{Type: "qemu", VMID: 101, Name: "gone", Tags: "machine-request.x;" + owner}, want: true},
		{name: "live request", vm: &proxmox.ClusterResource{Type: "qemu", VMID: 102, Name: "live", Tags: owner}},
		{name: "machine still tracked", vm: &proxmox.ClusterResource{Type: "qemu", VMID: 103, Name: "machine-only", Tags: owner}},
		{name: "VMID still recorded (pending clone name)", vm: &proxmox.ClusterResource{Type: "qemu", VMID: 150, Name: "omni-uuid", Tags: owner}},
		{name: "not ours", vm: &proxmox.ClusterResource{Type: "qemu", VMID: 104, Name: "gone"}},
		{name: "other provider", vm: &proxmox.ClusterResource{Type: "qemu", VMID: 105, Name: "gone", Tags: "omni-provider.other"}},
		{name: "template", vm: &proxmox.ClusterResource{Type: "qemu", VMID: 106, Name: "gone", Tags: owner, Template: 1}},
		{name: "container", vm: &proxmox.ClusterResource{Type: "lxc", VMID: 107, Name: "gone", Tags: owner}},
		{name: "nil"},
	} {
		assert.Equal(t, tc.want, isOrphanVM(tc.vm, live, owner), tc.name)
	}
}

type fakeCleanupAPI struct {
	t          *testing.T
	isoDeletes []string
	vmDeletes  []string
	vmStops    []string
	mu         sync.Mutex
}

const (
	referencedISO = "1111111111111111111111111111111111111111111111111111111111111111.iso"
	recordedISO   = "2222222222222222222222222222222222222222222222222222222222222222.iso"
	staleISO      = "3333333333333333333333333333333333333333333333333333333333333333.iso"
	freshISO      = "4444444444444444444444444444444444444444444444444444444444444444.iso"
)

func (f *fakeCleanupAPI) handler(now time.Time) http.Handler {
	t := f.t
	owner := providerOwnershipTag()
	old := now.Add(-48 * time.Hour).Unix()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /cluster/resources", func(w http.ResponseWriter, _ *http.Request) {
		respond(t, w, []map[string]any{
			{"type": "qemu", "vmid": 101, "node": "pve", "name": "live-req", "tags": owner, "status": "running"},
			{"type": "qemu", "vmid": 102, "node": "pve", "name": "gone-req", "tags": "machine-request.workers;" + owner, "status": "running"},
			{"type": "qemu", "vmid": 103, "node": "pve", "name": "manual", "status": "running"},
		})
	})
	mux.HandleFunc("GET /nodes/pve/qemu/101/config", func(w http.ResponseWriter, _ *http.Request) {
		respond(t, w, map[string]any{"ide2": "local:iso/" + referencedISO + ",media=cdrom", "tags": owner})
	})
	mux.HandleFunc("GET /nodes/pve/qemu/102/config", func(w http.ResponseWriter, _ *http.Request) {
		respond(t, w, map[string]any{"scsi0": "local-zfs:vm-102-disk-0,size=20G", "tags": "machine-request.workers;" + owner})
	})
	mux.HandleFunc("GET /nodes/pve/qemu/103/config", func(w http.ResponseWriter, _ *http.Request) {
		respond(t, w, map[string]any{"ide2": "local:iso/my-own.iso,media=cdrom"})
	})
	mux.HandleFunc("GET /nodes/pve/qemu/102/status/current", func(w http.ResponseWriter, _ *http.Request) {
		respond(t, w, map[string]any{"vmid": 102, "status": "running"})
	})
	mux.HandleFunc("POST /nodes/pve/qemu/102/status/stop", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		f.vmStops = append(f.vmStops, "102")
		f.mu.Unlock()
		respond(t, w, "UPID:pve:00000001:00000001:00000001:qmstop:102:omni@pve!provider:")
	})
	mux.HandleFunc("DELETE /nodes/pve/qemu/102", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "1", r.URL.Query().Get("purge"))
		f.mu.Lock()
		f.vmDeletes = append(f.vmDeletes, "102")
		f.mu.Unlock()
		respond(t, w, "UPID:pve:00000001:00000001:00000001:qmdestroy:102:omni@pve!provider:")
	})
	mux.HandleFunc("GET /nodes", func(w http.ResponseWriter, _ *http.Request) {
		respond(t, w, []map[string]any{{"node": "pve", "status": "online"}})
	})
	mux.HandleFunc("GET /nodes/pve/status", func(w http.ResponseWriter, _ *http.Request) { respond(t, w, map[string]any{}) })
	mux.HandleFunc("GET /nodes/pve/storage", func(w http.ResponseWriter, _ *http.Request) {
		respond(t, w, []map[string]any{{"storage": "local", "content": "iso,vztmpl", "active": 1, "enabled": 1}})
	})
	mux.HandleFunc("GET /nodes/pve/storage/local/content", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "iso", r.URL.Query().Get("content"))
		respond(t, w, []map[string]any{
			{"volid": "local:iso/" + referencedISO, "ctime": old},
			{"volid": "local:iso/" + recordedISO, "ctime": old},
			{"volid": "local:iso/" + staleISO, "ctime": old},
			{"volid": "local:iso/" + freshISO, "ctime": now.Add(-time.Hour).Unix()},
			{"volid": "local:iso/my-own.iso", "ctime": old},
			{"volid": "local:iso/ubuntu.iso", "ctime": old},
		})
	})
	mux.HandleFunc("DELETE /nodes/pve/storage/local/content/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.isoDeletes = append(f.isoDeletes, strings.TrimPrefix(r.URL.Path, "/nodes/pve/storage/local/content/"))
		f.mu.Unlock()
		respond(t, w, "UPID:pve:00000001:00000001:00000001:imgdel:local:omni@pve!provider:")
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

func newCleanupFixture(t *testing.T, cfg CleanupConfig) (*cleaner, *fakeCleanupAPI, *time.Time) {
	t.Helper()

	previous := taskPollInterval
	taskPollInterval = time.Millisecond

	t.Cleanup(func() { taskPollInterval = previous })

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	api := &fakeCleanupAPI{t: t}

	srv := httptest.NewServer(api.handler(now))
	t.Cleanup(srv.Close)

	st := state.WrapCore(inmem.NewState())

	req := infra.NewMachineRequest("live-req")
	req.Metadata().Labels().Set(omni.LabelInfraProviderID, meta.ProviderID)
	require.NoError(t, st.Create(t.Context(), req))

	machine := resources.NewMachine((resources.MachineExtension{}).ResourceDefinition().DefaultNamespace, "live-req")
	machine.TypedSpec().Value.Vmid = 101
	machine.TypedSpec().Value.VolumeId = recordedISO
	require.NoError(t, st.Create(t.Context(), machine))

	p := NewProvisioner(proxmox.NewClient(srv.URL), WithMachineState(st))
	c := p.newCleaner(st, zaptest.NewLogger(t), cfg)
	c.now = func() time.Time { return now }

	return c, api, &now
}

func TestCleanupReportOnlyDeletesNothing(t *testing.T) {
	c, api, now := newCleanupFixture(t, CleanupConfig{Interval: time.Hour})

	c.runOnce(t.Context())

	*now = now.Add(time.Hour)

	c.runOnce(t.Context())

	assert.Empty(t, api.isoDeletes)
	assert.Empty(t, api.vmDeletes)
}

func TestCleanupDeletesOnlyStaleTalosISOsAndOrphansAfterGrace(t *testing.T) {
	c, api, now := newCleanupFixture(t, CleanupConfig{Interval: time.Hour, DeleteStaleISOs: true, DeleteOrphanVMs: true})

	c.runOnce(t.Context())

	assert.Equal(t, []string{"local:iso/" + staleISO}, api.isoDeletes,
		"only the old, unreferenced Talos ISO may go: referenced, recorded, fresh and foreign ISOs stay")
	assert.Empty(t, api.vmDeletes, "the grace period starts when the orphan is first seen")

	*now = now.Add(10 * time.Minute)

	c.runOnce(t.Context())

	assert.Empty(t, api.vmDeletes)

	*now = now.Add(25 * time.Minute)

	c.runOnce(t.Context())

	assert.Equal(t, []string{"102"}, api.vmDeletes, "only the tagged VM without MachineRequest is deleted")
	assert.Equal(t, []string{"102"}, api.vmStops)
}

func TestCleanupSkipsISOsTheProvisionerJustUsed(t *testing.T) {
	c, api, _ := newCleanupFixture(t, CleanupConfig{Interval: time.Hour, DeleteStaleISOs: true})

	c.p.markISOUsed(staleISO)
	c.now = time.Now

	c.cleanupISOs(t.Context(), nil, liveState{isoNames: map[string]bool{}})

	assert.NotContains(t, api.isoDeletes, "local:iso/"+staleISO)
}

func TestCleanupSkipsPassWhenOmniIsUnreadable(t *testing.T) {
	c, api, _ := newCleanupFixture(t, CleanupConfig{Interval: time.Hour, DeleteStaleISOs: true, DeleteOrphanVMs: true})
	c.requests = nil // simulates an unavailable MachineRequest source

	c.runOnce(t.Context())

	assert.Empty(t, api.isoDeletes)
	assert.Empty(t, api.vmDeletes)
}
