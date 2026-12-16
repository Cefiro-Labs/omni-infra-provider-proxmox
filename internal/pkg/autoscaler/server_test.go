// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (internal/autoscaler), Copyright (c) 2026 Bear Binary, MIT License.

package autoscaler_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler"
	pb "github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler/proto/externalgrpc"
)

func newServer(t *testing.T, st state.State, gate autoscaler.CapacityQuery) *autoscaler.Server {
	t.Helper()

	logger := zaptest.NewLogger(t)
	d := autoscaler.NewDiscoverer(st, testCluster, testProvider, map[string][]string{"rack-a": {"pve1"}}, logger)

	return autoscaler.NewServer(logger, "127.0.0.1:0", testCluster, st, gate, d, autoscaler.NewScaleWriter(st))
}

func roomyGate() *fakeCapacity {
	return &fakeCapacity{nodes: []autoscaler.NodeMemory{{Name: "pve1", FreeBytes: 64 * gib}, {Name: "pve2", FreeBytes: 64 * gib}}}
}

func seedWorkers(t *testing.T, st state.State, count uint32, maxSize string, setAnnotations map[string]string) {
	t.Helper()

	seedMachineClass(t, st, "workers", testProvider, "memory: 4096\n", optIn("1", maxSize))
	seedMachineSet(t, st, "ms-workers", "workers", count, setOpts{annotations: setAnnotations})
}

