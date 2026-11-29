// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// busyDriver is a GPU that live processes still hold.
type busyDriver struct{ *holdingDriver }

func (d *busyDriver) EnsureIdle(context.Context, int) error {
	return errors.Join(errors.New("GPU 0: processes still attached (11621)"), nvml.ErrNotIdle)
}

// failingResetDriver fails the reset itself.
type failingResetDriver struct{ *holdingDriver }

func (d *failingResetDriver) ResetGPU(context.Context, int) error {
	d.reset++
	return errors.New("gpu-reset 0 failed: exit status 255")
}

// A gpu_reset that fails before the reset is issued leaves the device as it
// was, and the result says so with RefusalNotStarted. A failure of the reset
// itself carries no code: the agent cannot tell what it left the device in.
func TestGPUResetRefusalSaysWhetherTheResetStarted(t *testing.T) {
	gpu := func() *holdingDriver {
		return &holdingDriver{Fake: &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-0"}}}}
	}
	params := map[string]string{"gpu_index": "0", "gpu_uuid": "GPU-0"}
	for _, tc := range []struct {
		name    string
		exec    func(t *testing.T) *Executor
		params  map[string]string
		timeout time.Duration
		refusal string
	}{
		{name: "node not armed", exec: func(*testing.T) *Executor { return NewWithOptions(gpu(), Options{}) },
			refusal: types.RefusalNotStarted},
		{name: "GPU not in the inventory", exec: func(t *testing.T) *Executor { return destructiveExecutor(t, gpu()) },
			params: map[string]string{"gpu_index": "0", "gpu_uuid": "GPU-gone"}, refusal: types.RefusalNotStarted},
		{name: "MIG instance", exec: func(t *testing.T) *Executor { return destructiveExecutor(t, gpu()) },
			params: map[string]string{"gpu_index": "0", "gpu_uuid": "MIG-0"}, refusal: types.RefusalNotStarted},
		{name: "processes still use the GPU", exec: func(t *testing.T) *Executor { return destructiveExecutor(t, &busyDriver{gpu()}) },
			refusal: types.RefusalNotIdle},
		{name: "device holders remain", exec: func(t *testing.T) *Executor {
			d := gpu()
			d.holders = []nvml.DeviceHolder{{PID: 19146, Command: "nv-hostengine", Device: "/dev/nvidia0"}}
			return destructiveExecutor(t, d)
		}, refusal: types.RefusalNotStarted},
		{name: "deadline passed before the reset", exec: func(t *testing.T) *Executor {
			return destructiveExecutor(t, &stallingDriver{holdingDriver: gpu(), stall: 80 * time.Millisecond})
		}, timeout: 20 * time.Millisecond, refusal: types.RefusalNotStarted},
		{name: "the reset failed", exec: func(t *testing.T) *Executor { return destructiveExecutor(t, &failingResetDriver{gpu()}) },
			refusal: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := params
			if tc.params != nil {
				p = tc.params
			}
			res, err := tc.exec(t).Execute(context.Background(), types.Action{ID: "reset-" + tc.name, Type: types.ActionGPUReset, Params: p, Timeout: tc.timeout})
			if err == nil || res == nil || res.OK {
				t.Fatalf("reset = %+v, %v; want a failed result", res, err)
			}
			if res.Refusal != tc.refusal {
				t.Fatalf("refusal = %q, want %q (error %q)", res.Refusal, tc.refusal, res.Error)
			}
		})
	}
}

// Only gpu_reset says whether it started: the other destructive actions keep
// their failures without a code.
func TestRebootFailureBeforeTheCommandCarriesNoRefusal(t *testing.T) {
	t.Setenv(destructiveLabEnv, "1")
	e := NewWithOptions(&nvml.Fake{}, Options{EnableDestructiveActions: true})
	res, err := e.Execute(context.Background(), types.Action{ID: "reboot-no-boot-id", Type: types.ActionReboot})
	if err == nil || res == nil || res.Refusal != "" {
		t.Fatalf("reboot = %+v, %v; want a failure without a refusal", res, err)
	}
}
