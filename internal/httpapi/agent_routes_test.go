// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/httpapi/httpapitest"
)

type recordingMux struct{ patterns []string }

func (m *recordingMux) HandleFunc(pattern string, _ func(http.ResponseWriter, *http.Request)) {
	m.patterns = append(m.patterns, pattern)
}

// The stand-in controller of the agent's tests serves the routes this
// server registers for agents, no more and no fewer.
func TestAgentTestRoutesAreTheServedOnes(t *testing.T) {
	var mux recordingMux
	(&Server{}).registerAgentRoutes(&mux)
	got := slices.Sorted(slices.Values(mux.patterns))
	want := slices.Sorted(slices.Values(httpapitest.AgentRoutes))
	if !slices.Equal(got, want) {
		t.Fatalf("registered agent routes %q, httpapitest.AgentRoutes %q", got, want)
	}
}
