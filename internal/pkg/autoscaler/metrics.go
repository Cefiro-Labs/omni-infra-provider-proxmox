// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package autoscaler

import (
	"sync/atomic"
	"time"
)

// Scale-up results reported to the MetricsRecorder.
const (
	ResultSucceeded        = "succeeded"
	ResultDeniedCapacity   = "denied_capacity"
	ResultRejectedBounds   = "rejected_bounds"
	ResultRejectedInvalid  = "rejected_invalid"
	ResultRejectedNotFound = "rejected_not_found"
	ResultDeferredRollout  = "deferred_rollout"
	ResultErroredInternal  = "errored_internal"
)

// MetricsRecorder receives autoscaler events. The default discards them; the binary can install
// an exporter with SetMetricsRecorder without this package depending on a metrics library.
type MetricsRecorder interface {
	ScaleUp(result string)
	CapacityDenied(reason string)
	ObserveRefresh(d time.Duration)
	IncRolloutPause(machineSet string)
}

type nopRecorder struct{}

func (nopRecorder) ScaleUp(string)               {}
func (nopRecorder) CapacityDenied(string)        {}
func (nopRecorder) ObserveRefresh(time.Duration) {}
func (nopRecorder) IncRolloutPause(string)       {}

type recorderHolder struct{ MetricsRecorder }

var recorder atomic.Pointer[recorderHolder]

// SetMetricsRecorder installs r; nil restores the no-op recorder.
func SetMetricsRecorder(r MetricsRecorder) {
	if r == nil {
		recorder.Store(nil)

		return
	}

	recorder.Store(&recorderHolder{r})
}

func metrics() MetricsRecorder {
	if h := recorder.Load(); h != nil {
		return h.MetricsRecorder
	}

	return nopRecorder{}
}
