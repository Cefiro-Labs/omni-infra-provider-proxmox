// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/luthermonson/go-proxmox"
	"go.uber.org/zap"
)

// WithShutdownTimeout sets how long a VM gets to shut down cleanly before it is stopped and
// deleted. 0 stops it immediately.
func WithShutdownTimeout(timeout time.Duration) ProvisionerOption {
	return func(p *Provisioner) { p.shutdownTimeout = timeout }
}

// stopVMForDeletion powers a VM off, cleanly if it answers within the shutdown timeout.
//
// A clean shutdown lets the guest stop its pods and unmount its volumes. It is best effort: whatever
// goes wrong with it, the VM is stopped the hard way, so it never blocks a deletion.
func (p *Provisioner) stopVMForDeletion(ctx context.Context, logger *zap.Logger, vm *proxmox.VirtualMachine) error {
	if vm.IsStopped() {
		return nil
	}

	// A paused guest cannot react to a shutdown request.
	if p.shutdownTimeout > 0 && !vm.IsPaused() {
		err := p.shutdownVM(ctx, vm)
		if err == nil {
			return nil
		}

		if ctx.Err() != nil {
			return err
		}

		logger.Info("VM did not shut down cleanly, stopping it", zap.String("node", vm.Node), zap.Uint64("vmid", uint64(vm.VMID)), zap.Error(err))
	}

	task, err := vm.Stop(ctx)
	if err != nil {
		return fmt.Errorf("POST /nodes/%s/qemu/%d/status/stop (requires VM.PowerMgmt on /vms/%d): %w", vm.Node, vm.VMID, vm.VMID, err)
	}

	if err = p.waitForTaskToFinish(ctx, task); err != nil {
		return fmt.Errorf("failed to wait for VM %d to stop on node %q: %w", vm.VMID, vm.Node, err)
	}

	return nil
}

// shutdownVM asks the guest to shut down. With forceStop Proxmox itself stops the VM when the
// timeout expires, within the same task.
func (p *Provisioner) shutdownVM(ctx context.Context, vm *proxmox.VirtualMachine) error {
	var upid proxmox.UPID

	params := map[string]any{"timeout": max(1, int(p.shutdownTimeout.Seconds())), "forceStop": 1}

	if err := p.proxmoxClient.Post(ctx, fmt.Sprintf("/nodes/%s/qemu/%d/status/shutdown", vm.Node, vm.VMID), params, &upid); err != nil {
		return err
	}

	return p.waitForTaskToFinish(ctx, proxmox.NewTask(upid, p.proxmoxClient))
}
