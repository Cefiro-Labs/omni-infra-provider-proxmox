// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v4"

	"github.com/siderolabs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

// MachineSetUpdateStrategy controls how changes to a MachineSet/MachineClass's
// ProviderData are applied to already-provisioned machines.
type MachineSetUpdateStrategy string

const (
	// MachineSetUpdateStrategyRolling performs a rolling replacement controlled by
	// max_surge and max_unavailable (defaults to create-before-destroy: max_surge=1, max_unavailable=0).
	MachineSetUpdateStrategyRolling MachineSetUpdateStrategy = "rolling"
	// MachineSetUpdateStrategyReplace is a backward-compatible alias for MachineSetUpdateStrategyRolling.
	MachineSetUpdateStrategyReplace MachineSetUpdateStrategy = "replace"
	// MachineSetUpdateStrategyRecreate tears down outdated machines first (up to max_unavailable,
	// or all outdated at once when max_unavailable=0) and lets Omni provision replacements.
	MachineSetUpdateStrategyRecreate MachineSetUpdateStrategy = "recreate"
	// MachineSetUpdateStrategyInPlace attempts an in-place Proxmox VM update first and falls
	// back to rolling replacement when the change requires reprovisioning.
	MachineSetUpdateStrategyInPlace MachineSetUpdateStrategy = "in-place"
	// MachineSetUpdateStrategyLive is a backward-compatible alias for MachineSetUpdateStrategyInPlace.
	MachineSetUpdateStrategyLive MachineSetUpdateStrategy = "live"
	// MachineSetUpdateStrategyOnDelete leaves existing machines untouched; only newly created
	// machines receive the updated configuration.
	MachineSetUpdateStrategyOnDelete MachineSetUpdateStrategy = "on-delete"

	rollingReplaceTargetSizeAnnotation = "proxmox.omni.siderolabs.io/rolling-replace-target-size"

	// MachineSet / MachineRequestSet annotation overrides for node rollout behavior.
	rolloutStrategyAnnotation       = "proxmox.omni.siderolabs.io/rollout-strategy"
	rolloutMaxSurgeAnnotation       = "proxmox.omni.siderolabs.io/rollout-max-surge"
	rolloutMaxUnavailableAnnotation = "proxmox.omni.siderolabs.io/rollout-max-unavailable"
	rolloutWaitForReadyAnnotation   = "proxmox.omni.siderolabs.io/rollout-wait-for-ready"
)

// ParseMachineSetUpdateStrategy validates and canonicalizes a rollout strategy value.
func ParseMachineSetUpdateStrategy(raw string) (MachineSetUpdateStrategy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "rolling", "replace":
		return MachineSetUpdateStrategyRolling, nil
	case "recreate":
		return MachineSetUpdateStrategyRecreate, nil
	case "in-place", "live":
		return MachineSetUpdateStrategyInPlace, nil
	case "on-delete", "manual":
		return MachineSetUpdateStrategyOnDelete, nil
	default:
		return "", fmt.Errorf("rollout strategy %q must be rolling, recreate, in-place, or on-delete", raw)
	}
}

// Validate checks rollout configuration fields in MachineClass ProviderData.
func (r *RolloutConfig) Validate() error {
	if r == nil {
		return nil
	}

	strategy, err := ParseMachineSetUpdateStrategy(r.Strategy)
	if err != nil {
		return fmt.Errorf("rollout.strategy: %w", err)
	}

	if r.MaxSurge != nil && *r.MaxSurge < 0 {
		return fmt.Errorf("rollout.max_surge must be nonnegative")
	}

	if r.MaxUnavailable != nil && *r.MaxUnavailable < 0 {
		return fmt.Errorf("rollout.max_unavailable must be nonnegative")
	}

	if strategy == MachineSetUpdateStrategyRolling &&
		r.MaxSurge != nil && *r.MaxSurge == 0 &&
		(r.MaxUnavailable == nil || *r.MaxUnavailable == 0) {
		return fmt.Errorf("rollout.max_surge and rollout.max_unavailable cannot both be 0 in rolling strategy")
	}

	return nil
}

