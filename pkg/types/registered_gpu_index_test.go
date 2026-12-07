// SPDX-License-Identifier: Apache-2.0

package types

import "testing"

// A UUID names one index only when the list has it once; it is compared
// trimmed, as the agent and the server trim it.
func TestRegisteredGPUIndex(t *testing.T) {
	gpus := []GPUInfo{{Index: 0, UUID: "GPU-a"}, {Index: 3, UUID: " GPU-b "}, {Index: 4, UUID: "GPU-c"}, {Index: 5, UUID: "GPU-c"}}
	for _, tc := range []struct {
		uuid         string
		index, count int
	}{
		{"GPU-a", 0, 1},
		{"GPU-b", 3, 1},
		{"GPU-c", 4, 2},
		{"GPU-z", 0, 0},
	} {
		if index, count := RegisteredGPUIndex(gpus, tc.uuid); index != tc.index || count != tc.count {
			t.Errorf("RegisteredGPUIndex(%q) = %d, %d; want %d, %d", tc.uuid, index, count, tc.index, tc.count)
		}
	}
}
