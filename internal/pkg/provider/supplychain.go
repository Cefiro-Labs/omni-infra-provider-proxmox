// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (Talos extension allowlist and ISO TOFU hash pinning in internal/provisioner),
// Copyright (c) Bear Binary, licensed under the MIT License.

package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"go.uber.org/zap"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

// bootISOChecksumAnnotation records the SHA-256 the provider pinned for the machine's boot ISO.
const bootISOChecksumAnnotation = "proxmox.omni.siderolabs.io/boot-iso-sha256"

// WithAllowedExtensions restricts the Talos extensions a MachineClass may add through
// talos_extensions. Entries match exactly, or by prefix when they end in "*"
// (e.g. "siderolabs/*"). An empty list allows every extension.
// Extensions the provider adds itself (qemu-guest-agent, workload profiles) are always allowed.
func WithAllowedExtensions(patterns []string) ProvisionerOption {
	return func(p *Provisioner) {
		p.allowedExtensions = nil

		for _, pattern := range patterns {
			if pattern = strings.TrimSpace(pattern); pattern != "" {
				p.allowedExtensions = append(p.allowedExtensions, pattern)
			}
		}
	}
}

// WithISOChecksumVerification makes the provider pin the SHA-256 of every Talos ISO the
// first time it sees it, and have Proxmox verify each download against that checksum.
func WithISOChecksumVerification(enabled bool) ProvisionerOption {
	return func(p *Provisioner) {
		p.verifyISOChecksums = enabled
	}
}

var errExtensionNotAllowed = errors.New("talos extension is not allowed")

// checkExtensions rejects talos_extensions entries outside the configured allowlist.
func (p *Provisioner) checkExtensions(extensions []string) error {
	if len(p.allowedExtensions) == 0 {
		return nil
	}

	var rejected []string

	for _, ext := range extensions {
		ext = strings.TrimSpace(ext)
		if ext == "" {
			continue
		}

		if !extensionAllowed(ext, p.allowedExtensions) {
			rejected = append(rejected, ext)
		}
	}

	if len(rejected) > 0 {
		return fmt.Errorf("%w: %s (allowed: %s; see security.allowedExtensions in the provider config)",
			errExtensionNotAllowed, strings.Join(rejected, ", "), strings.Join(p.allowedExtensions, ", "))
	}

	return nil
}

func extensionAllowed(ext string, patterns []string) bool {
	// Path tricks never match a pattern, whatever the pattern is.
	if strings.Contains(ext, "..") || strings.ContainsAny(ext, " \t\n") {
		return false
	}

	for _, pattern := range patterns {
		if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
			if strings.HasPrefix(ext, prefix) {
				return true
			}

			continue
		}

		if ext == pattern {
			return true
		}
	}

	return false
}

// isoHashJob is one in-flight checksum computation.
type isoHashJob struct {
	err  error
	done chan struct{}
	sum  string
}

// isoChecksums pins the SHA-256 of Talos ISOs per storage key (trust on first use).
type isoChecksums struct {
	pinned map[string]string
	jobs   map[string]*isoHashJob
	client *http.Client
	mu     sync.Mutex
}

const isoHashTimeout = 30 * time.Minute

var errISOChecksumPending = errors.New("ISO checksum is being computed")

// isoChecksum returns the pinned SHA-256 of the ISO stored under key. The first time a key
// is seen it streams url once to compute it, in the background: until then it returns
// errISOChecksumPending. Checksums recorded on other machines survive provider restarts.
func (p *Provisioner) isoChecksum(ctx context.Context, logger *zap.Logger, key, url string) (string, error) {
	c := &p.isoSums

	c.mu.Lock()

	if c.pinned == nil {
		c.pinned = map[string]string{}
		c.jobs = map[string]*isoHashJob{}
	}

	if sum, ok := c.pinned[key]; ok {
		c.mu.Unlock()

		return sum, nil
	}

	job, running := c.jobs[key]
	c.mu.Unlock()

	if !running {
		if sum := p.recordedISOChecksum(ctx, key); sum != "" {
			c.mu.Lock()
			c.pinned[key] = sum
			c.mu.Unlock()

			return sum, nil
		}

		c.mu.Lock()
		if job, running = c.jobs[key]; !running {
			job = &isoHashJob{done: make(chan struct{})}
			c.jobs[key] = job

			go c.compute(ctx, logger, key, url, job)
		}
		c.mu.Unlock()
	}

	select {
	case <-job.done:
	default:
		return "", errISOChecksumPending
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.jobs, key)

	if job.err != nil {
		return "", job.err
	}

	c.pinned[key] = job.sum

	return job.sum, nil
}

func (c *isoChecksums) compute(ctx context.Context, logger *zap.Logger, key, url string, job *isoHashJob) {
	defer close(job.done)

	// The hash outlives the provision step that started it: later retries wait for the same job.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), isoHashTimeout)
	defer cancel()

	client := c.client
	if client == nil {
		client = &http.Client{Timeout: isoHashTimeout}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		job.err = fmt.Errorf("failed to compute ISO checksum: %w", err)

		return
	}

	resp, err := client.Do(req)
	if err != nil {
		// The URL carries a download token: never log or return it.
		job.err = fmt.Errorf("failed to download the ISO to compute its checksum: %w", redactURLError(err))

		return
	}

	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		job.err = fmt.Errorf("failed to download the ISO to compute its checksum: HTTP %d", resp.StatusCode)

		return
	}

	h := sha256.New()

	n, err := io.Copy(h, resp.Body)
	if err != nil {
		job.err = fmt.Errorf("failed to read the ISO to compute its checksum: %w", redactURLError(err))

		return
	}

	job.sum = hex.EncodeToString(h.Sum(nil))

	logger.Info("pinned Talos ISO checksum", zap.String("storage_key", key), zap.Int64("bytes", n), zap.String("sha256", job.sum))
}

// redactURLError drops the URL from *url.Error-style messages.
func redactURLError(err error) error {
	type unwrapper interface{ Unwrap() error }

	var u unwrapper
	if errors.As(err, &u) {
		if inner := u.Unwrap(); inner != nil {
			return inner
		}
	}

	return err
}

// recordedISOChecksum looks for a checksum another machine already pinned for this ISO.
func (p *Provisioner) recordedISOChecksum(ctx context.Context, key string) string {
	if p.machineState == nil {
		return ""
	}

	machines, err := safe.StateListAll[*resources.Machine](ctx, p.machineState)
	if err != nil {
		return ""
	}

	for machine := range machines.All() {
		if machine.TypedSpec().Value.VolumeId != key+".iso" {
			continue
		}

		if sum, ok := machine.Metadata().Annotations().Get(bootISOChecksumAnnotation); ok && len(sum) == sha256.Size*2 {
			return sum
		}
	}

	return ""
}