type effectiveRolloutPolicy struct {
	strategy       MachineSetUpdateStrategy
	maxSurge       int
	maxUnavailable int
	waitForReady   bool
}

func resolveRolloutPolicy(
	target *setReplacementTarget,
	desiredProviderData string,
	cliDefault MachineSetUpdateStrategy,
	logger *zap.Logger,
) effectiveRolloutPolicy {
	defaultStrategy, err := ParseMachineSetUpdateStrategy(string(cliDefault))
	if err != nil {
		defaultStrategy = MachineSetUpdateStrategyRolling
	}

	policy := effectiveRolloutPolicy{
		strategy:       defaultStrategy,
		maxSurge:       1,
		maxUnavailable: 0,
		waitForReady:   true,
	}

	var maxSurgeSet, maxUnavailableSet bool

	// 1. Lowest override layer: Omni native MachineSet.Spec.UpdateStrategyConfig.Rolling.MaxParallelism.
	if target != nil && target.machineSet != nil {
		spec := target.machineSet.TypedSpec().Value
		if spec.UpdateStrategy == specs.MachineSetSpec_Rolling &&
			spec.UpdateStrategyConfig != nil &&
			spec.UpdateStrategyConfig.Rolling != nil &&
			spec.UpdateStrategyConfig.Rolling.MaxParallelism > 0 {
			policy.maxSurge = int(spec.UpdateStrategyConfig.Rolling.MaxParallelism)
			maxSurgeSet = true
		}
	}

	// 2. MachineClass ProviderData `rollout:` block.
	if strings.TrimSpace(desiredProviderData) != "" {
		var parsed Data
		if yaml.Unmarshal([]byte(desiredProviderData), &parsed) == nil && parsed.Rollout != nil {
			rc := parsed.Rollout
			if rc.Strategy != "" {
				if s, parseErr := ParseMachineSetUpdateStrategy(rc.Strategy); parseErr == nil {
					policy.strategy = s
				} else {
					logger.Warn("ignoring invalid rollout.strategy in ProviderData", zap.String("value", rc.Strategy), zap.Error(parseErr))
				}
			}

			if rc.MaxSurge != nil && *rc.MaxSurge >= 0 {
				policy.maxSurge = *rc.MaxSurge
				maxSurgeSet = true
			}

			if rc.MaxUnavailable != nil && *rc.MaxUnavailable >= 0 {
				policy.maxUnavailable = *rc.MaxUnavailable
				maxUnavailableSet = true
			}

			if rc.WaitForReady != nil {
				policy.waitForReady = *rc.WaitForReady
			}
		}
	}

	// 3. MachineRequestSet annotations (overridden by MachineSet annotations below).
	if target != nil && target.machineRequestSet != nil {
		applyRolloutAnnotations(target.machineRequestSet.Metadata(), &policy, &maxSurgeSet, &maxUnavailableSet, logger)
	}

	// 4. Highest precedence: MachineSet annotations.
	if target != nil && target.machineSet != nil {
		applyRolloutAnnotations(target.machineSet.Metadata(), &policy, &maxSurgeSet, &maxUnavailableSet, logger)
	}

	// Guard against both maxSurge and maxUnavailable being 0 in rolling mode.
	if policy.strategy == MachineSetUpdateStrategyRolling && policy.maxSurge == 0 && policy.maxUnavailable == 0 {
		if maxSurgeSet && !maxUnavailableSet {
			policy.maxUnavailable = 1
		} else {
			policy.maxSurge = 1
		}
	}

	return policy
}

