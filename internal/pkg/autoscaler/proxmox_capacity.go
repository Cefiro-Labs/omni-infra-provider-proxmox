// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package autoscaler

import (
	"context"
	"fmt"

	"github.com/luthermonson/go-proxmox"
)

// ProxmoxCapacity implements CapacityQuery with the Proxmox /nodes endpoint.
type ProxmoxCapacity struct {
	client *proxmox.Client
}

// NewProxmoxCapacity returns a CapacityQuery backed by an authenticated Proxmox client.
func NewProxmoxCapacity(client *proxmox.Client) *ProxmoxCapacity {
	return &ProxmoxCapacity{client: client}
}

// NodeFreeMemory returns maxmem - mem of every online node, the same measure the provider's
// placement uses (scheduler FreeMem).
func (p *ProxmoxCapacity) NodeFreeMemory(ctx context.Context) ([]NodeMemory, error) {
	nodes, err := p.client.Nodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list Proxmox nodes: %w", err)
	}

	return onlineNodeMemory(nodes), nil
}

func onlineNodeMemory(nodes proxmox.NodeStatuses) []NodeMemory {
	out := make([]NodeMemory, 0, len(nodes))

	for _, n := range nodes {
		if n == nil || n.Status != "online" {
			continue
		}

		var free uint64
		if n.MaxMem > n.Mem {
			free = n.MaxMem - n.Mem
		}

		out = append(out, NodeMemory{Name: n.Node, FreeBytes: free})
	}

	return out
}
