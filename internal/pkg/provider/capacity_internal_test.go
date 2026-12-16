// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/observability"
)

func capacityNodes() []nodeStatus {
	return []nodeStatus{
		{Name: "full", FreeMem: 1 * 1024 * mib, MaxMem: 32 * 1024 * mib, CommittedMem: 30 * 1024 * mib},
		{Name: "roomy", FreeMem: 16 * 1024 * mib, MaxMem: 32 * 1024 * mib, CommittedMem: 8 * 1024 * mib},
	}
}

func TestParseCapacityMode(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]CapacityMode{"": CapacityModeWarn, "warn": CapacityModeWarn, "prefer": CapacityModePrefer, "enforce": CapacityModeEnforce} {
		got, err := ParseCapacityMode(in)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}

	_, err := ParseCapacityMode("strict")
	require.Error(t, err)
}

func TestNodeShortfall(t *testing.T) {
	t.Parallel()

	nodes := capacityNodes()
	req := uint64(4 * 1024 * mib)

	assert.NotEmpty(t, nodeShortfall(nodes[0], req, 0, 0), "1 GiB free cannot take 4 GiB")
	assert.Empty(t, nodeShortfall(nodes[1], req, 0, 0))
	assert.NotEmpty(t, nodeShortfall(nodes[1], req, 13*1024*mib, 0), "pending reservations consume free memory")
	assert.NotEmpty(t, nodeShortfall(nodes[1], req, 20*1024*mib, 0), "pending above free memory must not underflow")
	assert.Empty(t, nodeShortfall(nodes[1], req, 0, 1.0), "8+4 GiB committed fits 32 GiB at ratio 1")
	assert.NotEmpty(t, nodeShortfall(nodes[1], req, 0, 0.3), "8+4 GiB committed exceeds 32*0.3 GiB")
}

func TestApplyCapacityPolicyModes(t *testing.T) {
	t.Parallel()

	req := uint64(4 * 1024 * mib)

	t.Run("warn keeps all candidates", func(t *testing.T) {
		t.Parallel()

		p := &Provisioner{}
		got, err := p.applyCapacityPolicy(zaptest.NewLogger(t), capacityNodes(), req, nil)
		require.NoError(t, err)
		assert.Len(t, got, 2)
	})

	t.Run("prefer drops nodes without room", func(t *testing.T) {
		t.Parallel()

		p := &Provisioner{capacity: CapacityPolicy{Mode: CapacityModePrefer}}
		got, err := p.applyCapacityPolicy(zaptest.NewLogger(t), capacityNodes(), req, nil)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "roomy", got[0].Name)
	})

	t.Run("prefer falls back when nothing fits", func(t *testing.T) {
		t.Parallel()

		m := observability.NewMetrics()
		p := &Provisioner{capacity: CapacityPolicy{Mode: CapacityModePrefer}, metrics: m}
		got, err := p.applyCapacityPolicy(zaptest.NewLogger(t), capacityNodes(), 64*1024*mib, nil)
		require.NoError(t, err)
		assert.Len(t, got, 2)
		assert.InDelta(t, 1, testutil.ToFloat64(m.CapacityRejections.WithLabelValues("warn")), 0)
	})

	t.Run("enforce rejects when nothing fits", func(t *testing.T) {
		t.Parallel()

		m := observability.NewMetrics()
		p := &Provisioner{capacity: CapacityPolicy{Mode: CapacityModeEnforce}, metrics: m}
		_, err := p.applyCapacityPolicy(zaptest.NewLogger(t), capacityNodes(), 64*1024*mib, nil)
		require.ErrorIs(t, err, errInsufficientMemory)
		assert.Equal(t, observability.ErrCategoryCapacity, observability.CategorizeError(err))
		assert.InDelta(t, 1, testutil.ToFloat64(m.CapacityRejections.WithLabelValues("reject")), 0)
	})

	t.Run("enforce honors the overcommit ratio", func(t *testing.T) {
		t.Parallel()

		p := &Provisioner{capacity: CapacityPolicy{Mode: CapacityModeEnforce, MemoryOvercommitRatio: 0.3}}
		_, err := p.applyCapacityPolicy(zaptest.NewLogger(t), capacityNodes(), req, nil)
		require.ErrorIs(t, err, errInsufficientMemory)
	})
}

func TestSchedulerPendingMemory(t *testing.T) {
	t.Parallel()

	now := time.Now()
	s := newSchedulerWithClock(func() time.Time { return now }, time.Hour)
	nodes := capacityNodes()

	s.pick(nodes, "set", "req-a", 2*1024*mib, strategyBinpack, nil)
	s.pick(nodes, "set", "req-b", 3*1024*mib, strategyBinpack, nil)

	pending := s.pendingMemory("req-c", nil)

	var total uint64
	for _, v := range pending {
		total += v
	}

	assert.Equal(t, uint64(5*1024*mib), total)

	// A request's own reservation and VMs that exist are not pending.
	pending = s.pendingMemory("req-a", map[string]struct{}{"req-b": {}})
	assert.Empty(t, pending)
}

func TestExplainStartFailure(t *testing.T) {
	t.Parallel()

	oom := errors.New("TASK ERROR: start failed: kvm: cannot set up guest memory 'pc.ram': Cannot allocate memory")
	err := explainStartFailure(oom, "pve1", 5001, 8192)
	require.ErrorIs(t, err, oom)
	assert.Contains(t, err.Error(), `proxmox node "pve1" out of memory: cannot start VM 5001 requesting 8192 MiB`)

	other := errors.New("TASK ERROR: storage 'local-zfs' does not exist")
	assert.Equal(t, other, explainStartFailure(other, "pve1", 5001, 8192))
	assert.NoError(t, explainStartFailure(nil, "pve1", 5001, 8192))
}
