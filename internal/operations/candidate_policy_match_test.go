// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"strings"
	"testing"
)

// A candidate policy must not mean less than it says, exactly as the
// installation's own policies: a match field the runtime does not apply is
// refused, nodeSelector included.
func TestCandidatePolicyRefusesUnsupportedMatchFields(t *testing.T) {
	const head = `apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: ecc-dbe-reset
spec:
  playbookRef: reset-device
  match:
    class: ecc-dbe
`
	if _, _, err := compileCandidate([]byte(head)); err != nil {
		t.Fatalf("class-only policy refused: %v", err)
	}
	for name, extra := range map[string]string{
		"source":       "    source: agent\n",
		"severity":     "    severity: critical\n",
		"nodeSelector": "    nodeSelector:\n      matchLabels:\n        pool: a100\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := compileCandidate([]byte(head + extra))
			if err == nil {
				t.Fatalf("policy with match.%s was accepted", name)
			}
			if !strings.Contains(err.Error(), name) {
				t.Fatalf("refusal of match.%s does not name the field: %v", name, err)
			}
		})
	}
}
