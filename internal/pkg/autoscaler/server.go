// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (internal/autoscaler), Copyright (c) 2026 Bear Binary, MIT License.

package autoscaler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler/proto/externalgrpc"
)

const scaleDownDisabledMessage = "scale-down is disabled in the experimental autoscaler — see docs/autoscaler.md; " +
	"run the cluster-autoscaler sidecar with --scale-down-enabled=false"

// Server implements the Cluster Autoscaler external-gRPC CloudProvider service.
//
// Besides the scale-up path it implements every RPC Cluster Autoscaler treats as mandatory
// (Refresh, Cleanup, NodeGroupNodes, NodeGroupForNode): an Unimplemented answer to those makes
// Cluster Autoscaler abort its whole loop, so it would never scale up.
type Server struct {
	pb.UnimplementedCloudProviderServer

	st         state.State
	gate       CapacityQuery
	logger     *zap.Logger
	discoverer *Discoverer
	writer     *ScaleWriter
	grp        *grpc.Server

	// providerIDs maps Kubernetes node names to the spec.providerID Cluster Autoscaler sent for
	// them, so NodeGroupNodes can report instance IDs that match the Kubernetes nodes.
	providerIDs map[string]string

	// snapshot caches node groups and the node name -> MachineSet index for the NodeGroupForNode
	// calls Cluster Autoscaler makes for every node in one loop. Refresh (the start of each loop)
	// drops it. Scale-up and target size always read fresh state.
	snapshot *nodeSnapshot

	cluster       string
	listenAddress string

	mu         sync.Mutex
	snapshotMu sync.Mutex
}

type nodeSnapshot struct {
	at        time.Time
	setByNode map[string]string
	groups    []NodeGroup
}

// snapshotTTL bounds the snapshot age if Refresh is not called (e.g. a sidecar version that skips it).
const snapshotTTL = 30 * time.Second

// NewServer builds a Server. st is the Omni state used to map Kubernetes nodes to MachineSets;
// gate may be nil to disable the capacity check.
func NewServer(logger *zap.Logger, listenAddress, cluster string, st state.State, gate CapacityQuery, discoverer *Discoverer, writer *ScaleWriter) *Server {
	if logger == nil {
		logger = zap.NewNop()
	}

	return &Server{
		logger:        logger,
		listenAddress: listenAddress,
		cluster:       cluster,
		st:            st,
		gate:          gate,
		discoverer:    discoverer,
		writer:        writer,
		providerIDs:   map[string]string{},
	}
}

// Listen serves on the configured address until ctx is canceled, then stops gracefully.
func (s *Server) Listen(ctx context.Context) error {
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.listenAddress)
	if err != nil {
		return fmt.Errorf("listen %q: %w", s.listenAddress, err)
	}

	return s.ServeOnListener(ctx, lis)
}

// ServeOnListener serves on an already bound listener until ctx is canceled.
func (s *Server) ServeOnListener(ctx context.Context, lis net.Listener) error {
	grp := grpc.NewServer()
	pb.RegisterCloudProviderServer(grp, s)

	s.mu.Lock()
	s.grp = grp
	s.mu.Unlock()

	s.logger.Info("autoscaler gRPC server listening", zap.String("address", lis.Addr().String()))

	errCh := make(chan error, 1)

	go func() {
		if err := grp.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			errCh <- err
		}

		close(errCh)
	}()

	select {
	case <-ctx.Done():
		grp.GracefulStop()
		s.logger.Info("autoscaler gRPC server stopped")

		return nil
	case err := <-errCh:
		return err
	}
}

// Stop stops the server immediately.
func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.grp != nil {
		s.grp.Stop()
	}
}

// Refresh is called before every Cluster Autoscaler loop; it drops the node mapping snapshot.
func (s *Server) Refresh(context.Context, *pb.RefreshRequest) (*pb.RefreshResponse, error) {
	s.snapshotMu.Lock()
	s.snapshot = nil
	s.snapshotMu.Unlock()

	return &pb.RefreshResponse{}, nil
}

// Cleanup is called when Cluster Autoscaler shuts down.
func (s *Server) Cleanup(context.Context, *pb.CleanupRequest) (*pb.CleanupResponse, error) {
	return &pb.CleanupResponse{}, nil
}

// GPULabel returns no GPU label: GPU node groups are not modeled.
func (s *Server) GPULabel(context.Context, *pb.GPULabelRequest) (*pb.GPULabelResponse, error) {
	return &pb.GPULabelResponse{}, nil
}

