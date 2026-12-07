// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The agent fuzz targets post as the agent of node-a (authenticatedAgentRoutes)
// and compare the answer with what the body decodes to by the wire rules:
// strict fields, one JSON value, at most the route's limit. A refused body
// records nothing and echoes nothing unescaped; an accepted one is recorded
// as it decodes, stamped with the authenticated identity, and an event with
// its text bounded.

// decodeAgentBody decodes body as the agent routes do.
func decodeAgentBody(body []byte, limit int, v any) error {
	if len(body) > limit {
		return errors.New("body over the limit")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("more than one JSON value")
	}
	return nil
}

func serveAgentRoute(backend Backend, request *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	authenticatedAgentRoutes(backend).ServeHTTP(rec, request)
	return rec
}

// requireStatus fails unless rec has the wanted status, and checks that a
// refusal echoes nothing unescaped.
func requireStatus(t *testing.T, rec *httptest.ResponseRecorder, want int, body []byte) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d for %q; answer %q", rec.Code, want, body, rec.Body.String())
	}
	if want >= 400 {
		requireSafeRefusal(t, rec)
	}
}

// requireDecodeRefusal is requireStatus for a body that does not decode: a
// 413 when it is over the limit, a 400 otherwise.
func requireDecodeRefusal(t *testing.T, rec *httptest.ResponseRecorder, body []byte, limit int) {
	t.Helper()
	if rec.Code == http.StatusRequestEntityTooLarge && len(body) > limit {
		requireSafeRefusal(t, rec)
		return
	}
	requireStatus(t, rec, http.StatusBadRequest, body)
}

// FuzzAgentEvent posts arbitrary bodies to the event route. An event is
// accepted only for the agent's own node, with at most one fault identity
// a well-formed vendor and a gpu_index of at least -1, and recorded with its
// text bounded.
func FuzzAgentEvent(f *testing.F) {
	attributes := make([]string, 0, 40)
	for i := range 40 {
		attributes = append(attributes, fmt.Sprintf("%q:%q", fmt.Sprintf("k%02d", i), strings.Repeat("v", 600)))
	}
	for _, seed := range []string{
		`{"event_id":"` + strings.Repeat("e", 200) + `","node":"node-a","gpu_uuid":"` + strings.Repeat("u", 200) + `","raw":"` + strings.Repeat("é", 600) +
			`","fault":{"vendor":"amd","source":"kmsg","code":"` + strings.Repeat("c", 200) + `","attributes":{` + strings.Join(attributes, ",") + `}}}`,
		`{"event_id":"ev-1","node":"node-a","gpu_index":0,"gpu_uuid":"GPU-1","pci_addr":"0000:3b:00.0","xid":79,"raw":"NVRM: Xid (PCI:0000:3b:00): 79, pid=1, GPU has fallen off the bus.","timestamp":"2026-07-01T12:00:00Z"}`,
		`{"event_id":"ev-2","node":"node-a","gpu_index":1,"fault":{"vendor":"nvidia","source":"nvidia-smi","code":"ecc-dbe","attributes":{"volatile_dbe":"1"}},"timestamp":"2026-07-01T12:00:00Z"}`,
		`{"node":"node-a","xid":48,"fault":{"vendor":"nvidia","source":"kmsg","code":"ecc-dbe"}}`,
		`{"node":"node-a","fault":{"vendor":"ACME","source":"x","code":"y"}}`,
		`{"node":"node-a","fault":{"vendor":"nvidia","source":"x","code":"y","attributes":{"k\u001b]0;t\u0007":2}}}`,
		`{"node":"node-b","xid":79}`,
		`{"node":"node-a","platform":"baremetal"}`,
		`{"node":"node-a","gpu_index":"0"}`,
		`{"node":"node-a","gpu_index":-1,"xid":79}`,
		`{"node":"node-a","gpu_index":-2,"xid":79}`,
		`{"node":"node-a"} {"node":"node-a"}`,
		`null`,
	} {
		f.Add([]byte(seed))
	}
	logs := captureFuzzLogs(f)
	f.Fuzz(func(t *testing.T, body []byte) {
		backend := &registrationBackend{}
		rec := serveAgentRoute(backend, httptest.NewRequest(http.MethodPost, "/api/v1/events", bytes.NewReader(body)))
		logs.check(t)
		var want types.AgentEvent
		switch {
		case decodeAgentBody(body, maxAgentEventBytes, &want) != nil:
			requireDecodeRefusal(t, rec, body, maxAgentEventBytes)
		case want.Node != "node-a":
			requireStatus(t, rec, http.StatusForbidden, body)
		case want.XID != 0 && want.Fault != nil:
			requireStatus(t, rec, http.StatusBadRequest, body)
		case want.Fault != nil && !types.AcceleratorVendor(want.Fault.Vendor).Valid():
			requireStatus(t, rec, http.StatusBadRequest, body)
		case want.GPUIndex < -1:
			requireStatus(t, rec, http.StatusBadRequest, body)
		default:
			requireStatus(t, rec, http.StatusAccepted, body)
			if want = detect.BoundAgentEvent(want); len(backend.events) != 1 || mustJSON(t, backend.events[0]) != mustJSON(t, want) {
				t.Fatalf("events = %+v, want %+v", backend.events, want)
			}
			return
		}
		if len(backend.events) != 0 {
			t.Fatalf("refused event recorded: %+v", backend.events)
		}
	})
}