func applyRolloutAnnotations(
	md *resource.Metadata,
	policy *effectiveRolloutPolicy,
	maxSurgeSet, maxUnavailableSet *bool,
	logger *zap.Logger,
) {
	if raw, ok := md.Annotations().Get(rolloutStrategyAnnotation); ok && strings.TrimSpace(raw) != "" {
		if s, err := ParseMachineSetUpdateStrategy(raw); err == nil {
			policy.strategy = s
		} else {
			logger.Warn("ignoring invalid rollout strategy annotation", zap.String("annotation", rolloutStrategyAnnotation), zap.String("value", raw), zap.Error(err))
		}
	}

	if raw, ok := md.Annotations().Get(rolloutMaxSurgeAnnotation); ok && strings.TrimSpace(raw) != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n >= 0 {
			policy.maxSurge = n
			*maxSurgeSet = true
		} else {
			logger.Warn("ignoring invalid rollout max-surge annotation", zap.String("annotation", rolloutMaxSurgeAnnotation), zap.String("value", raw))
		}
	}

	if raw, ok := md.Annotations().Get(rolloutMaxUnavailableAnnotation); ok && strings.TrimSpace(raw) != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n >= 0 {
			policy.maxUnavailable = n
			*maxUnavailableSet = true
		} else {
			logger.Warn("ignoring invalid rollout max-unavailable annotation", zap.String("annotation", rolloutMaxUnavailableAnnotation), zap.String("value", raw))
		}
	}

	if raw, ok := md.Annotations().Get(rolloutWaitForReadyAnnotation); ok && strings.TrimSpace(raw) != "" {
		if b, err := strconv.ParseBool(strings.TrimSpace(raw)); err == nil {
			policy.waitForReady = b
		} else {
			logger.Warn("ignoring invalid rollout wait-for-ready annotation", zap.String("annotation", rolloutWaitForReadyAnnotation), zap.String("value", raw))
		}
	}
}

type setReplacementTarget struct {
	machineSet        *omni.MachineSet
	machineRequestSet *omni.MachineRequestSet
	currentCount      int
	targetSize        int
	hasTarget         bool
}

func (t *setReplacementTarget) setCount(ctx context.Context, st state.State, newCount int, saveTarget *int) error {
	if t.machineSet != nil {
		_, err := safe.StateUpdateWithConflicts(ctx, st, t.machineSet.Metadata(), func(ms *omni.MachineSet) error {
			alloc := machineSetAllocation(ms)
			if alloc == nil {
				return fmt.Errorf("machine set %q has no machine allocation", ms.Metadata().ID())
			}

			alloc.MachineCount = uint32(newCount)

			if saveTarget != nil {
				ms.Metadata().Annotations().Set(rollingReplaceTargetSizeAnnotation, strconv.Itoa(*saveTarget))
			} else {
				ms.Metadata().Annotations().Delete(rollingReplaceTargetSizeAnnotation)
			}

			return nil
		}, state.WithUpdateOwner(t.machineSet.Metadata().Owner()))

		return err
	}

	if t.machineRequestSet != nil {
		_, err := safe.StateUpdateWithConflicts(ctx, st, t.machineRequestSet.Metadata(), func(mrs *omni.MachineRequestSet) error {
			mrs.TypedSpec().Value.MachineCount = int32(newCount)

			if saveTarget != nil {
				mrs.Metadata().Annotations().Set(rollingReplaceTargetSizeAnnotation, strconv.Itoa(*saveTarget))
			} else {
				mrs.Metadata().Annotations().Delete(rollingReplaceTargetSizeAnnotation)
			}

			return nil
		}, state.WithUpdateOwner(t.machineRequestSet.Metadata().Owner()))

		return err
	}

	return fmt.Errorf("no MachineSet or MachineRequestSet found to scale for rolling replacement")
}

func machineSetAllocation(ms *omni.MachineSet) *specs.MachineSetSpec_MachineAllocation {
	if ms == nil {
		return nil
	}

	if ms.TypedSpec().Value.MachineClass != nil {
		return ms.TypedSpec().Value.MachineClass
	}

	return ms.TypedSpec().Value.MachineAllocation
}