// GetAvailableGPUTypes returns no GPU types.
func (s *Server) GetAvailableGPUTypes(context.Context, *pb.GetAvailableGPUTypesRequest) (*pb.GetAvailableGPUTypesResponse, error) {
	return &pb.GetAvailableGPUTypesResponse{}, nil
}

// NodeGroups lists the autoscaler-managed node groups.
func (s *Server) NodeGroups(ctx context.Context, _ *pb.NodeGroupsRequest) (*pb.NodeGroupsResponse, error) {
	groups, err := s.discover(ctx)
	if err != nil {
		return nil, err
	}

	resp := &pb.NodeGroupsResponse{NodeGroups: make([]*pb.NodeGroup, 0, len(groups))}

	for _, g := range groups {
		resp.NodeGroups = append(resp.NodeGroups, toProtoNodeGroup(g))
	}

	return resp, nil
}

// NodeGroupForNode maps a Kubernetes node to its node group through Omni: the node name is the
// ClusterMachineIdentity nodename, whose machine is a MachineSetNode of the MachineSet.
// A node outside every managed group gets an empty response, which tells Cluster Autoscaler to ignore it.
func (s *Server) NodeGroupForNode(ctx context.Context, req *pb.NodeGroupForNodeRequest) (*pb.NodeGroupForNodeResponse, error) {
	node := req.GetNode()
	if node == nil || node.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeGroupForNode: request missing node name")
	}

	s.rememberProviderID(node.GetName(), node.GetProviderID())

	snap, err := s.currentSnapshot(ctx)
	if err != nil {
		return nil, err
	}

	setID := snap.setByNode[node.GetName()]
	if setID == "" {
		return &pb.NodeGroupForNodeResponse{}, nil
	}

	for _, g := range snap.groups {
		if g.ID == setID {
			return &pb.NodeGroupForNodeResponse{NodeGroup: toProtoNodeGroup(g)}, nil
		}
	}

	return &pb.NodeGroupForNodeResponse{}, nil
}

func (s *Server) currentSnapshot(ctx context.Context) (*nodeSnapshot, error) {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()

	if s.snapshot != nil && time.Since(s.snapshot.at) < snapshotTTL {
		return s.snapshot, nil
	}

	groups, err := s.discover(ctx)
	if err != nil {
		return nil, err
	}

	setByNode, err := s.nodeIndex(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "map Kubernetes nodes to MachineSets: %v", err)
	}

	s.snapshot = &nodeSnapshot{at: time.Now(), groups: groups, setByNode: setByNode}

	return s.snapshot, nil
}

// NodeGroupNodes lists the instances of a node group whose Kubernetes providerID is known.
//
// Cluster Autoscaler matches instance IDs against node spec.providerID. A machine whose node has
// not been seen yet, or has no providerID, is left out instead of being reported under an ID
// no node will ever match: such an instance would be counted as an unregistered node and, after
// max-node-provision-time, as a failed scale-up. Machines still being provisioned are accounted
// for by the target size anyway.
func (s *Server) NodeGroupNodes(ctx context.Context, req *pb.NodeGroupNodesRequest) (*pb.NodeGroupNodesResponse, error) {
	id := req.GetId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeGroupNodes: missing id")
	}

	nodenames, err := s.nodenamesForMachineSet(ctx, id)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "list machines of node group %q: %v", id, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	resp := &pb.NodeGroupNodesResponse{}

	for _, name := range nodenames {
		if providerID := s.providerIDs[name]; providerID != "" {
			resp.Instances = append(resp.Instances, &pb.Instance{
				Id:     providerID,
				Status: &pb.InstanceStatus{InstanceState: pb.InstanceStatus_instanceRunning},
			})
		}
	}

	return resp, nil
}

// NodeGroupTargetSize returns the current machine count of a node group.
func (s *Server) NodeGroupTargetSize(ctx context.Context, req *pb.NodeGroupTargetSizeRequest) (*pb.NodeGroupTargetSizeResponse, error) {
	id := req.GetId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeGroupTargetSize: missing id")
	}

	group, err := s.findGroup(ctx, id)
	if err != nil {
		return nil, err
	}

	return &pb.NodeGroupTargetSizeResponse{TargetSize: int32(group.CurrentSize)}, nil
}

