// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas (internal/cleanup),
// Copyright (c) Bear Binary, licensed under the MIT License.

package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/luthermonson/go-proxmox"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/meta"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

const (
	providerTagPrefix = "omni-provider."

	defaultCleanupInterval   = time.Hour
	defaultOrphanGracePeriod = 30 * time.Minute
	defaultISOMinAge         = 24 * time.Hour

	// recentISOUse protects an ISO the provisioner touched recently, closing the
	// window between the uploadISO step and the persisted machine spec naming it.
	recentISOUse = 6 * time.Hour
)

// talosISOName matches the boot ISOs this provider downloads: Omni's storage key
// (a hex SHA-256) plus ".iso". Other ISOs are never touched.
var talosISOName = regexp.MustCompile(`^[0-9a-f]{64}\.iso$`)

var invalidTagChars = regexp.MustCompile(`[^a-z0-9_+.-]`)

// providerOwnershipTag marks VMs created by this provider ID, so orphan cleanup
// never considers VMs of another provider (or VMs created by hand).
func providerOwnershipTag() string {
	return providerTagPrefix + invalidTagChars.ReplaceAllString(strings.ToLower(meta.ProviderID), "-")
}

// CleanupConfig configures the periodic cleanup of unused provider resources.
//
// With Interval 0 cleanup is disabled. Without the Delete flags a pass only
// reports what it would delete (logs and the omni_proxmox_cleanup_candidates metric).
type CleanupConfig struct {
	Interval          time.Duration
	OrphanGracePeriod time.Duration
	ISOMinAge         time.Duration
	DeleteStaleISOs   bool
	DeleteOrphanVMs   bool
}

type cleaner struct {
	// requests lists the provider's MachineRequests; it is the authority on which machines Omni still wants.
	requests state.State
	p        *Provisioner
	logger   *zap.Logger
	now      func() time.Time
	// orphanSince records when a VM was first seen without a MachineRequest.
	orphanSince map[string]time.Time
	cfg         CleanupConfig
}

// StartCleanup runs the cleanup loop in the background until ctx is done.
// The returned function stops the loop and waits for it.
func (p *Provisioner) StartCleanup(ctx context.Context, requests state.State, logger *zap.Logger, cfg CleanupConfig) func() {
	if cfg.Interval <= 0 {
		return func() {}
	}

	c := p.newCleaner(requests, logger, cfg)

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)

		// Let the provider settle (and the SDK resume in-flight requests) before the first pass.
		timer := time.NewTimer(min(5*time.Minute, cfg.Interval))
		defer timer.Stop()

		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		ticker := time.NewTicker(cfg.Interval)
		defer ticker.Stop()

		for {
			c.runOnce(ctx)

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}

func (p *Provisioner) newCleaner(requests state.State, logger *zap.Logger, cfg CleanupConfig) *cleaner {
	if cfg.OrphanGracePeriod <= 0 {
		cfg.OrphanGracePeriod = defaultOrphanGracePeriod
	}

	if cfg.ISOMinAge <= 0 {
		cfg.ISOMinAge = defaultISOMinAge
	}

	return &cleaner{
		p:           p,
		requests:    requests,
		logger:      logger.Named("cleanup"),
		cfg:         cfg,
		now:         time.Now,
		orphanSince: map[string]time.Time{},
	}
}

// liveState is what Omni and the provider state know about, read once per pass.
type liveState struct {
	requestIDs map[string]bool
	machineIDs map[string]bool
	vmids      map[int]bool
	isoNames   map[string]bool
}

func (c *cleaner) readLiveState(ctx context.Context) (liveState, error) {
	live := liveState{
		requestIDs: map[string]bool{},
		machineIDs: map[string]bool{},
		vmids:      map[int]bool{},
		isoNames:   map[string]bool{},
	}

	if c.p.machineState == nil || c.requests == nil {
		return live, fmt.Errorf("provider state is not available")
	}

	requests, err := safe.StateListAll[*infra.MachineRequest](ctx, c.requests,
		state.WithLabelQuery(resource.LabelEqual(omni.LabelInfraProviderID, meta.ProviderID)))
	if err != nil {
		return live, fmt.Errorf("failed to list machine requests: %w", err)
	}

	for req := range requests.All() {
		live.requestIDs[req.Metadata().ID()] = true
	}

	machines, err := safe.StateListAll[*resources.Machine](ctx, c.p.machineState)
	if err != nil {
		return live, fmt.Errorf("failed to list provider machines: %w", err)
	}

	for machine := range machines.All() {
		spec := machine.TypedSpec().Value

		live.machineIDs[machine.Metadata().ID()] = true

		if spec.Vmid != 0 {
			live.vmids[int(spec.Vmid)] = true
		}

		if spec.VolumeId != "" {
			live.isoNames[spec.VolumeId] = true
		}
	}

	return live, nil
}

