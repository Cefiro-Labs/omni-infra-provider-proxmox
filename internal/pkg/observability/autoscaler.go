// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package observability

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// AutoscalerRecorder exports the autoscaler subcommand's events as Prometheus metrics.
// It satisfies autoscaler.MetricsRecorder without that package importing Prometheus.
type AutoscalerRecorder struct {
	scaleUps        *prometheus.CounterVec
	capacityDenials *prometheus.CounterVec
	refresh         prometheus.Histogram
	rolloutPauses   *prometheus.CounterVec
}

// NewAutoscalerRecorder registers the autoscaler metrics on m's registry.
func NewAutoscalerRecorder(m *Metrics) *AutoscalerRecorder {
	r := &AutoscalerRecorder{
		scaleUps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: "autoscaler", Name: "scale_ups_total",
			Help: "Scale-up requests from the cluster-autoscaler, by result.",
		}, []string{"result"}),
		capacityDenials: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: "autoscaler", Name: "capacity_denials_total",
			Help: "Scale-ups refused by the Proxmox capacity gate, by reason.",
		}, []string{"reason"}),
		refresh: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Subsystem: "autoscaler", Name: "refresh_duration_seconds",
			Help:    "Duration of a node group refresh.",
			Buckets: prometheus.DefBuckets,
		}),
		rolloutPauses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: "autoscaler", Name: "rollout_pauses_total",
			Help: "Scale-ups deferred because a rolling replacement holds the MachineSet.",
		}, []string{"machine_set"}),
	}

	m.Registry.MustRegister(r.scaleUps, r.capacityDenials, r.refresh, r.rolloutPauses)

	return r
}

// ScaleUp implements autoscaler.MetricsRecorder.
func (r *AutoscalerRecorder) ScaleUp(result string) { r.scaleUps.WithLabelValues(result).Inc() }

// CapacityDenied implements autoscaler.MetricsRecorder.
func (r *AutoscalerRecorder) CapacityDenied(reason string) {
	r.capacityDenials.WithLabelValues(reason).Inc()
}

// ObserveRefresh implements autoscaler.MetricsRecorder.
func (r *AutoscalerRecorder) ObserveRefresh(d time.Duration) { r.refresh.Observe(d.Seconds()) }

// IncRolloutPause implements autoscaler.MetricsRecorder.
func (r *AutoscalerRecorder) IncRolloutPause(machineSet string) {
	r.rolloutPauses.WithLabelValues(machineSet).Inc()
}
