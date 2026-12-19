// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider //nolint:testpackage // Tests the unexported DNS patch builder.

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestGlobalDNSConfigPatch(t *testing.T) {
	t.Parallel()

	_, _, ok := globalDNSConfigPatch("req-1", contractFormat(t, "v1.13.0"), Data{})
	require.False(t, ok, "no patch without global DNS settings")

	_, _, ok = globalDNSConfigPatch("req-1", contractFormat(t, "v1.13.0"), Data{DNSServers: []string{" "}})
	require.False(t, ok, "blank selections are ignored")

	name, raw, ok := globalDNSConfigPatch("req-1", contractFormat(t, "v1.13.0"), Data{
		DNSServers:       []string{"1.1.1.1", "9.9.9.9"},
		DNSSearchDomains: []string{"e2e.local"},
	})
	require.True(t, ok)
	require.Equal(t, "900-proxmox-dns-req-1", name)

	var patch struct {
		Machine struct {
			Network struct {
				Nameservers   []string `yaml:"nameservers"`
				SearchDomains []string `yaml:"searchDomains"`
			} `yaml:"network"`
		} `yaml:"machine"`
	}

	require.NoError(t, yaml.Unmarshal(raw, &patch))
	require.Equal(t, []string{"1.1.1.1", "9.9.9.9"}, patch.Machine.Network.Nameservers)
	require.Equal(t, []string{"e2e.local"}, patch.Machine.Network.SearchDomains)

	_, raw, ok = globalDNSConfigPatch("req-2", contractFormat(t, "v1.13.0"), Data{DNSServers: []string{"1.1.1.1"}})
	require.True(t, ok)
	require.NotContains(t, string(raw), "searchDomains")
}
