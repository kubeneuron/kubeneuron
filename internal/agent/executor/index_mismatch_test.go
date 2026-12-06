// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// indexRecordingDriver records the index each idle check reads.
type indexRecordingDriver struct {
	*holdingDriver
	idleIndexes []int
}

func (d *indexRecordingDriver) EnsureIdle(_ context.Context, index int) error {
	d.idleIndexes = append(d.idleIndexes, index)
	return nil
}

// An action that names a GPU by UUID and carries another GPU's index, as a
// manual incident with a UUID and no index does (index 0): idle_check and
// wait_idle read the GPU at that index, not the GPU the UUID names. gpu_reset
// binds by UUID and refuses before it starts.
func TestIdleCheckOfAUUIDWithoutItsIndexReadsTheIndex(t *testing.T) {
	driver := &indexRecordingDriver{holdingDriver: &holdingDriver{Fake: &nvml.Fake{GPUs: []types.GPUInfo{
		{Index: 0, UUID: "GPU-0"}, {Index: 3, UUID: "GPU-3"},
	}}}}
	e := destructiveExecutor(t, driver)
	params := map[string]string{"gpu_uuid": "GPU-3", "gpu_index": "0"}

	if err := e.dispatch(context.Background(), types.Action{ID: "a1", Type: types.ActionIdleCheck, Params: params}, &types.ActionResult{}); err != nil {
		t.Fatalf("idle_check: %v", err)
	}
	if len(driver.idleIndexes) != 1 || driver.idleIndexes[0] != 0 {
		t.Fatalf("idle_check read indexes %v, want [0]", driver.idleIndexes)
	}

	err := e.dispatch(context.Background(), types.Action{ID: "a2", Type: types.ActionGPUReset, Params: params}, &types.ActionResult{})
	if err == nil || !strings.Contains(err.Error(), "is now at index 3 but the request targets index 0") {
		t.Fatalf("gpu_reset of GPU-3 with index 0 = %v, want the index refusal", err)
	}
	if driver.reset != 0 {
		t.Fatalf("reset issued %d times, want 0", driver.reset)
	}
}

// persistenceByGPUDriver keeps persistence mode per physical GPU: the mode is
// read by index, set by UUID, and a GPU with the mode on stays held.
type persistenceByGPUDriver struct {
	*uuidHostDriver
	uuidAt  map[int]string
	enabled map[string]bool
}

func (d *persistenceByGPUDriver) PersistenceMode(_ context.Context, index int) (bool, error) {
	return d.enabled[d.uuidAt[index]], nil
}

func (d *persistenceByGPUDriver) SetPersistenceModeByUUID(ctx context.Context, uuid string, enabled bool) error {
	d.enabled[uuid] = enabled
	return d.uuidHostDriver.SetPersistenceModeByUUID(ctx, uuid, enabled)
}

func (d *persistenceByGPUDriver) DeviceHoldersByUUID(uuid string) ([]nvml.DeviceHolder, error) {
	if d.onList != nil {
		d.onList()
	}
	if d.enabled[uuid] {
		return []nvml.DeviceHolder{{PID: 1, Command: "nvidia-persiste", Device: "/dev/nvidia3"}}, nil
	}
	return nil, nil
}

func persistenceByGPUExecutor(t *testing.T, enabled map[string]bool, run *scripted) (*Executor, *persistenceByGPUDriver) {
	t.Helper()
	d := &persistenceByGPUDriver{
		uuidHostDriver: &uuidHostDriver{hostDriver: &hostDriver{holdingDriver: &holdingDriver{Fake: &nvml.Fake{}}}},
		uuidAt:         map[int]string{0: "GPU-0", 3: "GPU-3"},
		enabled:        enabled,
	}
	t.Setenv(destructiveLabEnv, "1")
	e := NewWithOptions(d, Options{EnableDestructiveActions: true, AcceleratorHostStatePath: t.TempDir() + "/accelerator-host-state.json"})
	e.run = run.run
	return e, d
}

// quiesce_accelerator_host of GPU-3 with index 0 reads the persistence mode of
// GPU-0 and acts on GPU-3 with it. With GPU-0's mode on and GPU-3's off,
// quiesce and restore leave GPU-3 with the mode on; GPU-0 is not set.
func TestQuiesceOfAUUIDWithAnotherIndexTurnsPersistenceOnForTheNamedGPU(t *testing.T) {
	run := &scripted{outputs: []string{"active", "", ""}}
	e, d := persistenceByGPUExecutor(t, map[string]bool{"GPU-0": true, "GPU-3": false}, run)
	params := map[string]string{"gpu_uuid": "GPU-3", "gpu_index": "0", "host_state_key": "node-a"}

	if err := e.dispatch(context.Background(), types.Action{ID: "q", Type: types.ActionQuiesceAcceleratorHost, Params: params}, &types.ActionResult{}); err != nil {
		t.Fatalf("quiesce = %v", err)
	}
	if err := e.dispatch(context.Background(), types.Action{ID: "r", Type: types.ActionRestoreAcceleratorHost, Params: map[string]string{"host_state_key": "node-a"}}, &types.ActionResult{}); err != nil {
		t.Fatalf("restore = %v", err)
	}
	if !d.enabled["GPU-3"] {
		t.Fatal("GPU-3 persistence mode is off, want on: restore applied GPU-0's mode to it")
	}
	for _, uuid := range d.persistenceUUID {
		if uuid != "GPU-3" {
			t.Fatalf("persistence set on %v, want GPU-3 only", d.persistenceUUID)
		}
	}
	if len(d.persistenceI) != 0 {
		t.Fatalf("index-scoped toggles = %v, want none", d.persistenceI)
	}
}

// With GPU-0's mode off and GPU-3's on, quiesce leaves GPU-3's mode on, so
// GPU-3 stays held and the step fails; GPU-0 is not set.
func TestQuiesceOfAUUIDWithAnotherIndexLeavesTheNamedGPUHeld(t *testing.T) {
	run := &scripted{outputs: []string{"active", ""}}
	e, d := persistenceByGPUExecutor(t, map[string]bool{"GPU-0": false, "GPU-3": true}, run)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.onList = cancel
	params := map[string]string{"gpu_uuid": "GPU-3", "gpu_index": "0", "host_state_key": "node-a"}

	err := e.dispatch(ctx, types.Action{ID: "q", Type: types.ActionQuiesceAcceleratorHost, Params: params}, &types.ActionResult{})
	if err == nil || !strings.Contains(err.Error(), "still held") {
		t.Fatalf("quiesce = %v, want the GPU still held", err)
	}
	if !d.enabled["GPU-3"] || d.enabled["GPU-0"] {
		t.Fatalf("persistence modes = %v, want GPU-3 on and GPU-0 off as before", d.enabled)
	}
	if len(d.persistenceUUID) != 0 || len(d.persistenceI) != 0 {
		t.Fatalf("persistence set on %v / indexes %v, want no change", d.persistenceUUID, d.persistenceI)
	}
}
