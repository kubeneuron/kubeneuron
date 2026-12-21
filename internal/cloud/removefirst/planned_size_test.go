// SPDX-License-Identifier: Apache-2.0

package removefirst

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func TestPlannedSize(t *testing.T) {
	for value, want := range map[string]string{
		"0": "0 nodes per zone", "1": "1 node per zone", "4": "4 nodes per zone",
		"": "", "-1": "", "four": "", "99999999999": "",
	} {
		if got := PlannedSize(cloud.RemoveFirstPlan{State: map[string]string{StateSize: value}}); got != want {
			t.Errorf("PlannedSize(%q) = %q, want %q", value, got, want)
		}
	}
	if got := PlannedSize(cloud.RemoveFirstPlan{}); got != "" {
		t.Errorf("a plan without a size names %q", got)
	}
}