// NodeGroupIncreaseSize grows a node group after the bounds, rollout and capacity checks.
func (s *Server) NodeGroupIncreaseSize(ctx context.Context, req *pb.NodeGroupIncreaseSizeRequest) (*pb.NodeGroupIncreaseSizeResponse, error) {
	if s.discoverer == nil || s.writer == nil {
		metrics().ScaleUp(ResultErroredInternal)

		return nil, status.Error(codes.Unimplemented, "autoscaler not fully configured: discoverer or writer missing")
	}

	id := req.GetId()
	delta := int(req.GetDelta())

	if id == "" || delta <= 0 {
		metrics().ScaleUp(ResultRejectedInvalid)

		return nil, status.Errorf(codes.InvalidArgument, "NodeGroupIncreaseSize: need a node group id and a positive delta, got id=%q delta=%d", id, delta)
	}

	group, err := s.findGroup(ctx, id)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			metrics().ScaleUp(ResultRejectedNotFound)
		} else {
			metrics().ScaleUp(ResultErroredInternal)
		}

		return nil, err
	}

	if group.Paused {
		metrics().ScaleUp(ResultDeferredRollout)

		return nil, status.Errorf(codes.FailedPrecondition, "node group %q has a rolling replacement in progress (target size %s); scaling deferred", id, group.RolloutTargetSize)
	}

	if group.CurrentSize+delta > group.Config.Max {
		metrics().ScaleUp(ResultRejectedBounds)

		return nil, status.Errorf(codes.ResourceExhausted, "%v: group %q current=%d delta=%d max=%d", ErrAtOrAboveMax, id, group.CurrentSize, delta, group.Config.Max)
	}

	if gateErr := s.evaluateCapacityGate(ctx, group, delta); gateErr != nil {
		return nil, gateErr
	}

	newSize, err := s.writer.IncreaseMachineCount(ctx, *group, delta)
	if err != nil {
		result, statusErr := mapWriterError(err)
		metrics().ScaleUp(result)

		return nil, statusErr
	}

	s.logger.Info("NodeGroupIncreaseSize: scaled up", zap.String("group", id), zap.Int("delta", delta), zap.Int("oldSize", group.CurrentSize), zap.Int("newSize", newSize))
	metrics().ScaleUp(ResultSucceeded)

	return &pb.NodeGroupIncreaseSizeResponse{}, nil
}

// NodeGroupDecreaseTargetSize is refused: scale-down is out of scope for the experimental autoscaler.
func (s *Server) NodeGroupDecreaseTargetSize(_ context.Context, req *pb.NodeGroupDecreaseTargetSizeRequest) (*pb.NodeGroupDecreaseTargetSizeResponse, error) {
	s.logger.Warn("NodeGroupDecreaseTargetSize called but scale-down is disabled", zap.String("group", req.GetId()), zap.Int32("delta", req.GetDelta()))

	return nil, status.Error(codes.Unimplemented, scaleDownDisabledMessage)
}

// NodeGroupDeleteNodes is refused: scale-down is out of scope for the experimental autoscaler.
func (s *Server) NodeGroupDeleteNodes(_ context.Context, req *pb.NodeGroupDeleteNodesRequest) (*pb.NodeGroupDeleteNodesResponse, error) {
	s.logger.Warn("NodeGroupDeleteNodes called but scale-down is disabled", zap.String("group", req.GetId()), zap.Int("nodes", len(req.GetNodes())))

	return nil, status.Error(codes.Unimplemented, scaleDownDisabledMessage)
}

func (s *Server) discover(ctx context.Context) ([]NodeGroup, error) {
	if s.discoverer == nil {
		return nil, status.Error(codes.Unimplemented, "autoscaler not fully configured: discoverer missing")
	}

	groups, err := s.discoverer.Discover(ctx)
	if err != nil {
		s.logger.Warn("node group discovery failed", zap.Error(err))

		return nil, status.Errorf(codes.Unavailable, "discover node groups: %v", err)
	}

	return groups, nil
}

func (s *Server) findGroup(ctx context.Context, id string) (*NodeGroup, error) {
	groups, err := s.discover(ctx)
	if err != nil {
		return nil, err
	}

	for i := range groups {
		if groups[i].ID == id {
			return &groups[i], nil
		}
	}

	return nil, status.Errorf(codes.NotFound, "node group %q not found (not opted in or no longer exists)", id)
}

func (s *Server) rememberProviderID(nodeName, providerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if providerID == "" {
		delete(s.providerIDs, nodeName)

		return
	}

	s.providerIDs[nodeName] = providerID
}