func findReplacementTarget(ctx context.Context, st state.State, setID string, reqs []*infra.MachineRequest) (*setReplacementTarget, error) {
	mrs, mrsErr := safe.StateGetByID[*omni.MachineRequestSet](ctx, st, setID)

	// Collect candidate MachineSet IDs: explicit label on MachineRequest, label on
	// MachineRequestSet, and finally setID itself.
	var msCandidates []string
	for _, req := range reqs {
		if msID, ok := req.Metadata().Labels().Get(omni.LabelMachineSet); ok && msID != "" && !slices.Contains(msCandidates, msID) {
			msCandidates = append(msCandidates, msID)
		}
	}

	if mrsErr == nil {
		if msID, ok := mrs.Metadata().Labels().Get(omni.LabelMachineSet); ok && msID != "" && !slices.Contains(msCandidates, msID) {
			msCandidates = append(msCandidates, msID)
		}
	}

	if !slices.Contains(msCandidates, setID) {
		msCandidates = append(msCandidates, setID)
	}

	for _, msID := range msCandidates {
		if ms, err := safe.StateGetByID[*omni.MachineSet](ctx, st, msID); err == nil {
			if alloc := machineSetAllocation(ms); alloc != nil {
				target := &setReplacementTarget{
					machineSet:        ms,
					machineRequestSet: mrs,
					currentCount:      int(alloc.MachineCount),
				}
				target.targetSize, target.hasTarget = readTargetSizeAnnotation(ms.Metadata(), target.currentCount)

				return target, nil
			}
		}
	}

	if mrsErr == nil {
		target := &setReplacementTarget{
			machineRequestSet: mrs,
			currentCount:      int(mrs.TypedSpec().Value.MachineCount),
		}
		target.targetSize, target.hasTarget = readTargetSizeAnnotation(mrs.Metadata(), target.currentCount)

		return target, nil
	}

	return nil, fmt.Errorf("could not load MachineSet or MachineRequestSet %q for rolling replacement: %w", setID, mrsErr)
}

// resolveSetDesiredProviderData returns the authoritative ProviderData for a set,
// checking the MachineSet's referenced MachineClass and the MachineRequestSet first
// because Omni may not overwrite ProviderData on already-provisioned MachineRequests
// when a MachineClass or MachineSet is edited.
func resolveSetDesiredProviderData(ctx context.Context, st state.State, target *setReplacementTarget, req *infra.MachineRequest) (string, string) {
	var desiredClass string

	if target != nil && target.machineSet != nil {
		if alloc := machineSetAllocation(target.machineSet); alloc != nil && alloc.Name != "" {
			desiredClass = alloc.Name
			if mc, err := safe.StateGetByID[*omni.MachineClass](ctx, st, alloc.Name); err == nil {
				if prov := mc.TypedSpec().Value.AutoProvision; prov != nil && strings.TrimSpace(prov.ProviderData) != "" {
					return prov.ProviderData, desiredClass
				}
			}
		}
	}

	if target != nil && target.machineRequestSet != nil && strings.TrimSpace(target.machineRequestSet.TypedSpec().Value.ProviderData) != "" {
		return target.machineRequestSet.TypedSpec().Value.ProviderData, desiredClass
	}

	if req != nil {
		if className, ok := req.Metadata().Labels().Get(omni.LabelMachineClassName); ok && className != "" {
			if desiredClass == "" {
				desiredClass = className
			}

			if mc, err := safe.StateGetByID[*omni.MachineClass](ctx, st, className); err == nil {
				if prov := mc.TypedSpec().Value.AutoProvision; prov != nil && strings.TrimSpace(prov.ProviderData) != "" {
					return prov.ProviderData, desiredClass
				}
			}
		}

		return req.TypedSpec().Value.ProviderData, desiredClass
	}

	return "", desiredClass
}

func readTargetSizeAnnotation(md *resource.Metadata, fallback int) (int, bool) {
	raw, ok := md.Annotations().Get(rollingReplaceTargetSizeAnnotation)
	if !ok {
		return fallback, false
	}

	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback, false
	}

	return n, true
}

type setRequestEntry struct {
	req     *infra.MachineRequest
	status  *infra.MachineRequestStatus
	machine *resources.Machine
}

