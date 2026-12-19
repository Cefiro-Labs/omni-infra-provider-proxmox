// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/luthermonson/go-proxmox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"go.yaml.in/yaml/v4"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

func TestUnknownFields(t *testing.T) {
	t.Parallel()

	var raw map[string]any

	require.NoError(t, yaml.Unmarshal([]byte(`
cores: 2
memroy: 8192
compute: {memory: 1, coers: 2}
disks:
  - size: 20
  - {size: 10, sise: 3}
additional_nics: [{bridge: vmbr1, vlna: 3}]
ha: {state: started, max_restrat: 1}
rollout: {strategy: rolling}
additional_disks: null
`), &raw))

	assert.Equal(t, []string{"additional_nics[0].vlna", "compute.coers", "disks[1].sise", "ha.max_restrat", "memroy"},
		unknownFields(raw, reflect.TypeFor[Data](), ""))
}

// Every field the form can save must be known, or users would get a warning for valid classes.
func TestFormFieldsAreKnown(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../../../cmd/omni-infra-provider-proxmox/data/schema.json")
	require.NoError(t, err)

	var schema struct {
		Properties map[string]any `json:"properties"`
	}

	require.NoError(t, json.Unmarshal(raw, &schema))
	require.NotEmpty(t, schema.Properties)

	sample, ok := sampleFromSchema(map[string]any{"properties": schema.Properties}).(map[string]any)
	require.True(t, ok)
	assert.Empty(t, unknownFields(sample, reflect.TypeFor[Data](), ""))
}

// sampleFromSchema builds a value that uses every property of a JSON schema.
func sampleFromSchema(schema map[string]any) any {
	if props, ok := schema["properties"].(map[string]any); ok {
		sample := map[string]any{}

		for name, prop := range props {
			if nested, isMap := prop.(map[string]any); isMap {
				sample[name] = sampleFromSchema(nested)
			}
		}

		return sample
	}

	if items, ok := schema["items"].(map[string]any); ok {
		return []any{sampleFromSchema(items)}
	}

	return "x"
}

func TestWarnUnknownFields(t *testing.T) {
	t.Parallel()

	core, logs := observer.New(zap.WarnLevel)
	machine := resources.NewMachine("default", "req")

	warnUnknownFields(zap.New(core), testContext(machine, "cores: 2\nmemory: 2048\n"))
	require.Zero(t, logs.Len())

	warnUnknownFields(zap.New(core), testContext(machine, "memroy: 2048\n"))
	require.Equal(t, 1, logs.Len())
	assert.Equal(t, []any{"memroy"}, logs.All()[0].ContextMap()["fields"])
}

func TestDeterministicMACs(t *testing.T) {
	t.Parallel()

	nics := func() []NIC {
		return []NIC{{Bridge: "vmbr0"}, {Bridge: "vmbr1", MACAddress: "BC:24:11:AA:BB:CC"}, {Bridge: "vmbr2"}}
	}

	first := withDeterministicMACs(nics(), Data{}, "proxmox", "req-a")
	assert.Equal(t, first, withDeterministicMACs(nics(), Data{}, "proxmox", "req-a"), "same request, same addresses")
	assert.Equal(t, "BC:24:11:AA:BB:CC", first[1].MACAddress, "a configured address wins")
	assert.Regexp(t, `^02(:[0-9A-F]{2}){5}$`, first[0].MACAddress)
	assert.NotEqual(t, first[0].MACAddress, first[2].MACAddress)
	assert.NotEqual(t, first[0].MACAddress, withDeterministicMACs(nics(), Data{}, "proxmox", "req-b")[0].MACAddress)
	assert.NotEqual(t, first[0].MACAddress, withDeterministicMACs(nics(), Data{}, "other", "req-a")[0].MACAddress)

	off := false
	assert.Equal(t, nics(), withDeterministicMACs(nics(), Data{DeterministicMAC: &off}, "proxmox", "req-a"))

	options := buildNICOptions(first)
	value, ok := options[0].Value.(string)
	require.True(t, ok)
	assert.True(t, strings.HasPrefix(value, "virtio="+first[0].MACAddress+",bridge=vmbr0"), value)
}