// FuzzAgentRegistration posts arbitrary bodies to both registration routes.
// A registration is accepted only for the agent's own node, under a trimmed
// name, with destructive_armed on the v2 route and without it on v1; it is
// recorded with the authenticated node UID.
func FuzzAgentRegistration(f *testing.F) {
	for _, seed := range []string{
		`{"name":"node-a","gpus":[{"index":0,"uuid":"GPU-a","model":"NVIDIA A100-SXM4-80GB"}],"boot_id":"boot-a"}`,
		`{"name":"node-a","gpus":[{"index":0,"uuid":"GPU-a"}],"boot_id":"boot-a","destructive_armed":true}`,
		`{"name":"node-a","destructive_armed":false}`,
		`{"name":"node-b","destructive_armed":true}`,
		`{"name":" node-a ","destructive_armed":true}`,
		`{"name":"node-a","NodeUID":"forged"}`,
		`{"name":"node-a","platform":"baremetal"}`,
		`{"name":`,
	} {
		f.Add([]byte(seed), false)
		f.Add([]byte(seed), true)
	}
	logs := captureFuzzLogs(f)
	f.Fuzz(func(t *testing.T, body []byte, v2 bool) {
		path := types.AgentRegistrationPath
		if v2 {
			path = types.AgentRegistrationV2Path
		}
		backend := &registrationBackend{arming: types.AgentArmingArmed}
		rec := serveAgentRoute(backend, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)))
		logs.check(t)
		var want types.AgentRegistration
		switch {
		case decodeAgentBody(body, maxAgentRegistrationBytes, &want) != nil:
			requireDecodeRefusal(t, rec, body, maxAgentRegistrationBytes)
		case v2 != (want.DestructiveArmed != nil),
			strings.TrimSpace(want.Name) == "",
			strings.TrimSpace(want.Name) != want.Name:
			requireStatus(t, rec, http.StatusBadRequest, body)
		case want.Name != "node-a":
			requireStatus(t, rec, http.StatusForbidden, body)
		default:
			requireStatus(t, rec, http.StatusNoContent, body)
			want.NodeUID = "node-uid-a"
			if len(backend.registrations) != 1 || mustJSON(t, backend.registrations[0]) != mustJSON(t, want) || backend.registrations[0].NodeUID != want.NodeUID {
				t.Fatalf("registrations = %+v, want %+v", backend.registrations, want)
			}
			if armed := rec.Header().Get(types.AgentArmingHeader); armed != map[bool]string{true: "armed"}[v2] {
				t.Fatalf("v2 = %v: arming header %q", v2, armed)
			}
			return
		}
		if len(backend.registrations) != 0 {
			t.Fatalf("refused registration recorded: %+v", backend.registrations)
		}
	})
}