// reconcileMachineRequestSet coordinates updates for a MachineRequestSet according to its
// resolved rollout policy (rolling, recreate, in-place, or on-delete).
func reconcileMachineRequestSet(
	ctx context.Context,
	st state.State,
	prov *Provisioner,
	logger *zap.Logger,
	setID string,
	reqs []*infra.MachineRequest,
	cliDefaultStrategy MachineSetUpdateStrategy,
) {
	if len(reqs) == 0 {
		return
	}

	slices.SortFunc(reqs, func(a, b *infra.MachineRequest) int {
		return cmp.Compare(a.Metadata().ID(), b.Metadata().ID())
	})

	target, targetErr := findReplacementTarget(ctx, st, setID, reqs)
	sampleDesired, _ := resolveSetDesiredProviderData(ctx, st, target, reqs[0])
	policy := resolveRolloutPolicy(target, sampleDesired, cliDefaultStrategy, logger)

	if policy.strategy == MachineSetUpdateStrategyOnDelete {
		adoptLegacySetMachines(ctx, st, logger, reqs)

		return
	}

	if policy.strategy == MachineSetUpdateStrategyInPlace {
		needsReplace := false

		for _, req := range reqs {
			if req.Metadata().Phase() != resource.PhaseRunning {
				continue
			}

			if reconcileSingleProvisionedRequest(ctx, st, prov, logger, req) {
				needsReplace = true
			}
		}

		if !needsReplace {
			return
		}

		// Fall back to rolling replacement when creation-only fields changed.
		policy.strategy = MachineSetUpdateStrategyRolling
	}

	reconcileMachineRequestSetWithPolicy(ctx, st, logger, setID, reqs, target, targetErr, policy)
}

func adoptLegacySetMachines(ctx context.Context, st state.State, logger *zap.Logger, reqs []*infra.MachineRequest) {
	for _, req := range reqs {
		if req.Metadata().Phase() != resource.PhaseRunning {
			continue
		}

		reqID := req.Metadata().ID()

		status, err := safe.StateGetByID[*infra.MachineRequestStatus](ctx, st, reqID)
		if err != nil || status.TypedSpec().Value.Stage != specs.MachineRequestStatusSpec_PROVISIONED {
			continue
		}

		machine, err := safe.StateGetByID[*resources.Machine](ctx, st, reqID)
		if err != nil || machine.TypedSpec().Value.Vmid == 0 {
			continue
		}

		if currentHash, _ := machine.Metadata().Annotations().Get(providerDataHashAnnotation); currentHash == "" {
			if _, updErr := safe.StateUpdateWithConflicts(ctx, st, machine.Metadata(), func(m *resources.Machine) error {
				recordAppliedProviderData(m, req.TypedSpec().Value.ProviderData)

				return nil
			}, state.WithUpdateOwner(machine.Metadata().Owner())); updErr != nil {
				logger.Warn("failed to record initial provider data", zap.String("requestID", reqID), zap.Error(updErr))
			}
		}
	}
}

