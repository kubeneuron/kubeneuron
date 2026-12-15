// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"slices"
	"strconv"
	"strings"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// HintCode names a hint.
type HintCode string

// HintPersistenceModeOff says that a GPU the agent reports has persistence
// mode off on a node where a health check can run.
const HintPersistenceModeOff HintCode = "PersistenceModeOff"

// Hint is a note on a node beside its readiness decision. It never changes
// the decision: a node gets the same state, reasons and required actions with
// or without one.
type Hint struct {
	Code HintCode `json:"code"`
	Text string   `json:"text"`
}

// persistenceModeOffText is the text of HintPersistenceModeOff, with %s for
// the GPUs, as gpuList names them.
const persistenceModeOffText = "persistence mode is off on %s. DCGM's software test can fail a GPU with persistence mode off, " +
	"so a Quick or Extended health check on this node can be recorded as failed. " +
	"Whether persistence mode is on depends on how the driver was installed on the node: " +
	"see docs/operations.md#gpu-persistence-mode-and-dcgms-software-test"

// Hints are the hints on the node of s, in a fixed order, or nil without one.
// Like Evaluate it reads only s.
func Hints(s Snapshot) []Hint {
	var hints []Hint
	if gpus := persistenceModeOff(s); len(gpus) > 0 {
		hints = append(hints, Hint{
			Code: HintPersistenceModeOff,
			Text: strings.Replace(persistenceModeOffText, "%s", gpuList(gpus), 1),
		})
	}
	return hints
}

// PersistenceModeOffGPUs is the indices, ascending, of the GPUs that
// HintPersistenceModeOff names for s, or nil when s has no such hint.
func PersistenceModeOffGPUs(s Snapshot) []int {
	return persistenceModeOff(s)
}

// persistenceModeOff is the indices, ascending, of the GPUs that the NVIDIA
// report of s says have persistence mode off, where a health check can run on
// the node: a healthy agent's fresh report that is ready, or degraded only
// because the GPUs cannot be reset. Either says that DCGM answered the agent,
// whose report otherwise gives a reason that it did not. It is nil for a
// node whose agent runs without its host tooling for a missing permission,
// and for a report from an agent that does not report persistence mode. A
// GPU whose report gives no index is left out: the hint names no GPU by its
// UUID.
func persistenceModeOff(s Snapshot) []int {
	if s.Report == nil || s.Report.Vendor != types.AcceleratorVendorNVIDIA ||
		!agentHealthy(s) || !reportFresh(s) || denialExplanation(s) != "" {
		return nil
	}
	if s.Report.Readiness != types.AcceleratorReadinessReady && !onlyResetUnavailable(*s.Report) {
		return nil
	}
	var gpus []int
	for _, device := range s.Report.Devices {
		if device.Kind != types.AcceleratorDevicePhysical ||
			device.Attributes[types.DeviceAttributeNVIDIAPersistenceMode] != types.PersistenceModeDisabled {
			continue
		}
		index, err := strconv.Atoi(device.Attributes[types.DeviceAttributeNVIDIAGPUIndex])
		if err != nil || index < 0 || slices.Contains(gpus, index) {
			continue
		}
		gpus = append(gpus, index)
	}
	slices.Sort(gpus)
	return gpus
}

// gpuList names GPUs by index: "GPU 0", "GPUs 0 and 1", "GPUs 0, 1 and 3".
func gpuList(indices []int) string {
	names := make([]string, len(indices))
	for i, index := range indices {
		names[i] = strconv.Itoa(index)
	}
	if len(names) == 1 {
		return "GPU " + names[0]
	}
	return "GPUs " + strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
