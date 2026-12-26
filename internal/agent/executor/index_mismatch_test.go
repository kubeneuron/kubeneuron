// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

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

func indexRecordingExecutor(t *testing.T) (*Executor, *indexRecordingDriver) {
	t.Helper()
	driver := &indexRecordingDriver{holdingDriver: &holdingDriver{Fake: &nvml.Fake{GPUs: []types.GPUInfo{
		{Index: 0, UUID: "GPU-0"}, {Index: 3, UUID: "GPU-3"},
	}}}}
	return destructiveExecutor(t, driver), driver
}

func wantNotStarted(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if !errors.As(err, new(notStartedError)) {
		t.Fatalf("err = %v, want a refusal before the step started", err)
	}
}

// An action that names GPU-3 by UUID and carries the index of GPU-0: idle_check
// and wait_idle refuse before they read a GPU, as gpu_reset does.
func TestIdleStepsOfAUUIDWithAnotherIndexAreRefused(t *testing.T) {
	e, driver := indexRecordingExecutor(t)
	params := map[string]string{"gpu_uuid": "GPU-3", "gpu_index": "0", "timeout": "1m"}

	err := e.dispatch(context.Background(), types.Action{ID: "a1", Type: types.ActionIdleCheck, Params: params}, &types.ActionResult{})
	wantNotStarted(t, err, "idle_check: GPU GPU-3 is at index 3, not at index 0")

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err = e.dispatch(ctx, types.Action{ID: "a2", Type: types.ActionWaitIdle, Params: params}, &types.ActionResult{})
	wantNotStarted(t, err, "wait_idle: GPU GPU-3 is at index 3, not at index 0")

	if len(driver.idleIndexes) != 0 {
		t.Fatalf("idle checks read indexes %v, want none", driver.idleIndexes)
	}

	err = e.dispatch(context.Background(), types.Action{ID: "a3", Type: types.ActionGPUReset, Params: params}, &types.ActionResult{})
	if err == nil || !strings.Contains(err.Error(), "is now at index 3 but the request targets index 0") {
		t.Fatalf("gpu_reset of GPU-3 with index 0 = %v, want the index refusal", err)
	}
	if driver.reset != 0 {
		t.Fatalf("reset issued %d times, want 0", driver.reset)
	}
}

// A UUID the node does not have is refused; a matching pair, or an index with
// no UUID, reads that index.
func TestIdleCheckBindsTheUUIDToItsIndex(t *testing.T) {
	e, driver := indexRecordingExecutor(t)

	err := e.dispatch(context.Background(), types.Action{ID: "a1", Type: types.ActionIdleCheck,
		Params: map[string]string{"gpu_uuid": "GPU-9", "gpu_index": "3"}}, &types.ActionResult{})
	wantNotStarted(t, err, "idle_check: GPU GPU-9 is not among the GPUs of this node")

	for id, params := range map[string]map[string]string{
		"pair":       {"gpu_uuid": "GPU-3", "gpu_index": "3"},
		"index-only": {"gpu_index": "3"},
	} {
		if err := e.dispatch(context.Background(), types.Action{ID: id, Type: types.ActionIdleCheck, Params: params}, &types.ActionResult{}); err != nil {
			t.Fatalf("idle_check %v: %v", params, err)
		}
	}
	if len(driver.idleIndexes) != 2 || driver.idleIndexes[0] != 3 || driver.idleIndexes[1] != 3 {
		t.Fatalf("idle checks read indexes %v, want [3 3]", driver.idleIndexes)
	}
}

// persistenceByGPUDriver keeps persistence mode per physical GPU: the mode is
// read by index and set by UUID.
type persistenceByGPUDriver struct {
	*uuidHostDriver
	uuidAt  map[int]string
	enabled map[string]bool
	reads   []int
}

func (d *persistenceByGPUDriver) PersistenceMode(_ context.Context, index int) (bool, error) {
	d.reads = append(d.reads, index)
	return d.enabled[d.uuidAt[index]], nil
}

func (d *persistenceByGPUDriver) SetPersistenceModeByUUID(ctx context.Context, uuid string, enabled bool) error {
	d.enabled[uuid] = enabled
	return d.uuidHostDriver.SetPersistenceModeByUUID(ctx, uuid, enabled)
}

func persistenceByGPUExecutor(t *testing.T, enabled map[string]bool, run *scripted) (*Executor, *persistenceByGPUDriver) {
	t.Helper()
	d := &persistenceByGPUDriver{
		uuidHostDriver: &uuidHostDriver{hostDriver: &hostDriver{holdingDriver: &holdingDriver{Fake: &nvml.Fake{GPUs: []types.GPUInfo{
			{Index: 0, UUID: "GPU-0"}, {Index: 3, UUID: "GPU-3"},
		}}}}},
		uuidAt:  map[int]string{0: "GPU-0", 3: "GPU-3"},
		enabled: enabled,
	}
	t.Setenv(destructiveLabEnv, "1")
	e := NewWithOptions(d, Options{EnableDestructiveActions: true, AcceleratorHostStatePath: t.TempDir() + "/accelerator-host-state.json"})
	e.run = run.run
	return e, d
}