func reconcileMachineRequestSetWithPolicy(
	ctx context.Context,
	st state.State,
	logger *zap.Logger,
	setID string,
	reqs []*infra.MachineRequest,
	target *setReplacementTarget,
	targetErr error,
	policy effectiveRolloutPolicy,
) {
	var (
		hasInFlight bool
		outdated    []setRequestEntry
		upToDate    []setRequestEntry
	)

	for _, req := range reqs {
		if req.Metadata().Phase() == resource.PhaseTearingDown {
			hasInFlight = true

			continue
		}

		reqID := req.Metadata().ID()

		status, err := safe.StateGetByID[*infra.MachineRequestStatus](ctx, st, reqID)
		if err != nil || status.TypedSpec().Value.Stage != specs.MachineRequestStatusSpec_PROVISIONED {
			hasInFlight = true

			continue
		}

		machine, err := safe.StateGetByID[*resources.Machine](ctx, st, reqID)
		if err != nil || machine.TypedSpec().Value.Vmid == 0 {
			hasInFlight = true

			continue
		}

		if policy.waitForReady && !isClusterMachineReadyIfPresent(ctx, st, logger, cmp.Or(status.TypedSpec().Value.Id, machine.TypedSpec().Value.Uuid)) {
			hasInFlight = true

			continue
		}

		desiredProviderData, desiredClass := resolveSetDesiredProviderData(ctx, st, target, req)
		desiredHash := hashProviderData(desiredProviderData)
		currentHash, _ := machine.Metadata().Annotations().Get(providerDataHashAnnotation)

		// Adopt legacy machines without replacing them on first observation.
		if currentHash == "" {
			if _, updErr := safe.StateUpdateWithConflicts(ctx, st, machine.Metadata(), func(m *resources.Machine) error {
				recordAppliedProviderData(m, req.TypedSpec().Value.ProviderData)

				return nil
			}, state.WithUpdateOwner(machine.Metadata().Owner())); updErr != nil {
				logger.Warn("failed to record initial provider data", zap.String("requestID", reqID), zap.Error(updErr))
			}

			continue
		}

		reqClass, _ := req.Metadata().Labels().Get(omni.LabelMachineClassName)
		classChanged := desiredClass != "" && reqClass != "" && reqClass != desiredClass

		entry := setRequestEntry{req: req, status: status, machine: machine}
		if currentHash != desiredHash || classChanged {
			outdated = append(outdated, entry)
		} else {
			upToDate = append(upToDate, entry)
		}
	}

	if hasInFlight {
		if len(outdated) > 0 {
			logger.Info("rollout waiting for in-flight machine provisioning or teardown",
				zap.String("machineRequestSet", setID),
				zap.String("strategy", string(policy.strategy)),
				zap.Int("outdatedCount", len(outdated)),
				zap.Int("upToDateCount", len(upToDate)),
			)
		}

		return
	}

	// Recreate or rolling with max_surge=0: tear down outdated machines first, then let Omni provision replacements.
	if policy.strategy == MachineSetUpdateStrategyRecreate || (policy.strategy == MachineSetUpdateStrategyRolling && policy.maxSurge == 0) {
		if len(outdated) == 0 {
			if target != nil && target.hasTarget {
				if err := target.setCount(ctx, st, target.targetSize, nil); err != nil {
					logger.Warn("failed to clear rollout target size annotation", zap.String("machineRequestSet", setID), zap.Error(err))
				}
			}

			return
		}

		batch := len(outdated)
		if policy.maxUnavailable > 0 {
			batch = min(policy.maxUnavailable, len(outdated))
		} else if policy.strategy == MachineSetUpdateStrategyRolling {
			batch = 1
		}

		logger.Info("rollout: deprovisioning outdated machines before provisioning replacements",
			zap.String("machineRequestSet", setID),
			zap.String("strategy", string(policy.strategy)),
			zap.Int("batch", batch),
			zap.Int("outdatedCount", len(outdated)),
		)

		for _, victim := range outdated[:batch] {
			if err := teardownOutdatedMachine(ctx, st, victim); err != nil {
				logger.Warn("failed to tear down outdated machine during rollout",
					zap.String("machineRequestSet", setID),
					zap.String("requestID", victim.req.Metadata().ID()),
					zap.Error(err),
				)
			}
		}

		return
	}

	if targetErr != nil {
		if len(outdated) > 0 {
			logger.Warn("cannot perform rolling replacement for MachineSet (ensure provider Omni account can read/update MachineSet or MachineRequestSet)",
				zap.String("machineRequestSet", setID), zap.Int("outdated", len(outdated)), zap.Error(targetErr))
		}

		return
	}

	// No outdated machines left: clean up any lingering surge annotation/count.
	if len(outdated) == 0 {
		if target.hasTarget {
			if err := target.setCount(ctx, st, target.targetSize, nil); err != nil {
				logger.Warn("failed to finalize rolling replacement target size",
					zap.String("machineRequestSet", setID), zap.Error(err))
			}
		}

		return
	}

	// Phase 1: Surge by up to min(maxSurge, len(outdated)) so Omni provisions replacement machines first.
	if !target.hasTarget || target.currentCount <= target.targetSize {
		baseSize := target.targetSize
		if !target.hasTarget {
			baseSize = target.currentCount
		}

		if baseSize <= 0 {
			return
		}

		surge := min(max(1, policy.maxSurge), len(outdated))

		logger.Info("starting rolling replacement: provisioning new machines with updated configuration",
			zap.String("machineRequestSet", setID),
			zap.Int("targetSize", baseSize),
			zap.Int("surgeSize", baseSize+surge),
			zap.Int("maxSurge", policy.maxSurge),
			zap.Int("maxUnavailable", policy.maxUnavailable),
			zap.Int("outdatedCount", len(outdated)),
		)

		if err := target.setCount(ctx, st, baseSize+surge, &baseSize); err != nil {
			logger.Warn("failed to surge MachineSet for rolling replacement",
				zap.String("machineRequestSet", setID), zap.Error(err))
		}

		return
	}

	// Phase 2: Wait until the surged count has materialized and at least one up-to-date
	// machine is provisioned and ready before tearing down outdated machines.
	if len(upToDate) == 0 || len(outdated)+len(upToDate) < target.currentCount {
		return
	}

	surgedExtra := target.currentCount - target.targetSize
	toRemove := min(surgedExtra+policy.maxUnavailable, len(outdated))
	if toRemove <= 0 {
		toRemove = 1
	}

	removed := 0

	for _, victim := range outdated[:toRemove] {
		victimID := victim.req.Metadata().ID()

		logger.Info("rolling replacement: deprovisioning outdated machine after replacement is ready",
			zap.String("machineRequestSet", setID),
			zap.String("requestID", victimID),
			zap.Int32("vmid", victim.machine.TypedSpec().Value.Vmid),
		)

		if err := teardownOutdatedMachine(ctx, st, victim); err != nil {
			logger.Warn("failed to tear down outdated machine during rolling replacement",
				zap.String("machineRequestSet", setID), zap.String("requestID", victimID), zap.Error(err))

			continue
		}

		removed++
	}

	if removed == 0 {
		return
	}

	var nextTarget *int
	if len(outdated) > removed {
		nextTarget = &target.targetSize
	}

	if err := target.setCount(ctx, st, target.targetSize, nextTarget); err != nil {
		logger.Warn("failed to restore MachineSet size after tearing down outdated machines",
			zap.String("machineRequestSet", setID), zap.Int("targetSize", target.targetSize), zap.Error(err))
	}
}