func (c *cleaner) runOnce(ctx context.Context) {
	start := c.now()

	live, err := c.readLiveState(ctx)
	if err != nil {
		// Never act on a partial view: a transient Omni read failure must not look like "nothing is live".
		c.logger.Warn("skipping cleanup pass", zap.Error(err))

		return
	}

	cluster := new(proxmox.Cluster).New(c.p.proxmoxClient)

	vms, err := cluster.Resources(ctx, "vm")
	if err != nil {
		c.logger.Warn("skipping cleanup pass: cannot list cluster VMs", zap.Error(err))

		return
	}

	c.cleanupISOs(ctx, vms, live)
	c.cleanupOrphanVMs(ctx, vms, live)

	c.logger.Debug("cleanup pass complete", zap.Duration("elapsed", c.now().Sub(start)))
}

// isoReferences collects every ISO volume attached to any VM or template in the cluster,
// whoever owns it. ok is false when a VM config could not be read.
func (c *cleaner) isoReferences(ctx context.Context, vms proxmox.ClusterResources) (map[string]bool, bool) {
	refs := map[string]bool{}

	for _, vm := range vms {
		if vm == nil || vm.Type != "qemu" || vm.Node == "" {
			continue
		}

		var config map[string]any

		if err := c.p.proxmoxClient.Get(ctx, fmt.Sprintf("/nodes/%s/qemu/%d/config", vm.Node, vm.VMID), &config); err != nil {
			if isAlreadyGoneErr(err) {
				continue
			}

			c.logger.Warn("cannot read VM config to find ISO references; not deleting ISOs this pass",
				zap.Uint64("vmid", vm.VMID), zap.String("node", vm.Node), zap.Error(err))

			return nil, false
		}

		for _, value := range config {
			s, isString := value.(string)
			if !isString {
				continue
			}

			volume, _, _ := strings.Cut(s, ",")
			if strings.Contains(volume, ":iso/") {
				refs[volume] = true
			}
		}
	}

	return refs, true
}

type isoCandidate struct {
	node    string
	storage *proxmox.Storage
	volid   string
	name    string
}

func (c *cleaner) cleanupISOs(ctx context.Context, vms proxmox.ClusterResources, live liveState) {
	refs, ok := c.isoReferences(ctx, vms)
	if !ok {
		return
	}

	candidates, err := c.staleISOs(ctx, refs, live)
	if err != nil {
		c.logger.Warn("cannot list ISO storage content; skipping ISO cleanup", zap.Error(err))

		return
	}

	c.p.setCleanupCandidates("iso", len(candidates))

	for _, candidate := range candidates {
		if !c.cfg.DeleteStaleISOs {
			c.logger.Info("unused Talos ISO found (set cleanup.deleteStaleISOs to delete it)",
				zap.String("volid", candidate.volid), zap.String("node", candidate.node))

			continue
		}

		c.deleteISO(ctx, candidate)
	}
}

