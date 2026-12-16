// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

// rolloutStates separates the two Omni identities a rollout needs.
//
// The infra provider key can only see MachineRequests, MachineRequestStatuses and the
// provider's own namespace. MachineSets, MachineClasses, MachineRequestSets, MachineSetNodes
// and ClusterMachineStatuses require at least the Operator role.
type rolloutStates struct {
	provider state.State
	cluster  state.State
}

var rolloutPermissionWarning sync.Once

func isPermissionDenied(err error) bool {
	if err == nil {
		return false
	}

	if st, ok := status.FromError(err); ok && st.Code() == codes.PermissionDenied {
		return true
	}

	return strings.Contains(err.Error(), "PermissionDenied")
}

func warnRolloutPermissions(logger *zap.Logger, setID string, err error) {
	rolloutPermissionWarning.Do(func() {
		logger.Error("MachineSet rollouts are disabled: the Omni credential cannot read MachineSets/MachineClasses/MachineRequestSets. "+
			"Infra provider keys never have this access; set --omni-rollout-service-account-key (OMNI_ROLLOUT_SERVICE_ACCOUNT_KEY) "+
			"to a service account key with the Operator role",
			zap.String("machineRequestSet", setID), zap.Error(err))
	})
}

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
	// MachineSetUpdateStrategyInPlace applies changes to running VMs. A change that requires
	// reprovisioning is rejected and the VM is left untouched, unless rollout.in_place_fallback
	// is "rolling", in which case the machine is replaced with a rolling replacement.
	MachineSetUpdateStrategyInPlace MachineSetUpdateStrategy = "in-place"
	// MachineSetUpdateStrategyLive is a backward-compatible alias for MachineSetUpdateStrategyInPlace.
	MachineSetUpdateStrategyLive MachineSetUpdateStrategy = "live"
	// MachineSetUpdateStrategyOnDelete leaves existing machines untouched; only newly created
	// machines receive the updated configuration.
	MachineSetUpdateStrategyOnDelete MachineSetUpdateStrategy = "on-delete"

	rollingReplaceTargetSizeAnnotation = "proxmox.omni.siderolabs.io/rolling-replace-target-size"
	// rollingReplaceExpectedSizeAnnotation records the machine count the provider itself set during
	// a rolling replacement. Any other count means someone else resized the set meanwhile.
	rollingReplaceExpectedSizeAnnotation = "proxmox.omni.siderolabs.io/rolling-replace-expected-size"

	// MachineSet / MachineRequestSet annotation overrides for node rollout behavior.
	rolloutStrategyAnnotation        = "proxmox.omni.siderolabs.io/rollout-strategy"
	rolloutMaxSurgeAnnotation        = "proxmox.omni.siderolabs.io/rollout-max-surge"
	rolloutMaxUnavailableAnnotation  = "proxmox.omni.siderolabs.io/rollout-max-unavailable"
	rolloutInPlaceFallbackAnnotation = "proxmox.omni.siderolabs.io/rollout-in-place-fallback"
	rolloutWaitForReadyAnnotation    = "proxmox.omni.siderolabs.io/rollout-wait-for-ready"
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

	if _, err := parseInPlaceFallback(r.InPlaceFallback); err != nil {
		return fmt.Errorf("rollout.in_place_fallback: %w", err)
	}

	if strategy == MachineSetUpdateStrategyRolling &&
		r.MaxSurge != nil && *r.MaxSurge == 0 &&
		(r.MaxUnavailable == nil || *r.MaxUnavailable == 0) {
		return fmt.Errorf("rollout.max_surge and rollout.max_unavailable cannot both be 0 in rolling strategy")
	}

	return nil
}

// parseInPlaceFallback reports whether the in-place strategy may fall back to a rolling
// replacement for changes that cannot be applied to a running VM.
func parseInPlaceFallback(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none":
		return false, nil
	case "rolling":
		return true, nil
	default:
		return false, fmt.Errorf("%q must be none or rolling", raw)
	}
}

