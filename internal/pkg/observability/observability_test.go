// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package observability_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/observability"
)

func TestStepResult(t *testing.T) {
	t.Parallel()

	assert.Equal(t, observability.ResultOK, observability.StepResult(nil))
	assert.Equal(t, observability.ResultRetry, observability.StepResult(controller.NewRequeueInterval(time.Second)))
	assert.Equal(t, observability.ResultRetry, observability.StepResult(fmt.Errorf("wrapped: %w", controller.NewRequeueInterval(time.Second))))
	assert.Equal(t, observability.ResultError, observability.StepResult(controller.NewRequeueError(errors.New("boom"), time.Second)))
	assert.Equal(t, observability.ResultError, observability.StepResult(errors.New("boom")))
}

func TestCategorizeError(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("TASK ERROR: start failed: kvm: cannot set up guest memory 'pc.ram': Cannot allocate memory"), observability.ErrCategoryHostOOM},
		{errors.New("no eligible node has enough free memory: insufficient free memory for 8192 MiB"), observability.ErrCategoryCapacity},
		{errors.New("403 Forbidden: Permission check failed (/vms/4030, VM.Allocate)"), observability.ErrCategoryPermission},
		{errors.New("VM 4030 not running"), observability.ErrCategoryUnknown},
		{fmt.Errorf("get: %w", context.DeadlineExceeded), observability.ErrCategoryTimeout},
		{errors.New("dial tcp 10.0.0.1:8006: connect: connection refused"), observability.ErrCategoryConnection},
		{errors.New("memory must be at least 1024"), observability.ErrCategoryConfigInvalid},
	} {
		assert.Equal(t, tc.want, observability.CategorizeError(tc.err), tc.err.Error())
	}

	assert.Empty(t, observability.CategorizeError(nil))
}

func TestInstrumentRoundTripper(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	defer upstream.Close()

	m := observability.NewMetrics()
	client := &http.Client{Transport: m.InstrumentRoundTripper(http.DefaultTransport)}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, upstream.URL, nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.InDelta(t, 1, testutil.ToFloat64(m.ProxmoxRequests.WithLabelValues(http.MethodGet, "418")), 0)

	// A nil Metrics leaves the transport untouched.
	var nilMetrics *observability.Metrics

	assert.Equal(t, http.DefaultTransport, nilMetrics.InstrumentRoundTripper(http.DefaultTransport))
}

func startServer(t *testing.T, srv *observability.Server) string {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- srv.Serve(ctx, ln) }()

	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	return "http://" + ln.Addr().String()
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()

	resp, err := http.Get(url) //nolint:noctx
	require.NoError(t, err)

	defer resp.Body.Close() //nolint:errcheck

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, string(body)
}

func TestServerReadinessFollowsChecker(t *testing.T) {
	t.Parallel()

	var (
		calls   atomic.Int32
		healthy atomic.Bool
	)

	checker := func(context.Context) error {
		calls.Add(1)

		if healthy.Load() {
			return nil
		}

		return errors.New("proxmox at 10.0.0.1 unreachable")
	}

	m := observability.NewMetrics()
	base := startServer(t, observability.NewServer(checker, m, zaptest.NewLogger(t), observability.WithRefreshInterval(10*time.Millisecond)))

	require.Eventually(t, func() bool {
		code, _ := get(t, base+"/readyz")

		return code == http.StatusServiceUnavailable && calls.Load() > 0
	}, 5*time.Second, 10*time.Millisecond)

	_, body := get(t, base+"/readyz")
	assert.NotContains(t, body, "10.0.0.1", "error details must not leak through the unauthenticated endpoint")

	// Liveness does not depend on Proxmox.
	code, _ := get(t, base+"/healthz")
	assert.Equal(t, http.StatusOK, code)

	healthy.Store(true)

	require.Eventually(t, func() bool {
		readyCode, _ := get(t, base+"/readyz")

		return readyCode == http.StatusOK
	}, 5*time.Second, 10*time.Millisecond)

	// Handlers read the cached verdict: probes do not trigger checks.
	before := calls.Load()

	for range 20 {
		get(t, base+"/readyz")
	}

	assert.Less(t, calls.Load()-before, int32(20))

	code, body = get(t, base+"/metrics")
	assert.Equal(t, http.StatusOK, code)
	assert.True(t, strings.Contains(body, "omni_proxmox_health_check_failures_total"))
}