func TestServerNodeGroupsAndTargetSize(t *testing.T) {
	t.Parallel()

	st := newState()
	seedWorkers(t, st, 2, "5", nil)

	s := newServer(t, st, nil)

	resp, err := s.NodeGroups(t.Context(), &pb.NodeGroupsRequest{})
	require.NoError(t, err)
	require.Len(t, resp.GetNodeGroups(), 1)
	assert.Equal(t, "ms-workers", resp.GetNodeGroups()[0].GetId())
	assert.Equal(t, int32(1), resp.GetNodeGroups()[0].GetMinSize())
	assert.Equal(t, int32(5), resp.GetNodeGroups()[0].GetMaxSize())

	size, err := s.NodeGroupTargetSize(t.Context(), &pb.NodeGroupTargetSizeRequest{Id: "ms-workers"})
	require.NoError(t, err)
	assert.Equal(t, int32(2), size.GetTargetSize())

	_, err = s.NodeGroupTargetSize(t.Context(), &pb.NodeGroupTargetSizeRequest{Id: "missing"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestServerIncreaseSize(t *testing.T) {
	t.Parallel()

	st := newState()
	seedWorkers(t, st, 2, "5", nil)

	s := newServer(t, st, roomyGate())

	_, err := s.NodeGroupIncreaseSize(t.Context(), &pb.NodeGroupIncreaseSizeRequest{Id: "ms-workers", Delta: 2})
	require.NoError(t, err)
	assert.Equal(t, uint32(4), getMachineCount(t, st, "ms-workers"))

	for _, tc := range []struct {
		req  *pb.NodeGroupIncreaseSizeRequest
		name string
		code codes.Code
	}{
		{name: "above max", req: &pb.NodeGroupIncreaseSizeRequest{Id: "ms-workers", Delta: 2}, code: codes.ResourceExhausted},
		{name: "zero delta", req: &pb.NodeGroupIncreaseSizeRequest{Id: "ms-workers"}, code: codes.InvalidArgument},
		{name: "missing id", req: &pb.NodeGroupIncreaseSizeRequest{Delta: 1}, code: codes.InvalidArgument},
		{name: "unknown group", req: &pb.NodeGroupIncreaseSizeRequest{Id: "nope", Delta: 1}, code: codes.NotFound},
	} {
		_, err = s.NodeGroupIncreaseSize(t.Context(), tc.req)
		assert.Equal(t, tc.code, status.Code(err), tc.name)
	}

	assert.Equal(t, uint32(4), getMachineCount(t, st, "ms-workers"), "rejected requests do not write")
}

func TestServerIncreaseSizeCapacityGate(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		gate      *fakeCapacity
		name      string
		extra     []string
		code      codes.Code
		wantCount uint32
	}{
		{name: "hard deny", gate: &fakeCapacity{nodes: []autoscaler.NodeMemory{{Name: "pve1", FreeBytes: 10 * gib}}}, code: codes.ResourceExhausted, wantCount: 1},
		{
			name: "soft warns and scales", gate: &fakeCapacity{nodes: []autoscaler.NodeMemory{{Name: "pve1", FreeBytes: 10 * gib}}},
			extra: []string{autoscaler.AnnotationAutoscaleCapacityGate, "soft"}, code: codes.OK, wantCount: 2,
		},
		{name: "query failure fails closed", gate: &fakeCapacity{err: errors.New("proxmox down")}, code: codes.Unavailable, wantCount: 1},
		{
			name: "measured on the annotated node group only", gate: &fakeCapacity{nodes: []autoscaler.NodeMemory{{Name: "pve1", FreeBytes: 2 * gib}, {Name: "pve2", FreeBytes: 64 * gib}}},
			extra: []string{autoscaler.AnnotationAutoscaleNodeGroup, "rack-a"}, code: codes.ResourceExhausted, wantCount: 1,
		},
		{
			name: "disabled by zero reserve", gate: &fakeCapacity{err: errors.New("not called")},
			extra: []string{autoscaler.AnnotationAutoscaleMinFreeMemoryGiB, "0"}, code: codes.OK, wantCount: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			st := newState()
			seedMachineClass(t, st, "workers", testProvider, "memory: 4096\n", optIn("1", "5", tc.extra...))
			seedMachineSet(t, st, "ms-workers", "workers", 1, setOpts{})

			_, err := newServer(t, st, tc.gate).NodeGroupIncreaseSize(t.Context(), &pb.NodeGroupIncreaseSizeRequest{Id: "ms-workers", Delta: 1})
			assert.Equal(t, tc.code, status.Code(err), "%v", err)
			assert.Equal(t, tc.wantCount, getMachineCount(t, st, "ms-workers"))
		})
	}
}

func TestServerPausesDuringRollingReplacement(t *testing.T) {
	t.Parallel()

	st := newState()
	seedWorkers(t, st, 3, "5", map[string]string{autoscaler.RolloutTargetSizeAnnotation: "2"})

	s := newServer(t, st, roomyGate())

	resp, err := s.NodeGroups(t.Context(), &pb.NodeGroupsRequest{})
	require.NoError(t, err)
	require.Len(t, resp.GetNodeGroups(), 1)
	assert.Equal(t, int32(3), resp.GetNodeGroups()[0].GetMinSize())
	assert.Equal(t, int32(3), resp.GetNodeGroups()[0].GetMaxSize())

	_, err = s.NodeGroupIncreaseSize(t.Context(), &pb.NodeGroupIncreaseSizeRequest{Id: "ms-workers", Delta: 1})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Equal(t, uint32(3), getMachineCount(t, st, "ms-workers"))
}

func TestServerScaleDownRefused(t *testing.T) {
	t.Parallel()

	s := newServer(t, newState(), nil)

	_, err := s.NodeGroupDecreaseTargetSize(t.Context(), &pb.NodeGroupDecreaseTargetSizeRequest{Id: "x", Delta: -1})
	assert.Equal(t, codes.Unimplemented, status.Code(err))

	_, err = s.NodeGroupDeleteNodes(t.Context(), &pb.NodeGroupDeleteNodesRequest{Id: "x"})
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}

func TestServerNodeMapping(t *testing.T) {
	t.Parallel()

	st := newState()
	seedWorkers(t, st, 2, "5", nil)
	seedMachineSet(t, st, "ms-cp", "workers", 1, setOpts{controlPlane: true})

	seedMachine(t, st, "m1", "ms-workers", testCluster, "worker-1")
	seedMachine(t, st, "m2", "ms-workers", testCluster, "worker-2")
	seedMachine(t, st, "m3", "ms-cp", testCluster, "cp-1")
	seedMachine(t, st, "m4", "ms-elsewhere", "other", "foreign-1")

	s := newServer(t, st, nil)

	resp, err := s.NodeGroupForNode(t.Context(), &pb.NodeGroupForNodeRequest{Node: &pb.ExternalGrpcNode{Name: "worker-1", ProviderID: "talos://worker-1"}})
	require.NoError(t, err)
	assert.Equal(t, "ms-workers", resp.GetNodeGroup().GetId())

	for _, name := range []string{"cp-1", "foreign-1", "unknown"} {
		resp, err = s.NodeGroupForNode(t.Context(), &pb.NodeGroupForNodeRequest{Node: &pb.ExternalGrpcNode{Name: name, ProviderID: "x://" + name}})
		require.NoError(t, err)
		assert.Empty(t, resp.GetNodeGroup().GetId(), name)
	}

	_, err = s.NodeGroupForNode(t.Context(), &pb.NodeGroupForNodeRequest{})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	// worker-2 was never seen with a providerID: it is left out rather than reported under an ID no node matches.
	nodes, err := s.NodeGroupNodes(t.Context(), &pb.NodeGroupNodesRequest{Id: "ms-workers"})
	require.NoError(t, err)
	require.Len(t, nodes.GetInstances(), 1)
	assert.Equal(t, "talos://worker-1", nodes.GetInstances()[0].GetId())
	assert.Equal(t, pb.InstanceStatus_instanceRunning, nodes.GetInstances()[0].GetStatus().GetInstanceState())
}

// TestServerOverGRPC drives the RPCs Cluster Autoscaler calls every loop through a real gRPC
// connection: an error from Refresh, NodeGroupNodes or Cleanup aborts the Cluster Autoscaler loop.
func TestServerOverGRPC(t *testing.T) {
	t.Parallel()

	st := newState()
	seedWorkers(t, st, 1, "3", nil)

	s := newServer(t, st, roomyGate())

	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())

	var wg sync.WaitGroup

	wg.Go(func() {
		assert.NoError(t, s.ServeOnListener(ctx, lis))
	})

	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	t.Cleanup(func() { conn.Close() }) //nolint:errcheck

	c := pb.NewCloudProviderClient(conn)

	callCtx, callCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer callCancel()

	_, err = c.Refresh(callCtx, &pb.RefreshRequest{})
	require.NoError(t, err)

	_, err = c.NodeGroupNodes(callCtx, &pb.NodeGroupNodesRequest{Id: "ms-workers"})
	require.NoError(t, err)

	_, err = c.GPULabel(callCtx, &pb.GPULabelRequest{})
	require.NoError(t, err)

	_, err = c.NodeGroupIncreaseSize(callCtx, &pb.NodeGroupIncreaseSizeRequest{Id: "ms-workers", Delta: 1})
	require.NoError(t, err)
	assert.Equal(t, uint32(2), getMachineCount(t, st, "ms-workers"))

	_, err = c.NodeGroupTemplateNodeInfo(callCtx, &pb.NodeGroupTemplateNodeInfoRequest{Id: "ms-workers"})
	assert.Equal(t, codes.Unimplemented, status.Code(err), "Cluster Autoscaler maps Unimplemented to ErrNotImplemented")

	_, err = c.Cleanup(callCtx, &pb.CleanupRequest{})
	require.NoError(t, err)
}

func TestServerNodeSnapshotDroppedOnRefresh(t *testing.T) {
	t.Parallel()

	st := newState()
	seedWorkers(t, st, 1, "5", nil)

	s := newServer(t, st, nil)
	req := &pb.NodeGroupForNodeRequest{Node: &pb.ExternalGrpcNode{Name: "worker-new"}}

	resp, err := s.NodeGroupForNode(t.Context(), req)
	require.NoError(t, err)
	assert.Empty(t, resp.GetNodeGroup().GetId())

	// A machine joins during the loop: the snapshot is kept until the next loop starts.
	seedMachine(t, st, "m-new", "ms-workers", testCluster, "worker-new")

	resp, err = s.NodeGroupForNode(t.Context(), req)
	require.NoError(t, err)
	assert.Empty(t, resp.GetNodeGroup().GetId())

	_, err = s.Refresh(t.Context(), &pb.RefreshRequest{})
	require.NoError(t, err)

	resp, err = s.NodeGroupForNode(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, "ms-workers", resp.GetNodeGroup().GetId())
}
