// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// An agent with no NVIDIA GPU, or with no tooling to read one, passes no idle
// step: idle_check and wait_idle are refused before they start, whether they
// name a GPU by index, by index and UUID, or not at all. They say that there
// is no GPU or which tooling is missing, and wait_idle says so at once rather
// than at its timeout.
func TestIdleStepsWithoutAGPUOrToolingAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		driver nvml.GPUDriver
		want   string
	}{
		{"no NVIDIA GPU", nvml.NoGPU{}, "no NVIDIA GPU on this node"},
		{"no tooling", nvml.NoDriver{Reason: "no nvidia-smi at /usr/bin/nvidia-smi"}, "no usable NVIDIA driver tooling in the agent: no nvidia-smi at /usr/bin/nvidia-smi"},
	} {
		for name, params := range map[string]map[string]string{
			"no GPU named":   {},
			"index":          {"gpu_index": "0"},
			"index and UUID": {"gpu_index": "0", "gpu_uuid": "GPU-0"},
		} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				e := New(tc.driver)
				for _, a := range []types.Action{
					{ID: "idle", Type: types.ActionIdleCheck, Params: params},
					{ID: "wait", Type: types.ActionWaitIdle, Params: params, Timeout: time.Hour},
				} {
					start := time.Now()
					want := string(a.Type) + ": " + tc.want
					result, err := e.Execute(context.Background(), a)
					if err == nil || result == nil {
						t.Fatalf("%s = %#v, %v; want a failed result", a.Type, result, err)
					}
					if result.OK || result.Refusal != types.RefusalNotStarted || !strings.Contains(result.Error, want) {
						t.Fatalf("%s = OK %v, refusal %q, error %q; want refused before it started, saying %q",
							a.Type, result.OK, result.Refusal, result.Error, want)
					}
					if elapsed := time.Since(start); elapsed >= waitIdlePollInterval {
						t.Fatalf("%s took %s, want a refusal without polling", a.Type, elapsed)
					}
				}
			})
		}
	}
}