func TestDiskFilesystem(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		data Data
		want string
	}{
		"ext4":           {data: Data{Disks: []Disk{{}, {VolumeName: "data", Filesystem: "ext4"}}}},
		"longhorn":       {data: Data{WorkloadProfile: workloadProfileLonghorn, AdditionalDisks: []AdditionalDisk{{DiskSize: 10, Filesystem: "xfs"}}}},
		"unknown":        {data: Data{Disks: []Disk{{}, {VolumeName: "data", Filesystem: "zfs"}}}, want: "must be xfs or ext4"},
		"without volume": {data: Data{AdditionalDisks: []AdditionalDisk{{DiskSize: 10, Filesystem: "ext4"}}}, want: "needs a volume_name"},
		"boot disk":      {data: Data{Disks: []Disk{{Filesystem: "ext4"}}}, want: "needs a volume_name"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tc.data.ApplyWorkloadProfile()

			err := tc.data.Validate()
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}

	_, plain := diskVolumeConfigPatch("req", Disk{VolumeName: "data", Size: 10})
	assert.NotContains(t, string(plain), "filesystem", "the patch of existing classes does not change")

	before := Data{Disks: []Disk{{}, {VolumeName: "data"}}}
	same := Data{Disks: []Disk{{}, {VolumeName: "data", Filesystem: "xfs"}}}
	changed := Data{Disks: []Disk{{}, {VolumeName: "data", Filesystem: "ext4"}}}

	assert.Equal(t, creationOnlyFields(before), creationOnlyFields(same), "xfs is the default")
	assert.NotEqual(t, creationOnlyFields(before), creationOnlyFields(changed), "a formatted volume cannot change its filesystem")
}

func TestStopVMForDeletion(t *testing.T) {
	const upid = "UPID:pve:00000001:00000001:00000001:qmshutdown:100:root@pam:"

	for name, tc := range map[string]struct {
		status       string
		qmpStatus    string
		taskExit     string
		want         []string
		timeout      time.Duration
		shutdownCode int
	}{
		"clean shutdown":            {status: "running", timeout: 30 * time.Second, taskExit: "OK", want: []string{"shutdown"}},
		"shutdown disabled":         {status: "running", taskExit: "OK", want: []string{"stop"}},
		"already stopped":           {status: "stopped", timeout: 30 * time.Second},
		"paused":                    {status: "running", qmpStatus: "paused", timeout: 30 * time.Second, taskExit: "OK", want: []string{"stop"}},
		"shutdown request rejected": {status: "running", timeout: 30 * time.Second, taskExit: "OK", shutdownCode: http.StatusInternalServerError, want: []string{"shutdown", "stop"}},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				mu    sync.Mutex
				calls []string
			)

			mux := http.NewServeMux()
			mux.HandleFunc("POST /nodes/pve/qemu/100/status/{action}", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()

				calls = append(calls, r.PathValue("action"))

				mu.Unlock()

				if r.PathValue("action") == "shutdown" && tc.shutdownCode != 0 {
					http.Error(w, "VM is locked", tc.shutdownCode)

					return
				}

				respond(t, w, upid)
			})
			mux.HandleFunc("GET /nodes/pve/tasks/{upid}/status", func(w http.ResponseWriter, _ *http.Request) {
				respond(t, w, map[string]any{"status": "stopped", "exitstatus": tc.taskExit, "upid": upid})
			})

			mux.HandleFunc("GET /nodes/pve/status", func(w http.ResponseWriter, _ *http.Request) { respond(t, w, map[string]any{}) })
			mux.HandleFunc("GET /nodes/pve/qemu/100/config", func(w http.ResponseWriter, _ *http.Request) { respond(t, w, map[string]any{}) })
			mux.HandleFunc("GET /nodes/pve/qemu/100/status/current", func(w http.ResponseWriter, _ *http.Request) {
				respond(t, w, map[string]any{"vmid": 100, "status": tc.status, "qmpstatus": tc.qmpStatus})
			})

			synctest.Test(t, func(t *testing.T) {
				client := proxmox.NewClient("http://pve.invalid", proxmox.WithHTTPClient(&http.Client{Transport: handlerTransport{mux}}))
				p := NewProvisioner(client, WithShutdownTimeout(tc.timeout))

				vm, err := p.getVM(t.Context(), "pve", 100)
				require.NoError(t, err)
				require.NoError(t, p.stopVMForDeletion(t.Context(), zap.NewNop(), vm))
			})

			assert.Equal(t, tc.want, calls)
		})
	}
}

type handlerTransport struct{ handler http.Handler }

func (h handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)

	return rec.Result(), nil
}