// quiesce_accelerator_host of GPU-3 with the index of GPU-0, or of a UUID the
// node does not have, is refused before it reads a persistence mode, stops a
// service or sets anything, whatever the modes of the two GPUs are.
func TestQuiesceOfAUUIDWithAnotherIndexIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled map[string]bool
		params  map[string]string
		want    string
	}{
		{"index of a GPU with the mode on", map[string]bool{"GPU-0": true, "GPU-3": false},
			map[string]string{"gpu_uuid": "GPU-3", "gpu_index": "0"}, "GPU GPU-3 is at index 3, not at index 0"},
		{"index of a GPU with the mode off", map[string]bool{"GPU-0": false, "GPU-3": true},
			map[string]string{"gpu_uuid": "GPU-3", "gpu_index": "0"}, "GPU GPU-3 is at index 3, not at index 0"},
		{"unknown UUID", map[string]bool{"GPU-0": true, "GPU-3": true},
			map[string]string{"gpu_uuid": "GPU-9", "gpu_index": "0"}, "GPU GPU-9 is not among the GPUs of this node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &scripted{outputs: []string{"active", "", ""}}
			e, d := persistenceByGPUExecutor(t, tc.enabled, run)
			tc.params["host_state_key"] = "node-a"
			err := e.dispatch(context.Background(), types.Action{ID: "q", Type: types.ActionQuiesceAcceleratorHost, Params: tc.params}, &types.ActionResult{})
			wantNotStarted(t, err, "quiesce_accelerator_host: "+tc.want)
			if len(d.reads) != 0 || len(run.calls) != 0 || len(d.persistenceUUID) != 0 || len(d.persistenceI) != 0 {
				t.Fatalf("reads %v, commands %v, set %v / %v; want nothing", d.reads, run.calls, d.persistenceUUID, d.persistenceI)
			}
			if _, exists, _ := e.loadAcceleratorHostState("node-a"); exists {
				t.Fatal("a host state was recorded for a refused quiesce")
			}
		})
	}
}

// With a matching pair, quiesce reads the named GPU's mode, and quiesce and
// restore leave each GPU's mode as it was.
func TestQuiesceOfAMatchingPairKeepsEachGPUsMode(t *testing.T) {
	run := &scripted{outputs: []string{"active", "", ""}}
	e, d := persistenceByGPUExecutor(t, map[string]bool{"GPU-0": true, "GPU-3": false}, run)
	params := map[string]string{"gpu_uuid": "GPU-3", "gpu_index": "3", "host_state_key": "node-a"}

	if err := e.dispatch(context.Background(), types.Action{ID: "q", Type: types.ActionQuiesceAcceleratorHost, Params: params}, &types.ActionResult{}); err != nil {
		t.Fatalf("quiesce = %v", err)
	}
	if err := e.dispatch(context.Background(), types.Action{ID: "r", Type: types.ActionRestoreAcceleratorHost, Params: map[string]string{"host_state_key": "node-a"}}, &types.ActionResult{}); err != nil {
		t.Fatalf("restore = %v", err)
	}
	if len(d.reads) != 1 || d.reads[0] != 3 {
		t.Fatalf("persistence read at %v, want [3]", d.reads)
	}
	if !d.enabled["GPU-0"] || d.enabled["GPU-3"] || len(d.persistenceUUID) != 0 {
		t.Fatalf("modes %v, set %v; want GPU-0 on, GPU-3 off, nothing set", d.enabled, d.persistenceUUID)
	}
}

// A quiesce that is tried again after the GPUs were numbered again goes on with
// the GPU at its new index, and restore puts back what the first attempt found.
func TestQuiesceOfAGPUThatHasANewIndexGoesOn(t *testing.T) {
	run := &scripted{outputs: []string{"inactive", ""}}
	e, d := persistenceByGPUExecutor(t, map[string]bool{"GPU-0": true, "GPU-3": false}, run)
	first := acceleratorHostState{GPUIndex: 2, GPUUUID: "GPU-3", ServiceWasActive: true, PersistenceKnown: true, PersistenceWasEnabled: true}
	if err := e.saveAcceleratorHostState("node-a", first); err != nil {
		t.Fatal(err)
	}
	params := map[string]string{"gpu_uuid": "GPU-3", "gpu_index": "3", "host_state_key": "node-a"}
	if err := e.dispatch(context.Background(), types.Action{ID: "q", Type: types.ActionQuiesceAcceleratorHost, Params: params}, &types.ActionResult{}); err != nil {
		t.Fatalf("quiesce = %v", err)
	}
	if got, ok, err := e.loadAcceleratorHostState("node-a"); err != nil || !ok || got != first {
		t.Fatalf("stored = %+v, %t, %v; want the first snapshot", got, ok, err)
	}
	if err := e.dispatch(context.Background(), types.Action{ID: "r", Type: types.ActionRestoreAcceleratorHost, Params: params}, &types.ActionResult{}); err != nil {
		t.Fatalf("restore = %v", err)
	}
	if !d.enabled["GPU-3"] || !d.enabled["GPU-0"] || len(d.persistenceI) != 0 {
		t.Fatalf("modes %v, set by index %v; want both on and none by index", d.enabled, d.persistenceI)
	}
	if last := run.calls[len(run.calls)-1]; !strings.Contains(last, "start") {
		t.Fatalf("last command = %v, want the start of the service", last)
	}
}
