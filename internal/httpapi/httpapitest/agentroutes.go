// SPDX-License-Identifier: Apache-2.0

// Package httpapitest gives tests of the agent a stand-in controller that
// routes requests the way the real one does.
package httpapitest

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The routes the controller serves to agents, as the patterns it registers.
// A test in httpapi checks that this list and the real one are the same.
const (
	EventsRoute                 = "POST /api/v1/events"
	RegistrationCapabilityRoute = "GET " + types.AgentRegistrationPath
	RegistrationRoute           = "POST " + types.AgentRegistrationPath
	RegistrationCapabilityV2    = "GET " + types.AgentRegistrationV2Path
	RegistrationV2Route         = "POST " + types.AgentRegistrationV2Path
	AcceleratorProfileRoute     = "GET " + types.AgentAcceleratorProfilePath
	SignalSourcesRoute          = "POST " + types.AgentSignalSourcesPath
	AcceleratorReportRoute      = "POST " + types.AgentAcceleratorReportPath
	ActionLeaseRoute            = "GET " + types.AgentActionLeasePath
	ActionResultRoute           = "POST " + types.AgentActionLeasePath + "/{id}/result"
)

// AgentRoutes lists every route above.
var AgentRoutes = []string{
	EventsRoute,
	RegistrationCapabilityRoute,
	RegistrationRoute,
	RegistrationCapabilityV2,
	RegistrationV2Route,
	AcceleratorProfileRoute,
	SignalSourcesRoute,
	AcceleratorReportRoute,
	ActionLeaseRoute,
	ActionResultRoute,
}

// AgentMux serves handlers on the controller's agent route patterns, so a
// path the real controller would not match (an unescaped slash in an action
// ID, a wrong method) fails here too. Each key of handlers must be one of
// AgentRoutes. A request to an agent route the test gave no handler for
// fails the test; any other path gets the mux's own 404 or 405.
func AgentMux(t testing.TB, handlers map[string]http.HandlerFunc) *http.ServeMux {
	t.Helper()
	mux := http.NewServeMux()
	for pattern, h := range handlers {
		if !slices.Contains(AgentRoutes, pattern) {
			t.Fatalf("%q is not a route the controller serves to agents", pattern)
		}
		mux.HandleFunc(pattern, h)
	}
	for _, pattern := range AgentRoutes {
		if _, ok := handlers[pattern]; ok {
			continue
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.EscapedPath())
			w.WriteHeader(http.StatusNotImplemented)
		})
	}
	return mux
}

// DecodeResult reads an action result the way the controller does: unknown
// fields and trailing data are errors, and the result names the action of
// the path it was posted to.
func DecodeResult(t testing.TB, r *http.Request) types.ActionResult {
	t.Helper()
	var res types.ActionResult
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		t.Errorf("result body: %v", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		t.Errorf("result body has more after the result: %v", err)
	}
	if res.ActionID != r.PathValue("id") {
		t.Errorf("result for action %q posted to %q", res.ActionID, r.PathValue("id"))
	}
	return res
}
