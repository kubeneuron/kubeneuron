// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestEvidenceHandoversQuoteIncidentID(t *testing.T) {
	inc := &types.Incident{ID: "incident A's retry"}
	step := &playbook.Step{Name: "reset"}
	for _, tc := range []struct {
		name string
		h    handover
	}{
		{"reset evidence deadline", resetEvidenceHandover(inc, step, errors.New("device unavailable"), "")},
		{"verification deadline", verifyDeadlineHandover(inc, "device unavailable", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const want = `kubeneuronctl resolve 'incident A'\''s retry'`
			if tc.h.Command != want {
				t.Errorf("command = %q, want %q", tc.h.Command, want)
			}
		})
	}
}
