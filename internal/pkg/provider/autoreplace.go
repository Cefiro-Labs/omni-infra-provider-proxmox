// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas (MAX_ERROR_RECOVERIES in internal/provisioner),
// Copyright (c) Bear Binary, licensed under the MIT License.

package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/luthermonson/go-proxmox"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/meta"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

const (
	defaultAutoReplaceInterval      = time.Minute
	defaultAutoReplaceMaxRecoveries = 3
	// healthyResetAfter is how long a VM must keep running after a recovery
	// before its failure count is forgotten. Without it, a VM that crashes
	// minutes after every start would be restarted forever and never replaced.
	healthyResetAfter = 15 * time.Minute
)

// AutoReplaceConfig configures automatic recovery of provisioned VMs that stopped or disappeared.
type AutoReplaceConfig struct {
	// Interval between checks; 0 disables automatic recovery.
	Interval time.Duration
	// MaxRecoveries is how many times a stopped VM is started again before the
	// machine is replaced. A VM deleted outside Omni is replaced once it has been
	// seen missing this many times in a row. Negative values disable replacement
	// (stopped VMs are still started).
	MaxRecoveries int
}

// AutoReplaceStates are the Omni states the recovery loop works with.
type AutoReplaceStates struct {
	// Provider is the provider's own state (infra provider key).
	Provider state.State
	// Cluster is an Omni state with at least the Operator role, needed to replace a
	// machine by tearing down its MachineSetNode. Without it, VMs are only started again.
	Cluster state.State
}

type vmFailure struct {
	lastFailure time.Time
	count       int
	// stoppedSeen is set when the VM was first seen stopped; recovery waits for a
	// second observation so a VM briefly stopped by an in-place update is left alone.
	stoppedSeen bool
}

type autoReplacer struct {
	sts      AutoReplaceStates
	p        *Provisioner
	logger   *zap.Logger
	now      func() time.Time
	failures map[string]*vmFailure
	cfg      AutoReplaceConfig
}

// StartAutoReplace runs the recovery loop until ctx is done. The returned function stops it.
func (p *Provisioner) StartAutoReplace(ctx context.Context, sts AutoReplaceStates, logger *zap.Logger, cfg AutoReplaceConfig) func() {
	if cfg.Interval <= 0 || sts.Provider == nil {
		return func() {}
	}

	r := p.newAutoReplacer(sts, logger, cfg)

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)

		ticker := time.NewTicker(cfg.Interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := r.runOnce(ctx); err != nil && ctx.Err() == nil {
					r.logger.Warn("VM recovery check failed", zap.Error(err))
				}
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}

func (p *Provisioner) newAutoReplacer(sts AutoReplaceStates, logger *zap.Logger, cfg AutoReplaceConfig) *autoReplacer {
	if cfg.MaxRecoveries == 0 {
		cfg.MaxRecoveries = defaultAutoReplaceMaxRecoveries
	}

	return &autoReplacer{
		p:        p,
		sts:      sts,
		logger:   logger.Named("auto-replace"),
		cfg:      cfg,
		now:      time.Now,
		failures: map[string]*vmFailure{},
	}
}

func (r *autoReplacer) runOnce(ctx context.Context) error {
	requests, err := safe.StateListAll[*infra.MachineRequest](ctx, r.sts.Provider,
		state.WithLabelQuery(resource.LabelEqual(omni.LabelInfraProviderID, meta.ProviderID)))
	if err != nil {
		return fmt.Errorf("failed to list machine requests: %w", err)
	}

	nodes, err := r.p.proxmoxClient.Nodes(ctx)
	if err != nil {
		return fmt.Errorf("failed to list nodes: %w", err)
	}

	online := map[string]bool{}

	for _, n := range nodes {
		if n != nil && n.Status == "online" {
			online[n.Node] = true
		}
	}

	vms, err := new(proxmox.Cluster).New(r.p.proxmoxClient).Resources(ctx, "vm")
	if err != nil {
		return fmt.Errorf("failed to list cluster VMs: %w", err)
	}

	byVMID := make(map[uint64]*proxmox.ClusterResource, len(vms))

	for _, vm := range vms {
		if vm != nil && vm.Type == "qemu" {
			byVMID[vm.VMID] = vm
		}
	}

	// Sets with a member that is not settled are left alone: a rollout, scale-down or an
	// earlier replacement is in progress, and replacing another member could drop capacity
	// (or etcd quorum) further.
	busySets := map[string]bool{}
	seen := map[string]bool{}

	var candidates []setRequestEntry

	for req := range requests.All() {
		setID, _ := req.Metadata().Labels().Get(omni.LabelMachineRequestSet)

		entry, ok := r.provisionedEntry(ctx, req)
		if !ok {
			if setID != "" {
				busySets[setID] = true
			}

			continue
		}

		seen[req.Metadata().ID()] = true

		candidates = append(candidates, entry)
	}

	for id := range r.failures {
		if !seen[id] {
			delete(r.failures, id)
		}
	}

	replacedSets := map[string]bool{}

	for _, entry := range candidates {
		setID, _ := entry.req.Metadata().Labels().Get(omni.LabelMachineRequestSet)

		if r.checkMachine(ctx, entry, byVMID, online, setID == "" || busySets[setID] || replacedSets[setID]) && setID != "" {
			replacedSets[setID] = true
		}
	}

	return nil
}

