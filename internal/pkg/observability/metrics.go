// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas (internal/health, internal/telemetry),
// Copyright (c) Bear Binary, licensed under the MIT License.

// Package observability exposes the provider's health endpoints and Prometheus metrics.
//
// Metrics live on a private registry, so importing this package never registers
// anything on the global Prometheus registry, and tests can create their own.
package observability

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

const namespace = "omni_proxmox"

// Step results recorded on provision step metrics.
const (
	ResultOK    = "ok"
	ResultRetry = "retry"
	ResultError = "error"
)

// Error categories used as the category label on provision errors.
const (
	ErrCategoryUnknown       = "unknown"
	ErrCategoryHostOOM       = "host_oom"
	ErrCategoryCapacity      = "capacity"
	ErrCategoryPermission    = "permission"
	ErrCategoryConnection    = "connection"
	ErrCategoryTimeout       = "timeout"
	ErrCategoryConfigInvalid = "config_invalid"
	ErrCategoryImage         = "image"
	ErrCategoryStorage       = "storage"
)

// Metrics groups every collector the provider records.
type Metrics struct {
	Registry *prometheus.Registry

	ProviderInfo          *prometheus.GaugeVec
	ProvisionStepDuration *prometheus.HistogramVec
	ProvisionErrors       *prometheus.CounterVec
	Deprovisions          *prometheus.CounterVec
	DeprovisionDuration   prometheus.Histogram
	ProxmoxRequests       *prometheus.CounterVec
	ProxmoxRequestLatency *prometheus.HistogramVec
	SingletonLeaseHeld    prometheus.Gauge
	CapacityRejections    *prometheus.CounterVec
	CleanupCandidates     *prometheus.GaugeVec
	CleanupDeleted        *prometheus.CounterVec
	AutoReplacements      *prometheus.CounterVec
	HealthCheckFailures   prometheus.Counter
}

// NewMetrics creates the provider collectors on a new registry, together with the Go runtime and process collectors.
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()

	m := &Metrics{
		Registry: reg,
		ProviderInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "provider_info",
			Help: "Provider build and identity information; always 1.",
		}, []string{"version", "provider_id"}),
		ProvisionStepDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "provision_step_duration_seconds",
			Help:    "Duration of one run of a provision step, by step and result (ok, retry, error).",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}, []string{"step", "result"}),
		ProvisionErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "provision_errors_total",
			Help: "Provision step failures, by step and error category.",
		}, []string{"step", "category"}),
		Deprovisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "deprovisions_total",
			Help: "Deprovision attempts, by result (ok, error).",
		}, []string{"result"}),
		DeprovisionDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Name: "deprovision_duration_seconds",
			Help:    "Duration of a deprovision attempt.",
			Buckets: []float64{0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600},
		}),
		ProxmoxRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "proxmox_api_requests_total",
			Help: "Proxmox API requests, by HTTP method and status code (\"error\" when no response was received).",
		}, []string{"method", "code"}),
		ProxmoxRequestLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "proxmox_api_request_duration_seconds",
			Help:    "Proxmox API request latency, by HTTP method.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}, []string{"method"}),
		SingletonLeaseHeld: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "singleton_lease_held",
			Help: "1 when this instance holds the singleton lease (or the lease is disabled), 0 while waiting as standby.",
		}),
		CapacityRejections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "capacity_rejections_total",
			Help: "Placements where no candidate node had enough free memory, by action (warn, reject).",
		}, []string{"action"}),
		CleanupCandidates: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "cleanup_candidates",
			Help: "Unused resources found by the last cleanup pass, by kind (iso, vm).",
		}, []string{"kind"}),
		CleanupDeleted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "cleanup_deleted_total",
			Help: "Unused resources deleted by the cleanup loop, by kind (iso, vm).",
		}, []string{"kind"}),
		AutoReplacements: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "auto_replacements_total",
			Help: "Machines whose VM the provider recreated automatically, by reason.",
		}, []string{"reason"}),
		HealthCheckFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "health_check_failures_total",
			Help: "Failed background readiness checks (Proxmox API unreachable or lease not held).",
		}),
	}

	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.ProviderInfo, m.ProvisionStepDuration, m.ProvisionErrors, m.Deprovisions, m.DeprovisionDuration,
		m.ProxmoxRequests, m.ProxmoxRequestLatency, m.SingletonLeaseHeld, m.CapacityRejections,
		m.CleanupCandidates, m.CleanupDeleted, m.AutoReplacements, m.HealthCheckFailures,
	)

	return m
}

// StepResult classifies the error a provision step returned.
// Requeue errors without a cause (plain "run me again later") are retries, not failures.
func StepResult(err error) string {
	if err == nil {
		return ResultOK
	}

	var requeue *controller.RequeueError
	if errors.As(err, &requeue) && requeue.Err() == nil {
		return ResultRetry
	}

	return ResultError
}

// CategorizeError maps a provisioning error to a coarse category for dashboards and alerts.
func CategorizeError(err error) string {
	if err == nil {
		return ""
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return ErrCategoryTimeout
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ErrCategoryTimeout
	}

	msg := strings.ToLower(err.Error())

	switch {
	case strings.Contains(msg, "cannot allocate memory"), strings.Contains(msg, "out of memory"),
		strings.Contains(msg, "host out of memory"):
		return ErrCategoryHostOOM
	case strings.Contains(msg, "insufficient free memory"), strings.Contains(msg, "no eligible node"):
		return ErrCategoryCapacity
	// Status codes are matched with their reason phrase: a bare "403" would also match VMIDs such as 4030.
	case strings.Contains(msg, "permission check failed"), strings.Contains(msg, "403 forbidden"),
		strings.Contains(msg, "401 unauthorized"):
		return ErrCategoryPermission
	case strings.Contains(msg, "connection refused"), strings.Contains(msg, "no such host"),
		strings.Contains(msg, "connection reset"), strings.Contains(msg, "unexpected eof"):
		return ErrCategoryConnection
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "timed out"):
		return ErrCategoryTimeout
	case strings.Contains(msg, "invalid"), strings.Contains(msg, "must be"), strings.Contains(msg, "cannot be"):
		return ErrCategoryConfigInvalid
	case strings.Contains(msg, "schematic"), strings.Contains(msg, "image factory"), strings.Contains(msg, "iso"):
		return ErrCategoryImage
	case strings.Contains(msg, "storage"), strings.Contains(msg, "disk"):
		return ErrCategoryStorage
	}

	return ErrCategoryUnknown
}

// InstrumentRoundTripper records Proxmox API request counts and latency.
// Labels are limited to the HTTP method and status code: paths carry VMIDs,
// node names and task IDs, which would explode label cardinality.
func (m *Metrics) InstrumentRoundTripper(next http.RoundTripper) http.RoundTripper {
	if m == nil {
		return next
	}

	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		start := time.Now()
		resp, err := next.RoundTrip(req)

		m.ProxmoxRequestLatency.WithLabelValues(req.Method).Observe(time.Since(start).Seconds())

		code := "error"
		if err == nil && resp != nil {
			code = strconv.Itoa(resp.StatusCode)
		}

		m.ProxmoxRequests.WithLabelValues(req.Method, code).Inc()

		return resp, err
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