type effectiveRolloutPolicy struct {
	strategy        MachineSetUpdateStrategy
	maxSurge        int
	maxUnavailable  int
	waitForReady    bool
	inPlaceFallback bool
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

			if fallback, parseErr := parseInPlaceFallback(rc.InPlaceFallback); parseErr == nil {
				policy.inPlaceFallback = fallback
			} else {
				logger.Warn("ignoring invalid rollout.in_place_fallback in ProviderData", zap.String("value", rc.InPlaceFallback), zap.Error(parseErr))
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

// guardRolloutPolicy prevents rollouts that would destroy a cluster or cannot work.
//
// Tearing down control plane nodes before their replacements exist can remove the last etcd
// member (a single-node control plane would lose its etcd data), so control plane sets always
// create replacements first.
func guardRolloutPolicy(target *setReplacementTarget, policy effectiveRolloutPolicy, logger *zap.Logger, setID string) effectiveRolloutPolicy {
	if target == nil || target.machineSet == nil {
		return policy
	}

	if _, isControlPlane := target.machineSet.Metadata().Labels().Get(omni.LabelControlPlaneRole); !isControlPlane {
		return policy
	}

	if policy.strategy == MachineSetUpdateStrategyRecreate || (policy.strategy == MachineSetUpdateStrategyRolling && policy.maxSurge == 0) {
		logger.Warn("control plane MachineSets are always rolled out by creating replacements first; ignoring recreate / max_surge=0",
			zap.String("machineRequestSet", setID), zap.String("strategy", string(policy.strategy)))

		policy.strategy = MachineSetUpdateStrategyRolling
		policy.maxSurge = 1
		policy.maxUnavailable = 0
	}

	policy.waitForReady = true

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

	if raw, ok := md.Annotations().Get(rolloutInPlaceFallbackAnnotation); ok && strings.TrimSpace(raw) != "" {
		if fallback, err := parseInPlaceFallback(raw); err == nil {
			policy.inPlaceFallback = fallback
		} else {
			logger.Warn("ignoring invalid rollout in-place-fallback annotation", zap.String("annotation", rolloutInPlaceFallbackAnnotation), zap.String("value", raw))
		}
	}
}

type setReplacementTarget struct {
	machineSet        *omni.MachineSet
	machineRequestSet *omni.MachineRequestSet
	currentCount      int
	targetSize        int
	hasTarget         bool
	// resizedByOthers is set when the machine count is not the one the provider set during its
	// rolling replacement: the user (or another tool) resized the set, which wins over the rollout.
	resizedByOthers bool
}

// detectExternalResize marks a rollout whose MachineSet was resized by someone else.
func (t *setReplacementTarget) detectExternalResize(md *resource.Metadata) {
	if !t.hasTarget {
		return
	}

	if raw, ok := md.Annotations().Get(rollingReplaceExpectedSizeAnnotation); ok {
		if expected, err := strconv.Atoi(raw); err == nil {
			t.resizedByOthers = t.currentCount != expected

			return
		}
	}

	// Rollouts started before the expected size was recorded: the provider only ever sets the
	// count to the target size or above it (surge), so a smaller count was set by someone else.
	t.resizedByOthers = t.currentCount < t.targetSize
}

// abandon drops the rollout annotations without touching the machine count.
func (t *setReplacementTarget) abandon(ctx context.Context, st state.State) error {
	clearAnnotations := func(md *resource.Metadata) {
		md.Annotations().Delete(rollingReplaceTargetSizeAnnotation)
		md.Annotations().Delete(rollingReplaceExpectedSizeAnnotation)
	}

	var err error

	if t.machineSet != nil {
		_, err = safe.StateUpdateWithConflicts(ctx, st, t.machineSet.Metadata(), func(ms *omni.MachineSet) error {
			clearAnnotations(ms.Metadata())

			return nil
		}, state.WithUpdateOwner(t.machineSet.Metadata().Owner()))
	} else if t.machineRequestSet != nil {
		_, err = safe.StateUpdateWithConflicts(ctx, st, t.machineRequestSet.Metadata(), func(mrs *omni.MachineRequestSet) error {
			clearAnnotations(mrs.Metadata())

			return nil
		}, state.WithUpdateOwner(t.machineRequestSet.Metadata().Owner()))
	}

	if err != nil {
		return err
	}

	t.hasTarget = false
	t.targetSize = t.currentCount
	t.resizedByOthers = false

	return nil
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
				ms.Metadata().Annotations().Set(rollingReplaceExpectedSizeAnnotation, strconv.Itoa(newCount))
			} else {
				ms.Metadata().Annotations().Delete(rollingReplaceTargetSizeAnnotation)
				ms.Metadata().Annotations().Delete(rollingReplaceExpectedSizeAnnotation)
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
				mrs.Metadata().Annotations().Set(rollingReplaceExpectedSizeAnnotation, strconv.Itoa(newCount))
			} else {
				mrs.Metadata().Annotations().Delete(rollingReplaceTargetSizeAnnotation)
				mrs.Metadata().Annotations().Delete(rollingReplaceExpectedSizeAnnotation)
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
				target.detectExternalResize(ms.Metadata())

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
		target.detectExternalResize(mrs.Metadata())

		return target, nil
	}

	return nil, fmt.Errorf("could not load MachineSet or MachineRequestSet %q for rolling replacement: %w", setID, mrsErr)
}

// resolveSetDesiredProviderData returns the authoritative ProviderData for a set.
//
// Omni copies the MachineClass ProviderData into the MachineRequestSet and creates every new
// MachineRequest from it, but it never rewrites ProviderData on existing MachineRequests. The
// MachineRequestSet is therefore checked first: it is exactly what a replacement will receive.
func resolveSetDesiredProviderData(ctx context.Context, st state.State, target *setReplacementTarget, req *infra.MachineRequest) (string, string) {
	var desiredClass string

	if target != nil && target.machineSet != nil {
		if alloc := machineSetAllocation(target.machineSet); alloc != nil {
			desiredClass = alloc.Name
		}
	}

	if target != nil && target.machineRequestSet != nil && strings.TrimSpace(target.machineRequestSet.TypedSpec().Value.ProviderData) != "" {
		return target.machineRequestSet.TypedSpec().Value.ProviderData, desiredClass
	}

	if desiredClass != "" {
		if mc, err := safe.StateGetByID[*omni.MachineClass](ctx, st, desiredClass); err == nil {
			if prov := mc.TypedSpec().Value.AutoProvision; prov != nil && strings.TrimSpace(prov.ProviderData) != "" {
				return prov.ProviderData, desiredClass
			}
		}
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
	sts rolloutStates,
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

	target, targetErr := findReplacementTarget(ctx, sts.cluster, setID, reqs)
	if targetErr != nil {
		// Without the MachineSet / MachineRequestSet the desired configuration is unknown:
		// Omni never rewrites ProviderData on existing MachineRequests, so comparing against
		// the request would always report "up to date" and silently do nothing.
		if isPermissionDenied(targetErr) {
			warnRolloutPermissions(logger, setID, targetErr)
		} else {
			logger.Warn("cannot load MachineSet/MachineRequestSet for rollout", zap.String("machineRequestSet", setID), zap.Error(targetErr))
		}

		adoptLegacySetMachines(ctx, sts.provider, logger, reqs)

		return
	}

	if target.resizedByOthers {
		// Restoring the rollout's size would undo the user's scale up or down (a scale to 0 would
		// never finish). Give up the rollout; outdated machines are handled again from the new size.
		logger.Info("machine set was resized during a rolling replacement; abandoning the rollout and keeping the new size",
			zap.String("machineRequestSet", setID),
			zap.Int("machineCount", target.currentCount),
			zap.Int("rolloutTargetSize", target.targetSize),
		)

		if err := target.abandon(ctx, sts.cluster); err != nil {
			logger.Warn("failed to clear rollout annotations", zap.String("machineRequestSet", setID), zap.Error(err))

			return
		}
	}

	sampleDesired, _ := resolveSetDesiredProviderData(ctx, sts.cluster, target, reqs[0])
	policy := resolveRolloutPolicy(target, sampleDesired, cliDefaultStrategy, logger)

	if policy.strategy == MachineSetUpdateStrategyOnDelete {
		adoptLegacySetMachines(ctx, sts.provider, logger, reqs)

		return
	}

	policy = guardRolloutPolicy(target, policy, logger, setID)

	if policy.strategy == MachineSetUpdateStrategyInPlace {
		needsReplace := false

		for _, req := range reqs {
			if req.Metadata().Phase() != resource.PhaseRunning {
				continue
			}

			desired, _ := resolveSetDesiredProviderData(ctx, sts.cluster, target, req)

			if reconcileSingleProvisionedRequest(ctx, sts.provider, prov, logger, req, desired) {
				needsReplace = true
			}
		}

		if !needsReplace {
			return
		}

		// A change that cannot be applied in place never replaces machines unless the user
		// opted into it: choosing in-place usually means the nodes must not be recreated.
		if !policy.inPlaceFallback {
			logOncePerChange(logger, "in-place:"+setID, hashProviderData(sampleDesired),
				"in-place rollout rejected a change that requires reprovisioning; existing VMs were left unchanged "+
					"(revert the change, or set rollout.in_place_fallback: rolling to replace the machines)",
				zap.String("machineRequestSet", setID))

			return
		}

		// Fall back to rolling replacement when creation-only fields changed.
		policy.strategy = MachineSetUpdateStrategyRolling
	}

	reconcileMachineRequestSetWithPolicy(ctx, sts, logger, setID, reqs, target, policy)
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
	sts rolloutStates,
	logger *zap.Logger,
	setID string,
	reqs []*infra.MachineRequest,
	target *setReplacementTarget,
	policy effectiveRolloutPolicy,
) {
	st, cst := sts.provider, sts.cluster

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

		machineUUID := cmp.Or(status.TypedSpec().Value.Id, machine.TypedSpec().Value.Uuid)

		// A machine whose MachineSetNode is gone or tearing down is already leaving the set
		// (a previous rollout step or a scale down); wait for Omni to finish removing it.
		if leaving, err := machineIsLeavingSet(ctx, cst, machineUUID); err != nil || leaving {
			hasInFlight = true

			continue
		}

		if policy.waitForReady && !isClusterMachineReady(ctx, cst, logger, machineUUID) {
			hasInFlight = true

			continue
		}

		desiredProviderData, desiredClass := resolveSetDesiredProviderData(ctx, cst, target, req)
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

	// More machines than requested: Omni is scaling the set down and picks which nodes go.
	// Replacing machines now would fight it, or delete requests whose nodes are still draining.
	if len(outdated)+len(upToDate) > target.currentCount {
		if len(outdated) > 0 {
			logger.Info("rollout waiting for the machine set scale down to finish",
				zap.String("machineRequestSet", setID),
				zap.Int("machineCount", target.currentCount),
				zap.Int("machines", len(outdated)+len(upToDate)),
			)
		}

		return
	}

	// Recreate or rolling with max_surge=0: tear down outdated machines first, then let Omni provision replacements.
	if policy.strategy == MachineSetUpdateStrategyRecreate || (policy.strategy == MachineSetUpdateStrategyRolling && policy.maxSurge == 0) {
		if len(outdated) == 0 {
			if target.hasTarget {
				if err := target.setCount(ctx, cst, target.targetSize, nil); err != nil {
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
			// Tear down the MachineRequest, not the MachineSetNode: the old machine would stay
			// "available" for this set and Omni would simply add it back. With the request gone,
			// Omni's MachineRequestSet controller immediately creates a replacement request
			// from the updated configuration (the machine count is unchanged).
			if err := teardownMachineRequest(ctx, cst, victim); err != nil {
				logger.Warn("failed to tear down outdated machine during rollout",
					zap.String("machineRequestSet", setID),
					zap.String("requestID", victim.req.Metadata().ID()),
					zap.Error(err),
				)
			}
		}

		return
	}

	// No outdated machines left: clean up any lingering surge annotation/count.
	if len(outdated) == 0 {
		if target.hasTarget {
			if err := target.setCount(ctx, cst, target.targetSize, nil); err != nil {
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

		if target.machineSet == nil {
			logger.Warn("rolling replacement needs a MachineSet to surge; MachineRequestSets are owned by Omni and cannot be scaled directly",
				zap.String("machineRequestSet", setID))

			return
		}

		if alloc := machineSetAllocation(target.machineSet); alloc != nil && alloc.AllocationType == specs.MachineSetSpec_MachineAllocation_Unlimited {
			logger.Warn("rolling replacement cannot surge a MachineSet with unlimited allocation; use the recreate strategy",
				zap.String("machineRequestSet", setID))

			return
		}

		if err := target.setCount(ctx, cst, baseSize+surge, &baseSize); err != nil {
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

		// Only remove the node from the MachineSet. Tearing down its MachineRequest here would
		// make Omni create yet another request while the set is still surged. Once the node is
		// gone and the count is restored, Omni scales the MachineRequestSet down and removes the
		// now unused request first, which deprovisions the old VM.
		if err := teardownMachineSetNode(ctx, cst, victim); err != nil {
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

	if err := target.setCount(ctx, cst, target.targetSize, nextTarget); err != nil {
		logger.Warn("failed to restore MachineSet size after tearing down outdated machines",
			zap.String("machineRequestSet", setID), zap.Int("targetSize", target.targetSize), zap.Error(err))
	}
}

func machineIsLeavingSet(ctx context.Context, cst state.State, machineUUID string) (bool, error) {
	if machineUUID == "" {
		return false, nil
	}

	msn, err := safe.StateGetByID[*omni.MachineSetNode](ctx, cst, machineUUID)
	if err != nil {
		if state.IsNotFoundError(err) {
			// The machine has not joined the set yet, or was removed from it.
			return true, nil
		}

		return false, err
	}

	return msn.Metadata().Phase() == resource.PhaseTearingDown, nil
}

// isClusterMachineReady reports whether the machine has joined its cluster and is ready.
// A machine without a ClusterMachineStatus has not joined yet and is not ready.
func isClusterMachineReady(ctx context.Context, cst state.State, logger *zap.Logger, machineUUID string) bool {
	if machineUUID == "" {
		return false
	}

	cms, err := safe.StateGetByID[*omni.ClusterMachineStatus](ctx, cst, machineUUID)
	if err != nil {
		if !state.IsNotFoundError(err) {
			logger.Debug("cannot read ClusterMachineStatus", zap.String("machineUUID", machineUUID), zap.Error(err))
		}

		return false
	}

	return cms.TypedSpec().Value.Ready
}

func teardownMachineSetNode(ctx context.Context, cst state.State, entry setRequestEntry) error {
	machineUUID := cmp.Or(entry.status.TypedSpec().Value.Id, entry.machine.TypedSpec().Value.Uuid)
	if machineUUID == "" {
		return fmt.Errorf("machine request %q has no machine UUID", entry.req.Metadata().ID())
	}

	msn, err := safe.StateGetByID[*omni.MachineSetNode](ctx, cst, machineUUID)
	if err != nil {
		return err
	}

	_, err = cst.Teardown(ctx, msn.Metadata(), state.WithTeardownOwner(msn.Metadata().Owner()))

	return err
}

func teardownMachineRequest(ctx context.Context, cst state.State, entry setRequestEntry) error {
	_, err := cst.Teardown(ctx, entry.req.Metadata(), state.WithTeardownOwner(entry.req.Metadata().Owner()))

	return err
}
