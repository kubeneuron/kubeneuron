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