// nodeIndex maps the Kubernetes node name of every machine of this cluster to its MachineSet:
// the ClusterMachineIdentity carries the node name, the MachineSetNode with the same machine ID
// carries the MachineSet and cluster labels.
func (s *Server) nodeIndex(ctx context.Context) (map[string]string, error) {
	index := map[string]string{}

	if s.st == nil {
		return index, nil
	}

	members, err := safe.StateListAll[*omni.MachineSetNode](ctx, s.st, state.WithLabelQuery(resource.LabelEqual(omni.LabelCluster, s.cluster)))
	if err != nil {
		return nil, err
	}

	setByMachine := make(map[string]string, members.Len())

	for msn := range members.All() {
		if setID, ok := msn.Metadata().Labels().Get(omni.LabelMachineSet); ok {
			setByMachine[msn.Metadata().ID()] = setID
		}
	}

	identities, err := safe.StateListAll[*omni.ClusterMachineIdentity](ctx, s.st)
	if err != nil {
		return nil, err
	}

	for identity := range identities.All() {
		name := identity.TypedSpec().Value.Nodename
		if setID, ok := setByMachine[identity.Metadata().ID()]; ok && name != "" {
			index[name] = setID
		}
	}

	return index, nil
}

// nodenamesForMachineSet returns the Kubernetes node names of the machines in a MachineSet.
func (s *Server) nodenamesForMachineSet(ctx context.Context, setID string) ([]string, error) {
	if s.st == nil {
		return nil, nil
	}

	members, err := safe.StateListAll[*omni.MachineSetNode](ctx, s.st, state.WithLabelQuery(
		resource.LabelEqual(omni.LabelMachineSet, setID),
		resource.LabelEqual(omni.LabelCluster, s.cluster),
	))
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, members.Len())

	for msn := range members.All() {
		identity, getErr := safe.StateGetByID[*omni.ClusterMachineIdentity](ctx, s.st, msn.Metadata().ID())
		if state.IsNotFoundError(getErr) {
			continue
		}

		if getErr != nil {
			return nil, getErr
		}

		if name := identity.TypedSpec().Value.Nodename; name != "" {
			names = append(names, name)
		}
	}

	return names, nil
}

// mapWriterError maps a ScaleWriter error to a metric result and a gRPC status.
// A rollout must not map to Unavailable: Cluster Autoscaler would retry straight into it.
func mapWriterError(err error) (string, error) {
	switch {
	case errors.Is(err, ErrAtOrAboveMax):
		return ResultRejectedBounds, status.Errorf(codes.ResourceExhausted, "%v", err)
	case errors.Is(err, ErrRolloutInProgress):
		return ResultDeferredRollout, status.Errorf(codes.FailedPrecondition, "%v", err)
	default:
		return ResultErroredInternal, status.Errorf(codes.Unavailable, "increase machine count: %v", err)
	}
}

func (s *Server) evaluateCapacityGate(ctx context.Context, group *NodeGroup, delta int) error {
	if s.gate == nil {
		return nil
	}

	decision := CheckCapacity(ctx, s.gate, *group.Config, CapacityRequest{
		Nodes:         group.CapacityNodes,
		VMMemoryBytes: group.VMMemoryBytes,
		Delta:         delta,
	})

	switch decision.Outcome {
	case OutcomeDeniedHard:
		s.logger.Warn("NodeGroupIncreaseSize: capacity gate denied", zap.String("group", group.ID), zap.Int("delta", delta), zap.String("reason", decision.Reason))
		metrics().ScaleUp(ResultDeniedCapacity)
		metrics().CapacityDenied(denialReason(decision.Reason))

		return status.Errorf(codes.ResourceExhausted, "capacity gate denied: %s", decision.Reason)
	case OutcomeErrored:
		s.logger.Warn("NodeGroupIncreaseSize: capacity gate errored (fails closed)", zap.String("group", group.ID), zap.String("reason", decision.Reason))
		metrics().ScaleUp(ResultErroredInternal)
		metrics().CapacityDenied("query_failed")

		return status.Errorf(codes.Unavailable, "capacity gate query failed: %s", decision.Reason)
	case OutcomeWarnedSoft:
		s.logger.Warn("NodeGroupIncreaseSize: capacity gate soft warning, scaling anyway", zap.String("group", group.ID), zap.Int("delta", delta), zap.String("reason", decision.Reason))
	case OutcomeAllowed:
	}

	return nil
}

func denialReason(reason string) string {
	switch {
	case strings.Contains(reason, "no online Proxmox node"):
		return "no_online_node"
	case strings.Contains(reason, "fit on the free memory"):
		return "vm_does_not_fit"
	default:
		return "free_memory_low"
	}
}

func toProtoNodeGroup(g NodeGroup) *pb.NodeGroup {
	return &pb.NodeGroup{
		Id:      g.ID,
		MinSize: int32(g.Config.Min),
		MaxSize: int32(g.Config.Max),
		Debug:   fmt.Sprintf("currentSize=%d machineClass=%q capacityGate=%s paused=%t", g.CurrentSize, g.MachineClassName, g.Config.CapacityGate, g.Paused),
	}
}