// provisionedEntry returns the request's status and machine when it is fully provisioned and settled.
func (r *autoReplacer) provisionedEntry(ctx context.Context, req *infra.MachineRequest) (setRequestEntry, bool) {
	if req.Metadata().Phase() != resource.PhaseRunning {
		return setRequestEntry{}, false
	}

	status, err := safe.StateGetByID[*infra.MachineRequestStatus](ctx, r.sts.Provider, req.Metadata().ID())
	if err != nil || status.TypedSpec().Value.Stage != specs.MachineRequestStatusSpec_PROVISIONED {
		return setRequestEntry{}, false
	}

	machine, err := safe.StateGetByID[*resources.Machine](ctx, r.sts.Provider, req.Metadata().ID())
	if err != nil {
		return setRequestEntry{}, false
	}

	spec := machine.TypedSpec().Value
	if spec.Vmid == 0 || spec.Node == "" || spec.Failure != "" || spec.Uuid == "" {
		return setRequestEntry{}, false
	}

	return setRequestEntry{req: req, status: status, machine: machine}, true
}

// checkMachine recovers one machine and reports whether it requested a replacement.
// replaceBlocked prevents a replacement (standalone request or busy set); the VM may still be started.
//
//nolint:gocyclo,cyclop
func (r *autoReplacer) checkMachine(ctx context.Context, entry setRequestEntry, byVMID map[uint64]*proxmox.ClusterResource, online map[string]bool, replaceBlocked bool) bool {
	id := entry.req.Metadata().ID()
	spec := entry.machine.TypedSpec().Value
	logger := r.logger.With(zap.String("machine_request", id), zap.Int32("vmid", spec.Vmid))

	// Proxmox HA owns recovery of HA-managed VMs.
	if spec.HaRegistered {
		delete(r.failures, id)

		return false
	}

	// Another worker (in-place update, deprovision) is changing this machine.
	unlock, locked := r.p.tryLockMachine(id)
	if !locked {
		return false
	}
	defer unlock()

	now := r.now()
	vm, exists := byVMID[uint64(spec.Vmid)] //nolint:gosec // VMIDs are positive

	failure := r.failures[id]

	switch {
	case exists && !online[vm.Node]:
		// The node is down: the VM may come back with it (or be moved by an operator).
		return false
	case !exists && !online[spec.Node]:
		return false
	case exists && vm.Status == "running":
		if failure != nil && now.Sub(failure.lastFailure) >= healthyResetAfter {
			logger.Info("VM has been running steadily again; forgetting earlier failures", zap.Int("failures", failure.count))
			delete(r.failures, id)
		} else if failure != nil {
			failure.stoppedSeen = false
		}

		return false
	case exists && vm.Status != "stopped":
		// Transitional or unknown state: look again next time.
		return false
	}

	if failure == nil {
		failure = &vmFailure{}
		r.failures[id] = failure
	}

	if exists && !failure.stoppedSeen {
		failure.stoppedSeen = true

		logger.Info("provisioned VM is stopped; it will be started if it is still stopped at the next check")

		return false
	}

	failure.stoppedSeen = false
	failure.count++
	failure.lastFailure = now

	if r.cfg.MaxRecoveries < 0 || failure.count <= r.cfg.MaxRecoveries {
		if !exists {
			logger.Warn("VM of a provisioned machine is missing from Proxmox",
				zap.String("node", spec.Node), zap.Int("checks", failure.count), zap.Int("max_recoveries", r.cfg.MaxRecoveries))

			return false
		}

		r.startVM(ctx, logger, entry, failure.count)

		return false
	}

	if replaceBlocked {
		logger.Warn("VM keeps failing but cannot be replaced now (standalone machine request, or its MachineSet is busy)",
			zap.Int("failures", failure.count))

		return false
	}

	if r.sts.Cluster == nil {
		logger.Error("VM keeps failing; set --omni-rollout-service-account-key so the provider can replace it",
			zap.Int("failures", failure.count))

		return false
	}

	reason := "stopped"
	if !exists {
		reason = "missing"
	}

	logger.Error("VM exceeded the maximum number of recoveries; replacing the machine",
		zap.Int("failures", failure.count), zap.Int("max_recoveries", r.cfg.MaxRecoveries), zap.String("reason", reason))

	if err := teardownMachineSetNode(ctx, r.sts.Cluster, entry); err != nil {
		logger.Error("failed to replace machine", zap.Error(err))

		return false
	}

	if r.p.metrics != nil {
		r.p.metrics.AutoReplacements.WithLabelValues(reason).Inc()
	}

	delete(r.failures, id)

	return true
}

func (r *autoReplacer) startVM(ctx context.Context, logger *zap.Logger, entry setRequestEntry, attempt int) {
	spec := entry.machine.TypedSpec().Value

	vm, err := r.p.getVM(ctx, spec.Node, spec.Vmid)
	if err != nil {
		logger.Warn("cannot read stopped VM", zap.Error(err))

		return
	}

	if err = verifyVMIdentity(vm, entry.machine, false); err != nil {
		logger.Warn("not starting VM", zap.Error(err))

		return
	}

	if !vm.IsStopped() {
		return
	}

	logger.Warn("starting stopped VM of a provisioned machine",
		zap.Int("attempt", attempt), zap.Int("max_recoveries", r.cfg.MaxRecoveries))

	task, err := vm.Start(ctx)
	if err == nil {
		err = r.p.waitForTaskToFinish(ctx, task)
	}

	if err != nil {
		logger.Warn("failed to start VM", zap.Error(explainStartFailure(err, spec.Node, spec.Vmid, vm.MaxMem/mib)))
	}
}