func isClusterMachineReadyIfPresent(ctx context.Context, st state.State, logger *zap.Logger, machineUUID string) bool {
	if machineUUID == "" {
		return true
	}

	cms, err := safe.StateGetByID[*omni.ClusterMachineStatus](ctx, st, machineUUID)
	if err != nil {
		if !state.IsNotFoundError(err) {
			// Do not deadlock rolling replacement when the provider's Omni service account
			// lacks read permission on ClusterMachineStatus; fall back to MachineRequestStatus.
			logger.Debug("cannot read ClusterMachineStatus; falling back to MachineRequestStatus",
				zap.String("machineUUID", machineUUID), zap.Error(err))
		}

		return true
	}

	return cms.TypedSpec().Value.Ready
}

func teardownOutdatedMachine(ctx context.Context, st state.State, entry setRequestEntry) error {
	machineUUID := cmp.Or(entry.status.TypedSpec().Value.Id, entry.machine.TypedSpec().Value.Uuid)
	if machineUUID != "" {
		if msn, err := safe.StateGetByID[*omni.MachineSetNode](ctx, st, machineUUID); err == nil {
			if _, tdErr := st.Teardown(ctx, msn.Metadata(), state.WithTeardownOwner(msn.Metadata().Owner())); tdErr == nil {
				return nil
			} else if !errors.Is(tdErr, context.Canceled) {
				// Fall through to MachineRequest teardown only if MachineSetNode teardown fails.
				if _, reqErr := st.Teardown(ctx, entry.req.Metadata(), state.WithTeardownOwner(entry.req.Metadata().Owner())); reqErr == nil {
					return nil
				}

				return tdErr
			}
		}
	}

	_, err := st.Teardown(ctx, entry.req.Metadata(), state.WithTeardownOwner(entry.req.Metadata().Owner()))

	return err
}
