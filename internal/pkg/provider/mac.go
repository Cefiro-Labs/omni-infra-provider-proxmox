// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"crypto/sha256"
	"fmt"
)

// deterministicMAC derives the MAC address of a VM's NIC from its machine request.
//
// Request IDs are only unique within an Omni instance, so the provider ID takes part too. The
// address is locally administered and unicast (02:...), with 40 bits of the hash.
//
// The idea comes from bearbinary/omni-infra-provider-truenas.
func deterministicMAC(providerID, requestID string, nicIndex int) string {
	h := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%d", providerID, requestID, nicIndex))

	return fmt.Sprintf("02:%02X:%02X:%02X:%02X:%02X", h[0], h[1], h[2], h[3], h[4])
}

// withDeterministicMACs fills in the MAC of every NIC that does not set mac_address, for a VM
// being created. Without it Proxmox picks a random one, and picks another each time the
// configuration of a cloned VM is applied again.
func withDeterministicMACs(nics []NIC, data Data, providerID, requestID string) []NIC {
	if data.DeterministicMAC != nil && !*data.DeterministicMAC {
		return nics
	}

	for i := range nics {
		if nics[i].MACAddress == "" {
			nics[i].MACAddress = deterministicMAC(providerID, requestID, i)
		}
	}

	return nics
}