// FuzzAcceleratorReport posts arbitrary bodies to the accelerator report
// route. A report is accepted only for the agent's own node, without a node
// UID of its own, and valid by AgentAcceleratorReport.Validate.
func FuzzAcceleratorReport(f *testing.F) {
	ready := `{"node":"node-a","boot_id":"boot-a","vendor":"nvidia","observed_at":"2026-07-24T12:00:00Z","devices":[{"id":"GPU-a","kind":"physical","family":"gpu"}],"driver_version":"570.42","runtime_version":"dcgm-4.1","topology_safety":"verified-unpartitioned","capabilities":[{"action":"reset-device","scopes":["physical-device"]},{"action":"verify-health","scopes":["node"]}],"readiness":"ready","profile_digest":"sha256:test","device_holders":[]}`
	for _, seed := range []string{
		ready,
		strings.Replace(ready, `"node":"node-a"`, `"node":"node-b"`, 1),
		strings.Replace(ready, `"node":"node-a"`, `"node":"node-a","node_uid":"forged"`, 1),
		strings.Replace(ready, `"vendor":"nvidia"`, `"vendor":"ACME"`, 1),
		strings.Replace(ready, `"readiness":"ready"`, `"readiness":"not-ready"`, 1),
		`{"node":"node-a","vendor":"amd","observed_at":"2026-07-24T12:00:00Z","devices":[{"id":"GPU-a","kind":"physical","family":"gpu"},{"id":"GPU-a/1","kind":"partition","family":"gpu","parent_id":"GPU-a"}],"topology_safety":"partitioned","capabilities":[],"readiness":"not-ready","readiness_reasons":["driver not loaded"],"device_holders":[{"pid":1,"command":"nv-hostengine","device":"/dev/nvidia0"}]}`,
		`{"node":"node-a","extra":1}`,
	} {
		f.Add([]byte(seed))
	}
	logs := captureFuzzLogs(f)
	f.Fuzz(func(t *testing.T, body []byte) {
		backend := &acceleratorReportBackend{}
		rec := serveAgentRoute(backend, httptest.NewRequest(http.MethodPost, types.AgentAcceleratorReportPath, bytes.NewReader(body)))
		logs.check(t)
		var want types.AgentAcceleratorReport
		switch {
		case decodeAgentBody(body, maxAgentAcceleratorReportBytes, &want) != nil:
			requireDecodeRefusal(t, rec, body, maxAgentAcceleratorReportBytes)
		case want.NodeUID != "", want.Validate() != nil:
			requireStatus(t, rec, http.StatusBadRequest, body)
		case want.Node != "node-a":
			requireStatus(t, rec, http.StatusForbidden, body)
		default:
			requireStatus(t, rec, http.StatusNoContent, body)
			want.NodeUID = "node-uid-a"
			if len(backend.reports) != 1 || mustJSON(t, backend.reports[0]) != mustJSON(t, want) {
				t.Fatalf("reports = %+v, want %+v", backend.reports, want)
			}
			return
		}
		if len(backend.reports) != 0 {
			t.Fatalf("refused report recorded: %+v", backend.reports)
		}
	})
}

// sourceReportBackend records the signal source reports it is given.
type sourceReportBackend struct {
	registrationBackend
	nodes   []string
	reports [][]types.AgentSignalSource
}

func (b *sourceReportBackend) RecordAgentSignalSources(node string, rows []types.AgentSignalSource) {
	b.nodes = append(b.nodes, node)
	b.reports = append(b.reports, rows)
}

// FuzzAgentSignalSources posts arbitrary bodies to the signal source route.
// A report is accepted only as a list of at most 64 valid rows of the
// agent's own node, one per source and class.
func FuzzAgentSignalSources(f *testing.F) {
	for _, seed := range []string{
		`[{"node":"node-a","source":"nvidia-kmsg","class":"xid-app","available":true,"read_at":"2026-07-01T12:00:00Z","via":"journal"},{"node":"node-a","source":"nvidia-dcgm","class":"ecc-dbe","available":false,"reason":"xid-field-unavailable","read_at":"2026-07-01T12:00:00Z"}]`,
		`[{"node":"node-a","source":"amd-kmsg","class":"pcie","available":false,"reason":"journal-unreadable","read_at":"2026-07-01T12:00:00Z"}]`,
		`[{"node":"node-a","source":"neuron-sysfs","class":"accelerator-fault","available":false,"reason":"permission-denied","read_at":"2026-07-01T12:00:00Z"}]`,
		`[{"node":"node-b","source":"nvidia-kmsg","class":"xid-app","available":true,"read_at":"2026-07-01T12:00:00Z"}]`,
		`[]`,
		`null`,
		`[{"node":"node-a","source":"x"}]`,
	} {
		f.Add([]byte(seed))
	}
	logs := captureFuzzLogs(f)
	f.Fuzz(func(t *testing.T, body []byte) {
		backend := &sourceReportBackend{}
		rec := serveAgentRoute(backend, httptest.NewRequest(http.MethodPost, types.AgentSignalSourcesPath, bytes.NewReader(body)))
		logs.check(t)
		var rows []types.AgentSignalSource
		decoded := decodeAgentBody(body, 16<<10, &rows) == nil
		if rec.Code != http.StatusNoContent {
			if len(backend.reports) != 0 {
				t.Fatalf("refused report recorded: %+v", backend.reports)
			}
			if !decoded {
				requireDecodeRefusal(t, rec, body, 16<<10)
				return
			}
			if rec.Code != http.StatusBadRequest && rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d for %q", rec.Code, body)
			}
			requireSafeRefusal(t, rec)
			return
		}
		if !decoded || rows == nil || len(rows) > 64 {
			t.Fatalf("accepted %q", body)
		}
		if len(backend.reports) != 1 || backend.nodes[0] != "node-a" || mustJSON(t, backend.reports[0]) != mustJSON(t, rows) {
			t.Fatalf("reports = %+v for %s, want %+v", backend.reports, backend.nodes, rows)
		}
		seen := map[[2]string]bool{}
		for _, row := range rows {
			key := [2]string{row.Source, string(row.Class)}
			if row.Node != "node-a" || seen[key] || !validAgentSource(row) {
				t.Fatalf("accepted row %+v of %q", row, body)
			}
			seen[key] = true
		}
	})
}