//nolint:gocognit,gocyclo,cyclop
func (c *cleaner) staleISOs(ctx context.Context, refs map[string]bool, live liveState) ([]isoCandidate, error) {
	nodes, err := c.p.proxmoxClient.Nodes(ctx)
	if err != nil {
		return nil, err
	}

	seenShared := map[string]bool{}
	now := c.now()

	var candidates []isoCandidate

	for _, ns := range nodes {
		if ns == nil || ns.Status != "online" {
			continue
		}

		node, err := c.p.proxmoxClient.Node(ctx, ns.Node)
		if err != nil {
			return nil, err
		}

		storages, err := node.Storages(ctx)
		if err != nil {
			return nil, err
		}

		for _, storage := range storages {
			if !storageSupports(storage, "iso") || storage.Name == "" {
				continue
			}

			if storage.Shared == 1 {
				if seenShared[storage.Name] {
					continue
				}

				seenShared[storage.Name] = true
			}

			var content []*proxmox.StorageContent
			if err = c.p.proxmoxClient.Get(ctx, fmt.Sprintf("/nodes/%s/storage/%s/content?content=iso", node.Name, storage.Name), &content); err != nil {
				return nil, err
			}

			for _, item := range content {
				if item == nil {
					continue
				}

				_, name, found := strings.Cut(item.Volid, ":iso/")
				if !found || !talosISOName.MatchString(name) || refs[item.Volid] || live.isoNames[name] || c.p.isoRecentlyUsed(name, now) {
					continue
				}

				// Fresh downloads may belong to a request another provider is still provisioning.
				if created := time.Unix(int64(item.Ctime), 0); item.Ctime == 0 || now.Sub(created) < c.cfg.ISOMinAge {
					continue
				}

				candidates = append(candidates, isoCandidate{node: node.Name, storage: storage, volid: item.Volid, name: name})
			}
		}
	}

	return candidates, nil
}

func (c *cleaner) deleteISO(ctx context.Context, candidate isoCandidate) {
	// Hold the same lock the uploadISO step takes for this ISO, and re-check
	// that no machine picked it up since the pass started.
	scope := candidate.node + "-" + candidate.storage.Name
	if candidate.storage.Shared == 1 {
		scope = candidate.storage.Name
	}

	unlock := c.p.lockISOUpload(scope + "-" + candidate.name)
	defer unlock()

	live, err := c.readLiveState(ctx)
	if err != nil || live.isoNames[candidate.name] || c.p.isoRecentlyUsed(candidate.name, c.now()) {
		return
	}

	task, err := candidate.storage.DeleteContent(ctx, candidate.volid)
	if err == nil {
		err = c.p.waitForTaskToFinish(ctx, task)
	}

	if err != nil {
		c.logger.Warn("failed to delete unused Talos ISO", zap.String("volid", candidate.volid), zap.Error(err))

		return
	}

	c.p.recordCleanupDeletion("iso")
	c.logger.Info("deleted unused Talos ISO", zap.String("volid", candidate.volid), zap.String("node", candidate.node))
}

// isOrphanVM reports whether a VM is owned by this provider and no longer backed by a
// MachineRequest or provider machine.
func isOrphanVM(vm *proxmox.ClusterResource, live liveState, ownerTag string) bool {
	if vm == nil || vm.Type != "qemu" || vm.Template != 0 || !hasClusterTag(vm.Tags, ownerTag) {
		return false
	}

	return !live.requestIDs[vm.Name] && !live.machineIDs[vm.Name] && !live.vmids[int(vm.VMID)]
}

func (c *cleaner) cleanupOrphanVMs(ctx context.Context, vms proxmox.ClusterResources, live liveState) {
	ownerTag := providerOwnershipTag()
	now := c.now()
	seen := map[string]bool{}

	var count int

	for _, vm := range vms {
		if !isOrphanVM(vm, live, ownerTag) {
			continue
		}

		key := fmt.Sprintf("%s/%d", vm.Name, vm.VMID)
		seen[key] = true
		count++

		since, ok := c.orphanSince[key]
		if !ok {
			c.orphanSince[key] = now

			c.logger.Info("VM has no MachineRequest; it will be reported again after the grace period",
				zap.Uint64("vmid", vm.VMID), zap.String("name", vm.Name), zap.String("node", vm.Node),
				zap.Duration("grace_period", c.cfg.OrphanGracePeriod))

			continue
		}

		if now.Sub(since) < c.cfg.OrphanGracePeriod {
			continue
		}

		if !c.cfg.DeleteOrphanVMs {
			c.logger.Warn("orphan VM found (set cleanup.deleteOrphanVMs to delete it)",
				zap.Uint64("vmid", vm.VMID), zap.String("name", vm.Name), zap.String("node", vm.Node),
				zap.Duration("orphan_for", now.Sub(since).Round(time.Second)))

			continue
		}

		if err := c.deleteOrphanVM(ctx, vm); err != nil {
			c.logger.Warn("failed to delete orphan VM", zap.Uint64("vmid", vm.VMID), zap.String("node", vm.Node), zap.Error(err))

			continue
		}

		delete(c.orphanSince, key)
	}

	for key := range c.orphanSince {
		if !seen[key] {
			delete(c.orphanSince, key)
		}
	}

	c.p.setCleanupCandidates("vm", count)
}

