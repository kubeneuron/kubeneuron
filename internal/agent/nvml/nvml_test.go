// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"context"
	"errors"
	"testing"
)

// An agent without an NVIDIA GPU lists none and acts on none: where the Fake
// reports a reset or an idle device, NoGPU says there is no GPU.
func TestNoGPU(t *testing.T) {
	ctx := t.Context()
	var driver GPUDriver = NoGPU{}
	if err := driver.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if gpus, err := driver.ListGPUs(ctx); err != nil || len(gpus) != 0 {
		t.Fatalf("ListGPUs = %v, %v; want none", gpus, err)
	}
	if _, err := driver.GPUByPCIAddr(ctx, "0000:00:1e.0"); !errors.Is(err, ErrNoGPU) {
		t.Fatalf("GPUByPCIAddr: %v, want ErrNoGPU", err)
	}
	if err := driver.ResetGPU(ctx, 0); !errors.Is(err, ErrNoGPU) {
		t.Fatalf("ResetGPU: %v, want ErrNoGPU", err)
	}
	if err := driver.EnsureIdle(ctx, 0); !errors.Is(err, ErrNoGPU) {
		t.Fatalf("EnsureIdle: %v, want ErrNoGPU", err)
	}
	if err := driver.Healthy(ctx); err != nil {
		t.Fatalf("Healthy: %v", err)
	}
	watch, cancel := context.WithCancel(ctx)
	events, err := driver.WatchEvents(watch)
	if err != nil {
		t.Fatalf("WatchEvents: %v", err)
	}
	cancel()
	if _, open := <-events; open {
		t.Fatal("WatchEvents sent an event")
	}
	if err := driver.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}