// FuzzAgentActionResult posts arbitrary results under an arbitrary action
// ID, lease and refusal code. Only the result of the agent's own queued
// action, under its lease, is completed; an unknown refusal code reads as
// no refusal.
func FuzzAgentActionResult(f *testing.F) {
	result := `{"action_id":"act-1","ok":false,"error":"GPU is in use","started_at":"2026-07-01T12:00:00Z","finished_at":"2026-07-01T12:00:01Z"}`
	f.Add("act-1", "lease-a", types.RefusalNotIdle, []byte(result))
	f.Add("act-1", "lease-a", "future-code", []byte(result))
	f.Add("act-1", "lease-b", "", []byte(result))
	f.Add("act-2", "lease-a", "", []byte(strings.Replace(result, "act-1", "act-2", 1)))
	f.Add("act-1", "", "", []byte(result))
	f.Add("", "lease-a", "", []byte(result))
	f.Add("../act-1", "lease-a", "", []byte(`{"action_id":"../act-1","ok":true,"refusal":"not_idle"}`))
	logs := captureFuzzLogs(f)
	f.Fuzz(func(t *testing.T, id, lease, refusal string, body []byte) {
		// A server never sees a header value with a line break or a NUL.
		if strings.ContainsAny(lease+refusal, "\r\n\x00") {
			return
		}
		backend := &actionBackend{queued: map[string]*types.QueuedAction{"node-a": {
			Node: "node-a", Action: types.Action{ID: "act-1", Type: types.ActionGPUReset},
			LeaseToken: "lease-a", LeaseExpiresAt: time.Now().Add(time.Minute),
		}}}
		target, err := url.Parse(types.AgentActionLeasePath + "/" + url.PathEscape(id) + "/result")
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		request.URL, request.RequestURI = target, target.RequestURI()
		request.Header.Set(types.AgentActionLeaseHeader, lease)
		request.Header.Set(types.AgentActionRefusalHeader, refusal)
		rec := serveAgentRoute(backend, request)
		logs.check(t)

		var want types.ActionResult
		decoded := decodeAgentBody(body, maxAgentEventBytes, &want) == nil
		switch rec.Code {
		case http.StatusNoContent:
			if !decoded || id != "act-1" || want.ActionID != id || lease != "lease-a" {
				t.Fatalf("completed id %q lease %q with %q", id, lease, body)
			}
			if types.KnownRefusal(refusal) {
				want.Refusal = refusal
			}
			if len(backend.results) != 1 || mustJSON(t, backend.results[0]) != mustJSON(t, want) || backend.results[0].Refusal != want.Refusal {
				t.Fatalf("results = %+v, want %+v", backend.results, want)
			}
			return
		case http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusNotFound, http.StatusMethodNotAllowed:
			// The ID does not make a path the route matches.
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
			if backend.rejected {
				t.Fatalf("status %d after the backend saw the result", rec.Code)
			}
			requireSafeRefusal(t, rec)
		case http.StatusForbidden:
			if !decoded || want.ActionID != id || lease == "" {
				t.Fatalf("result of %q under lease %q reached the backend: %q", id, lease, body)
			}
			requireSafeRefusal(t, rec)
		default:
			t.Fatalf("status = %d for id %q lease %q body %q", rec.Code, id, lease, body)
		}
		if len(backend.results) != 0 {
			t.Fatalf("refused result recorded: %+v", backend.results)
		}
	})
}
