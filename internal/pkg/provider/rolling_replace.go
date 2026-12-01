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

	"github.com/siderolabs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

// MachineSetUpdateStrategy controls how changes to a MachineSet/MachineClass's
// ProviderData are applied to already-provisioned machines.
type MachineSetUpdateStrategy string

const (
	// MachineSetUpdateStrategyReplace performs a create-before-destroy rolling replacement:
	// it surges +1 machine with the new ProviderData, waits until it is provisioned and ready,
	// then tears down one outdated machine and restores the target count.
	MachineSetUpdateStrategyReplace MachineSetUpdateStrategy = "replace"
	// MachineSetUpdateStrategyLive attempts an in-place Proxmox VM update first and falls
	// back to rolling replacement when the change requires reprovisioning.
	MachineSetUpdateStrategyLive MachineSetUpdateStrategy = "live"

	rollingReplaceTargetSizeAnnotation = "proxmox.omni.siderolabs.io/rolling-replace-target-size"
)

// ParseMachineSetUpdateStrategy validates a CLI strategy value.
func ParseMachineSetUpdateStrategy(raw string) (MachineSetUpdateStrategy, error) {
	switch MachineSetUpdateStrategy(raw) {
	case "", MachineSetUpdateStrategyReplace:
		return MachineSetUpdateStrategyReplace, nil
	case MachineSetUpdateStrategyLive:
		return MachineSetUpdateStrategyLive, nil
	default:
		return "", fmt.Errorf("machineset-update-strategy must be replace or live")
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

// reconcileMachineRequestSetRolling orchestrates a create-before-destroy rolling
// replacement for a single MachineRequestSet whenever its ProviderData or MachineClass changes:
//  1. Wait if any member is provisioning, not ready, or tearing down.
//  2. Surge the set size by +1 so Omni provisions a new VM with the new config.
//  3. Once the new machine is provisioned and ready, tear down one outdated machine
//     (via MachineSetNode for graceful drain when present, else MachineRequest) and
//     restore the original target size.
func reconcileMachineRequestSetRolling(
	ctx context.Context,
	st state.State,
	logger *zap.Logger,
	setID string,
	reqs []*infra.MachineRequest,
) {
	slices.SortFunc(reqs, func(a, b *infra.MachineRequest) int {
		return cmp.Compare(a.Metadata().ID(), b.Metadata().ID())
	})

	target, targetErr := findReplacementTarget(ctx, st, setID, reqs)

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

		if !isClusterMachineReadyIfPresent(ctx, st, logger, cmp.Or(status.TypedSpec().Value.Id, machine.TypedSpec().Value.Uuid)) {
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
			logger.Info("rolling replacement waiting for in-flight machine provisioning or teardown",
				zap.String("machineRequestSet", setID),
				zap.Int("outdatedCount", len(outdated)),
				zap.Int("upToDateCount", len(upToDate)),
			)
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

	// Phase 1: Surge +1 so Omni provisions a replacement machine with the new ProviderData first.
	if !target.hasTarget || target.currentCount <= target.targetSize {
		baseSize := target.targetSize
		if !target.hasTarget {
			baseSize = target.currentCount
		}

		if baseSize <= 0 {
			return
		}

		logger.Info("starting rolling replacement: provisioning new machine with updated configuration",
			zap.String("machineRequestSet", setID),
			zap.Int("targetSize", baseSize),
			zap.Int("surgeSize", baseSize+1),
			zap.Int("outdatedCount", len(outdated)),
		)

		if err := target.setCount(ctx, st, baseSize+1, &baseSize); err != nil {
			logger.Warn("failed to surge MachineSet for rolling replacement",
				zap.String("machineRequestSet", setID), zap.Error(err))
		}

		return
	}

	// Phase 2: Wait until at least one up-to-date machine is provisioned and ready
	// and the surged count has materialized before tearing down an outdated machine.
	if len(upToDate) == 0 || len(outdated)+len(upToDate) < target.currentCount {
		return
	}

	victim := outdated[0]
	victimID := victim.req.Metadata().ID()

	logger.Info("rolling replacement: deprovisioning outdated machine after replacement is ready",
		zap.String("machineRequestSet", setID),
		zap.String("requestID", victimID),
		zap.Int32("vmid", victim.machine.TypedSpec().Value.Vmid),
	)

	if err := teardownOutdatedMachine(ctx, st, victim); err != nil {
		logger.Warn("failed to tear down outdated machine during rolling replacement",
			zap.String("machineRequestSet", setID), zap.String("requestID", victimID), zap.Error(err))

		return
	}

	var nextTarget *int
	if len(outdated) > 1 {
		nextTarget = &target.targetSize
	}

	if err := target.setCount(ctx, st, target.targetSize, nextTarget); err != nil {
		logger.Warn("failed to restore MachineSet size after tearing down outdated machine",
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
