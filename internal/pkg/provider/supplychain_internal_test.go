// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/luthermonson/go-proxmox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

func TestCheckExtensions(t *testing.T) {
	t.Parallel()

	open := NewProvisioner(nil)
	require.NoError(t, open.checkExtensions([]string{"anything/goes"}), "no allowlist allows everything")

	p := NewProvisioner(nil, WithAllowedExtensions([]string{"siderolabs/*", " acme/tool ", ""}))
	require.NoError(t, p.checkExtensions([]string{"siderolabs/iscsi-tools", "acme/tool", " "}))

	err := p.checkExtensions([]string{"siderolabs/../evil", "other/thing", "acme/tool-extra"})
	require.ErrorIs(t, err, errExtensionNotAllowed)
	assert.Contains(t, err.Error(), "siderolabs/../evil")
	assert.Contains(t, err.Error(), "other/thing")
	assert.Contains(t, err.Error(), "acme/tool-extra", "exact entries do not match by prefix")
}

func TestISOChecksumPinsOnFirstUse(t *testing.T) {
	t.Parallel()

	body := []byte("talos iso bytes")
	want := sha256.Sum256(body)

	var downloads atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		w.Write(body) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)

	p := NewProvisioner(proxmox.NewClient(srv.URL), WithISOChecksumVerification(true))
	logger := zaptest.NewLogger(t)

	var sum string

	require.Eventually(t, func() bool {
		var err error

		sum, err = p.isoChecksum(t.Context(), logger, "key", srv.URL+"/image.iso?token=secret")
		if err != nil {
			require.ErrorIs(t, err, errISOChecksumPending)

			return false
		}

		return true
	}, 5*time.Second, 5*time.Millisecond)

	assert.Equal(t, hex.EncodeToString(want[:]), sum)

	again, err := p.isoChecksum(t.Context(), logger, "key", srv.URL+"/changed.iso")
	require.NoError(t, err)
	assert.Equal(t, sum, again, "a pinned checksum is never recomputed")
	assert.EqualValues(t, 1, downloads.Load())
}

func TestISOChecksumFailureIsRetriedAndHidesToken(t *testing.T) {
	t.Parallel()

	var fail atomic.Bool
	fail.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			http.Error(w, "nope", http.StatusForbidden)

			return
		}

		w.Write([]byte("ok")) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)

	p := NewProvisioner(nil)
	logger := zaptest.NewLogger(t)
	url := srv.URL + "/image.iso?token=secret"

	var err error

	require.Eventually(t, func() bool {
		_, err = p.isoChecksum(t.Context(), logger, "key", url)

		return err != nil && err != errISOChecksumPending //nolint:errorlint
	}, 5*time.Second, 5*time.Millisecond)

	assert.Contains(t, err.Error(), "HTTP 403")
	assert.NotContains(t, err.Error(), "secret")

	fail.Store(false)

	require.Eventually(t, func() bool {
		_, err = p.isoChecksum(t.Context(), logger, "key", url)

		return err == nil
	}, 5*time.Second, 5*time.Millisecond, "a failed computation must not be cached")
}

func TestISOChecksumReusesRecordedChecksum(t *testing.T) {
	t.Parallel()

	st := state.WrapCore(inmem.NewState())
	recorded := hex.EncodeToString(make([]byte, sha256.Size))

	machine := resources.NewMachine((resources.MachineExtension{}).ResourceDefinition().DefaultNamespace, "other")
	machine.TypedSpec().Value.VolumeId = "key.iso"
	machine.Metadata().Annotations().Set(bootISOChecksumAnnotation, recorded)
	require.NoError(t, st.Create(t.Context(), machine))

	p := NewProvisioner(nil, WithMachineState(st))

	sum, err := p.isoChecksum(t.Context(), zaptest.NewLogger(t), "key", "http://127.0.0.1:1/unreachable.iso")
	require.NoError(t, err, "a checksum pinned before a restart is reused without downloading")
	assert.Equal(t, recorded, sum)
}
