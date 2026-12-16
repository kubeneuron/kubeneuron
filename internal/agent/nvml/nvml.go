// SPDX-License-Identifier: Apache-2.0

// Package nvml wraps the NVIDIA Management Library behind a small interface
// so the rest of the agent (and the test simulator) never touches NVML
// directly.
//
// SKELETON: the real implementation uses github.com/NVIDIA/go-nvml (cgo; the
// library dlopens libnvidia-ml at runtime, so it builds without a GPU). It
// is wired in Phase 1. The Fake implementation below keeps the agent
// buildable and testable on GPU-less machines.
package nvml

import (
	"context"
	"errors"
	"fmt"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// ErrNotIdle means the device is genuinely still held by live processes — the
// idle guard REFUSING, which is the protection working.
//
// It exists to be distinguishable from the other way an idle check fails: a
// probe that could not run at all (nvidia-smi missing, a wedged driver, a
// timeout). Both fail closed and neither lets a reset through, but only the
// first is evidence that a workload was spared, and a control plane that
// counts the second as protection reports a broken driver as value delivered.
var ErrNotIdle = errors.New("device is not idle")

// ErrCannotTell means the idle probe ran but its process list had a line that
// is not a process ID, so it can say neither that the device is idle nor that
// live work holds it.
// It fails closed like a probe that could not run, and is not ErrNotIdle.
var ErrCannotTell = errors.New("the process list had a line that is not a process ID")

// GPUDriver is what the agent needs from NVML.
type GPUDriver interface {
	// Init attaches to the driver; Shutdown releases it.
	Init() error
	Shutdown() error
	// ListGPUs enumerates local GPUs with index, UUID, and model.
	ListGPUs(ctx context.Context) ([]types.GPUInfo, error)
	// GPUByPCIAddr resolves a PCI address (as printed in XID lines) to a GPU.
	GPUByPCIAddr(ctx context.Context, pciAddr string) (types.GPUInfo, error)
	// ResetGPU performs a GPU reset (nvmlDeviceResetGpu / nvidia-smi -r).
	// The GPU must be idle; callers drain first.
	ResetGPU(ctx context.Context, index int) error
	// EnsureIdle fails when any process still holds the GPU (or when idleness
	// cannot be determined — fail closed). Reset paths call it after the
	// drain as a final safety net.
	EnsureIdle(ctx context.Context, index int) error
	// WatchEvents subscribes to NVML XID/clock events as a second detection
	// source next to kmsg.
	WatchEvents(ctx context.Context) (<-chan types.AgentEvent, error)
	// Healthy runs a cheap liveness probe (device count query with a
	// deadline); a hang indicates a wedged driver.
	Healthy(ctx context.Context) error
}

// Fake is a GPU-less GPUDriver for development and the test simulator.
type Fake struct {
	GPUs []types.GPUInfo
}

var _ GPUDriver = (*Fake)(nil)

// Init implements GPUDriver.
func (f *Fake) Init() error { return nil }

// Shutdown implements GPUDriver.
func (f *Fake) Shutdown() error { return nil }

// ListGPUs implements GPUDriver.
func (f *Fake) ListGPUs(ctx context.Context) ([]types.GPUInfo, error) { return f.GPUs, nil }

// GPUByPCIAddr implements GPUDriver; the fake maps addresses by index order.
func (f *Fake) GPUByPCIAddr(ctx context.Context, pciAddr string) (types.GPUInfo, error) {
	if len(f.GPUs) == 0 {
		return types.GPUInfo{}, fmt.Errorf("nvml fake: no GPUs configured")
	}
	return f.GPUs[0], nil
}

// ResetGPU implements GPUDriver.
func (f *Fake) ResetGPU(ctx context.Context, index int) error { return nil }

// EnsureIdle implements GPUDriver; the fake is always idle.
func (f *Fake) EnsureIdle(ctx context.Context, index int) error { return nil }

// WatchEvents implements GPUDriver.
func (f *Fake) WatchEvents(ctx context.Context) (<-chan types.AgentEvent, error) {
	ch := make(chan types.AgentEvent)
	go func() { <-ctx.Done(); close(ch) }()
	return ch, nil
}

// Healthy implements GPUDriver.
func (f *Fake) Healthy(ctx context.Context) error { return nil }

// NoGPU is the GPUDriver of an agent on a node without an NVIDIA GPU. It
// lists no GPU, and every operation on a device fails where the Fake would
// report success. It is not the real nvidia-smi driver, so nothing arms
// destructive actions on it.
type NoGPU struct{}

var _ GPUDriver = NoGPU{}

// ErrNoGPU is how NoGPU answers an operation on a device.
var ErrNoGPU = errors.New("no NVIDIA GPU on this node")

// Init implements GPUDriver.
func (NoGPU) Init() error { return nil }

// Shutdown implements GPUDriver.
func (NoGPU) Shutdown() error { return nil }

// ListGPUs implements GPUDriver.
func (NoGPU) ListGPUs(context.Context) ([]types.GPUInfo, error) { return nil, nil }

// GPUByPCIAddr implements GPUDriver.
func (NoGPU) GPUByPCIAddr(context.Context, string) (types.GPUInfo, error) {
	return types.GPUInfo{}, ErrNoGPU
}

// ResetGPU implements GPUDriver.
func (NoGPU) ResetGPU(context.Context, int) error { return ErrNoGPU }

// EnsureIdle implements GPUDriver.
func (NoGPU) EnsureIdle(context.Context, int) error { return ErrNoGPU }

// WatchEvents implements GPUDriver.
func (NoGPU) WatchEvents(ctx context.Context) (<-chan types.AgentEvent, error) {
	ch := make(chan types.AgentEvent)
	go func() { <-ctx.Done(); close(ch) }()
	return ch, nil
}

// Healthy implements GPUDriver: there is no driver to be wedged.
func (NoGPU) Healthy(context.Context) error { return nil }

// NoDriver is the GPUDriver of an agent that has no usable NVIDIA tooling on
// a node that may have an NVIDIA GPU. Like NoGPU it lists no GPU, and every
// operation on a device fails, here with Reason, which names the missing host
// tooling. It is not the real nvidia-smi driver, so nothing arms destructive
// actions on it.
type NoDriver struct {
	// Reason says which tooling is missing or does not work.
	Reason string
}

var _ GPUDriver = NoDriver{}

// ErrNoDriver is what every NoDriver error wraps.
var ErrNoDriver = errors.New("no usable NVIDIA driver tooling in the agent")

func (d NoDriver) err() error {
	if d.Reason == "" {
		return ErrNoDriver
	}
	return fmt.Errorf("%w: %s", ErrNoDriver, d.Reason)
}

// Init implements GPUDriver.
func (NoDriver) Init() error { return nil }

// Shutdown implements GPUDriver.
func (NoDriver) Shutdown() error { return nil }

// ListGPUs implements GPUDriver: the agent cannot see any GPU.
func (NoDriver) ListGPUs(context.Context) ([]types.GPUInfo, error) { return nil, nil }

// GPUByPCIAddr implements GPUDriver.
func (d NoDriver) GPUByPCIAddr(context.Context, string) (types.GPUInfo, error) {
	return types.GPUInfo{}, d.err()
}

// ResetGPU implements GPUDriver.
func (d NoDriver) ResetGPU(context.Context, int) error { return d.err() }

// EnsureIdle implements GPUDriver.
func (d NoDriver) EnsureIdle(context.Context, int) error { return d.err() }

// WatchEvents implements GPUDriver.
func (NoDriver) WatchEvents(ctx context.Context) (<-chan types.AgentEvent, error) {
	ch := make(chan types.AgentEvent)
	go func() { <-ctx.Done(); close(ch) }()
	return ch, nil
}

// Healthy implements GPUDriver: there is no driver the agent could probe.
func (NoDriver) Healthy(context.Context) error { return nil }

// Unusable is why the driver d acts on no device, or nil for a driver that
// may: ErrNoGPU for NoGPU, the NoDriver error for NoDriver.
func Unusable(d GPUDriver) error {
	switch d := d.(type) {
	case NoGPU:
		return ErrNoGPU
	case NoDriver:
		return d.err()
	}
	return nil
}
