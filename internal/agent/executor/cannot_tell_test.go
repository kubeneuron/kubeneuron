// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// unlistedDriver is a GPU whose idle probe lists a process without its ID.
type unlistedDriver struct{ *nvml.Fake }

func (unlistedDriver) EnsureIdle(_ context.Context, index int) error {
	return fmt.Errorf("cannot tell whether GPU %d is idle: %w", index, nvml.ErrCannotTell)
}

// The idle steps fail on a probe that cannot tell, and neither says the GPU
// was busy: idle_check at once, wait_idle at its timeout.
func TestIdleStepsFailWhenTheProbeCannotTell(t *testing.T) {
	e := New(unlistedDriver{&nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-1"}}}})
	e.BundleDir = t.TempDir()
	for _, tt := range []struct {
		action types.Action
		want   string
	}{
		{types.Action{ID: "idle", Type: types.ActionIdleCheck, Params: map[string]string{"gpu_index": "0"}},
			"idle_check: cannot tell whether GPU 0 is idle: the process list had a line that is not a process ID"},
		{types.Action{ID: "wait", Type: types.ActionWaitIdle, Params: map[string]string{"gpu_index": "0"}, Timeout: 50 * time.Millisecond},
			"wait_idle: cannot tell whether GPU 0 is idle: the process list had a line that is not a process ID"},
	} {
		res, err := e.Execute(context.Background(), tt.action)
		if res == nil || res.OK || res.Error != tt.want {
			t.Fatalf("%s = %#v, %v; want error %q", tt.action.Type, res, err, tt.want)
		}
		if res.Refusal == types.RefusalNotIdle || errors.Is(err, nvml.ErrNotIdle) {
			t.Fatalf("%s: a probe that cannot tell must not be a not_idle refusal", tt.action.Type)
		}
	}
}

// uuidUnlistedDriver addresses the GPU by UUID, as the reset preflight does,
// and its idle probe lists a process without its ID. It counts the holder
// scans and resets that must not happen after such a probe.
type uuidUnlistedDriver struct {
	*nvml.Fake
	scans, resets int
}

func (d *uuidUnlistedDriver) EnsureIdleByUUID(_ context.Context, uuid string) error {
	return fmt.Errorf("cannot tell whether GPU %s is idle: %w", uuid, nvml.ErrCannotTell)
}

func (d *uuidUnlistedDriver) DeviceHolders(int) ([]nvml.DeviceHolder, error) {
	d.scans++
	return nil, nil
}

func (d *uuidUnlistedDriver) DeviceHoldersByUUID(string) ([]nvml.DeviceHolder, error) {
	d.scans++
	return nil, nil
}

func (d *uuidUnlistedDriver) ResetGPU(context.Context, int) error {
	d.resets++
	return nil
}

func (d *uuidUnlistedDriver) ResetGPUByUUID(context.Context, string) error {
	d.resets++
	return nil
}

// A gpu_reset whose preflight probe cannot tell is refused before it starts,
// names the GPU by its UUID, is not a not_idle refusal, and neither scans the
// device holders nor resets.
func TestGPUResetRefusedWhenThePreflightCannotTell(t *testing.T) {
	d := &uuidUnlistedDriver{Fake: &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-1"}}}}
	res, err := destructiveExecutor(t, d).Execute(context.Background(), types.Action{
		ID: "reset", Type: types.ActionGPUReset, Params: map[string]string{"gpu_index": "0", "gpu_uuid": "GPU-1"},
	})
	want := "cannot tell whether GPU GPU-1 is idle: the process list had a line that is not a process ID"
	if err == nil || res == nil || res.OK || res.Error != want {
		t.Fatalf("gpu_reset = %#v, %v; want error %q", res, err, want)
	}
	if res.Refusal != types.RefusalNotStarted || errors.Is(err, nvml.ErrNotIdle) {
		t.Fatalf("refusal = %q (error %v); want %q, not a not_idle refusal", res.Refusal, err, types.RefusalNotStarted)
	}
	if d.scans != 0 || d.resets != 0 {
		t.Fatalf("holder scans = %d, resets = %d; want none", d.scans, d.resets)
	}
}