func (c *cleaner) deleteOrphanVM(ctx context.Context, res *proxmox.ClusterResource) error {
	// Re-check right before deleting: a MachineRequest may have appeared since the pass started.
	live, err := c.readLiveState(ctx)
	if err != nil {
		return err
	}

	if !isOrphanVM(res, live, providerOwnershipTag()) {
		return nil
	}

	vm, err := c.p.getVM(ctx, res.Node, int32(res.VMID)) //nolint:gosec // VMIDs fit in int32
	if err != nil {
		if isAlreadyGoneErr(err) {
			return nil
		}

		return err
	}

	if vm.VirtualMachineConfig == nil || bool(vm.VirtualMachineConfig.Template) || !vm.HasTag(providerOwnershipTag()) && !hasClusterTag(vm.VirtualMachineConfig.Tags, providerOwnershipTag()) {
		return fmt.Errorf("VM %d no longer carries the provider ownership tag; leaving it alone", res.VMID)
	}

	if bool(vm.VirtualMachineConfig.Protection) {
		task, cfgErr := vm.Config(ctx, proxmox.VirtualMachineOption{Name: "protection", Value: 0})
		if cfgErr == nil {
			cfgErr = c.p.waitForTaskToFinish(ctx, task)
		}

		if cfgErr != nil {
			return fmt.Errorf("failed to clear protection: %w", cfgErr)
		}
	}

	if !vm.IsStopped() {
		task, stopErr := vm.Stop(ctx)
		if stopErr == nil {
			stopErr = c.p.waitForTaskToFinish(ctx, task)
		}

		if stopErr != nil {
			return fmt.Errorf("failed to stop: %w", stopErr)
		}
	}

	c.p.cleanupVMCloudInitISO(ctx, c.logger, vm)

	path := fmt.Sprintf("/nodes/%s/qemu/%d", vm.Node, vm.VMID)

	var upid proxmox.UPID

	// purge also drops the VM from HA, replication and backup job configurations.
	if err = c.p.proxmoxClient.DeleteWithParams(ctx, path, &proxmox.VirtualMachineDeleteOptions{Purge: true, DestroyUnreferencedDisks: true}, &upid); err != nil {
		return fmt.Errorf("DELETE %s: %w", path, err)
	}

	if upid != "" {
		if err = c.p.waitForTaskToFinish(ctx, proxmox.NewTask(upid, c.p.proxmoxClient)); err != nil {
			return err
		}
	}

	c.p.recordCleanupDeletion("vm")
	c.logger.Info("deleted orphan VM and its disks", zap.Uint64("vmid", res.VMID), zap.String("name", res.Name), zap.String("node", vm.Node))

	return nil
}

// isoUseTracker remembers when the provisioner last used each Talos ISO.
type isoUseTracker struct {
	used map[string]time.Time
	mu   sync.Mutex
}

func (p *Provisioner) markISOUsed(name string) {
	p.isoUse.mu.Lock()
	defer p.isoUse.mu.Unlock()

	if p.isoUse.used == nil {
		p.isoUse.used = map[string]time.Time{}
	}

	p.isoUse.used[name] = time.Now()
}

func (p *Provisioner) isoRecentlyUsed(name string, now time.Time) bool {
	p.isoUse.mu.Lock()
	defer p.isoUse.mu.Unlock()

	for n, at := range p.isoUse.used {
		if now.Sub(at) > recentISOUse {
			delete(p.isoUse.used, n)
		}
	}

	_, ok := p.isoUse.used[name]

	return ok
}

func (p *Provisioner) setCleanupCandidates(kind string, n int) {
	if p.metrics != nil {
		p.metrics.CleanupCandidates.WithLabelValues(kind).Set(float64(n))
	}
}

func (p *Provisioner) recordCleanupDeletion(kind string) {
	if p.metrics != nil {
		p.metrics.CleanupDeleted.WithLabelValues(kind).Inc()
	}
}
