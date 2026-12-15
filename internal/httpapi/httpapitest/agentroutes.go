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

// Decode reads a request body into v the way the controller's agent
// handlers do: unknown fields and anything after the value are errors.
func Decode(t testing.TB, r *http.Request, v any) {
	t.Helper()
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Errorf("%s %s body: %v", r.Method, r.URL.EscapedPath(), err)
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		t.Errorf("%s %s body has more after the value: %v", r.Method, r.URL.EscapedPath(), err)
	}
}

// DecodeResult reads an action result as the controller does, with the
// refusal code from its header; the result has to name the action of the
// path it was posted to.
func DecodeResult(t testing.TB, r *http.Request) types.ActionResult {
	t.Helper()
	var res types.ActionResult
	Decode(t, r, &res)
	if refusal := r.Header.Get(types.AgentActionRefusalHeader); types.KnownRefusal(refusal) {
		res.Refusal = refusal
	}
	if diag := r.Header.Get(types.AgentDiagResultHeader); diag != "" {
		if parsed, ok := types.ParseDiagResult(diag); ok {
			res.Diag = types.FormatDiagResult(parsed)
		}
	}
	if res.ActionID != r.PathValue("id") {
		t.Errorf("result for action %q posted to %q", res.ActionID, r.PathValue("id"))
	}
	return res
}

// DecodeReport reads an accelerator report as the controller does: the
// node UID is the server's to set, and the report has to be valid.
func DecodeReport(t testing.TB, r *http.Request) types.AgentAcceleratorReport {
	t.Helper()
	var report types.AgentAcceleratorReport
	Decode(t, r, &report)
	if report.NodeUID != "" {
		t.Errorf("report sets node_uid %q, which the controller owns", report.NodeUID)
	}
	if err := report.Validate(); err != nil {
		t.Errorf("report the controller would refuse: %v", err)
	}
	return report
}
