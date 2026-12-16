// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package autoscaler_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler"
)

const gib = 1024 * 1024 * 1024

type fakeCapacity struct {
	err   error
	nodes []autoscaler.NodeMemory
	calls int
}

func (f *fakeCapacity) NodeFreeMemory(context.Context) ([]autoscaler.NodeMemory, error) {
	f.calls++

	return f.nodes, f.err
}

func TestCheckCapacity(t *testing.T) {
	t.Parallel()

	twoNodes := []autoscaler.NodeMemory{{Name: "pve1", FreeBytes: 20 * gib}, {Name: "pve2", FreeBytes: 6 * gib}}
	hard := autoscaler.Config{CapacityGate: autoscaler.CapacityGateHard, MinFreeMemoryGiB: 8}
	soft := autoscaler.Config{CapacityGate: autoscaler.CapacityGateSoft, MinFreeMemoryGiB: 8}

	for _, tc := range []struct {
		query      *fakeCapacity
		name       string
		wantReason string
		req        autoscaler.CapacityRequest
		cfg        autoscaler.Config
		want       autoscaler.Outcome
	}{
		{name: "fits", query: &fakeCapacity{nodes: twoNodes}, cfg: hard, req: autoscaler.CapacityRequest{VMMemoryBytes: 4 * gib, Delta: 2}, want: autoscaler.OutcomeAllowed},
		{
			name: "reserve breached", query: &fakeCapacity{nodes: twoNodes}, cfg: hard,
			req: autoscaler.CapacityRequest{VMMemoryBytes: 10 * gib, Delta: 2}, want: autoscaler.OutcomeDeniedHard, wantReason: "free memory after scale-up 6 GiB < reserve 8 GiB",
		},
		{
			// 26 GiB free in total, but a 12 GiB VM only fits on pve1, once.
			name: "does not fit on single nodes", query: &fakeCapacity{nodes: twoNodes}, cfg: autoscaler.Config{CapacityGate: autoscaler.CapacityGateHard, MinFreeMemoryGiB: 1},
			req: autoscaler.CapacityRequest{VMMemoryBytes: 12 * gib, Delta: 2}, want: autoscaler.OutcomeDeniedHard, wantReason: "only 1 of 2 VMs",
		},
		{
			name: "soft warns", query: &fakeCapacity{nodes: twoNodes}, cfg: soft,
			req: autoscaler.CapacityRequest{VMMemoryBytes: 10 * gib, Delta: 2}, want: autoscaler.OutcomeWarnedSoft, wantReason: "reserve",
		},
		{
			name: "restricted to small node", query: &fakeCapacity{nodes: twoNodes}, cfg: hard,
			req: autoscaler.CapacityRequest{Nodes: []string{"pve2"}, VMMemoryBytes: 4 * gib, Delta: 1}, want: autoscaler.OutcomeDeniedHard, wantReason: "reserve",
		},
		{
			name: "restricted nodes offline", query: &fakeCapacity{nodes: twoNodes}, cfg: hard,
			req: autoscaler.CapacityRequest{Nodes: []string{"pve9"}, VMMemoryBytes: 4 * gib, Delta: 1}, want: autoscaler.OutcomeDeniedHard, wantReason: "offline or unknown nodes not counted: pve9",
		},
		{
			name: "query error fails closed even in soft mode", query: &fakeCapacity{err: errors.New("boom")}, cfg: soft,
			req: autoscaler.CapacityRequest{VMMemoryBytes: gib, Delta: 1}, want: autoscaler.OutcomeErrored, wantReason: "boom",
		},
		{
			name: "disabled", query: &fakeCapacity{err: errors.New("never called")}, cfg: autoscaler.Config{CapacityGate: autoscaler.CapacityGateHard},
			req: autoscaler.CapacityRequest{VMMemoryBytes: 1000 * gib, Delta: 1}, want: autoscaler.OutcomeAllowed,
		},
		{name: "invalid request", query: &fakeCapacity{nodes: twoNodes}, cfg: hard, req: autoscaler.CapacityRequest{Delta: 1}, want: autoscaler.OutcomeErrored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := autoscaler.CheckCapacity(t.Context(), tc.query, tc.cfg, tc.req)

			assert.Equal(t, tc.want, got.Outcome, got.Reason)
			assert.Contains(t, got.Reason, tc.wantReason)
			assert.Equal(t, tc.want == autoscaler.OutcomeAllowed || tc.want == autoscaler.OutcomeWarnedSoft, got.Allowed())
		})
	}
}

func TestCheckCapacityDisabledSkipsQuery(t *testing.T) {
	t.Parallel()

	q := &fakeCapacity{}
	autoscaler.CheckCapacity(t.Context(), q, autoscaler.Config{}, autoscaler.CapacityRequest{VMMemoryBytes: gib, Delta: 1})

	assert.Zero(t, q.calls)
}
