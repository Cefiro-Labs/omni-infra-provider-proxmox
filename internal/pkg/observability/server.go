// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas (internal/health),
// Copyright (c) Bear Binary, licensed under the MIT License.

package observability

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
)

// Checker reports whether the provider is ready to do work.
type Checker func(ctx context.Context) error

const (
	defaultRefreshInterval = 5 * time.Second
	defaultCheckerTimeout  = 10 * time.Second
)

// Server serves /healthz, /readyz and /metrics.
//
// The endpoints are unauthenticated (kubelet probes and Prometheus scrapes carry
// no credentials), so handlers must stay cheap: the readiness checker runs on a
// background interval and handlers only read its cached verdict. A probe storm
// from a misconfigured Service therefore costs at most one Proxmox API call per
// refresh interval instead of one per request.
//
// Unlike readiness, /healthz reports process liveness only: an unreachable
// Proxmox API is an external outage, and restarting the provider would not fix it.
type Server struct {
	lastOK          time.Time
	lastErr         error
	checker         Checker
	metrics         *Metrics
	logger          *zap.Logger
	refreshInterval time.Duration
	checkerTimeout  time.Duration

	mu      sync.RWMutex
	checked bool
}

// Option configures a Server.
type Option func(*Server)

// WithRefreshInterval overrides the background-refresh cadence.
func WithRefreshInterval(d time.Duration) Option {
	return func(s *Server) { s.refreshInterval = d }
}

// WithCheckerTimeout overrides the per-check timeout.
func WithCheckerTimeout(d time.Duration) Option {
	return func(s *Server) { s.checkerTimeout = d }
}

// NewServer creates the health and metrics server. metrics may be nil to disable /metrics.
func NewServer(checker Checker, metrics *Metrics, logger *zap.Logger, opts ...Option) *Server {
	s := &Server{
		checker:         checker,
		metrics:         metrics,
		logger:          logger.Named("health"),
		refreshInterval: defaultRefreshInterval,
		checkerTimeout:  defaultCheckerTimeout,
	}

	for _, opt := range opts {
		opt(s)
	}

	return s
}

// Handler returns the HTTP handler serving all endpoints.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)

	if s.metrics != nil {
		mux.Handle("/metrics", promhttp.HandlerFor(s.metrics.Registry, promhttp.HandlerOpts{}))
	}

	return mux
}

// Run listens on addr and serves until ctx is canceled.
// The listener is bound before Run returns an error, so a busy port fails startup loudly.
func (s *Server) Run(ctx context.Context, addr string) error {
	var lc net.ListenConfig

	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}

	return s.Serve(ctx, ln)
}

// Serve serves on ln until ctx is canceled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go s.refreshLoop(ctx)

	go func() {
		<-ctx.Done()

		// ctx is already done here; the shutdown needs its own deadline.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		srv.Shutdown(shutdownCtx) //nolint:errcheck
	}()

	s.logger.Info("health and metrics endpoint listening", zap.String("addr", ln.Addr().String()))

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}

func (s *Server) refreshLoop(ctx context.Context) {
	s.refresh(ctx)

	ticker := time.NewTicker(s.refreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.refresh(ctx)
		}
	}
}

// refresh runs the checker once and caches the result. The checker runs
// unlocked so a slow Proxmox round-trip cannot stall handler reads.
func (s *Server) refresh(ctx context.Context) {
	if s.checker == nil {
		return
	}

	checkCtx, cancel := context.WithTimeout(ctx, s.checkerTimeout)
	defer cancel()

	err := s.checker(checkCtx)

	if ctx.Err() != nil {
		return
	}

	s.mu.Lock()
	wasErr := s.lastErr
	s.checked = true
	s.lastErr = err

	if err == nil {
		s.lastOK = time.Now()
	}
	s.mu.Unlock()

	if err != nil {
		if s.metrics != nil {
			s.metrics.HealthCheckFailures.Inc()
		}

		// Log transitions and keep repeated failures at debug, so a long outage does not flood the logs.
		if wasErr == nil {
			s.logger.Warn("readiness check failed", zap.Error(err))
		} else {
			s.logger.Debug("readiness check still failing", zap.Error(err))
		}

		return
	}

	if wasErr != nil {
		s.logger.Info("readiness check recovered")
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	checked, err, lastOK := s.checked, s.lastErr, s.lastOK
	s.mu.RUnlock()

	resp := healthResponse{Status: "ok"}
	code := http.StatusOK

	switch {
	case s.checker == nil:
	case !checked:
		resp.Status, resp.Error, code = "starting", "first check has not completed yet", http.StatusServiceUnavailable
	case err != nil:
		// Keep error details (hosts, node names, VMIDs) in the provider logs:
		// the endpoint is unauthenticated.
		resp.Status, resp.Error, code = "error", "check failed (see provider logs)", http.StatusServiceUnavailable
	}

	if !lastOK.IsZero() {
		resp.LastOK = lastOK.UTC().Format(time.RFC3339)
	}

	writeJSON(w, code, resp)
}

func writeJSON(w http.ResponseWriter, code int, v healthResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v) //nolint:errcheck,errchkjson // the client went away; nothing to report
}

type healthResponse struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	LastOK string `json:"last_ok,omitempty"`
}
