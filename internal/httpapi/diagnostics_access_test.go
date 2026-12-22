// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// poison stands for text from a cloud provider or an agent: an ordinary
// reader must not get it in any form.
const poison = "AccessDenied arn:aws:iam::000000000000:role/poison 10.9.8.7"

func diagnosticsServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	inc := &types.Incident{ID: "inc-1", State: types.StateNeedsHuman, Target: types.Target{Node: "n1"},
		Successor: &types.SuccessorRecord{Reason: types.SuccessorRetryReasonPrefix + poison}}
	audit := []*types.AuditEntry{
		// Written since the detail parameter: the own result is shown.
		{IncidentID: "inc-1", Actor: "system", Action: "drain", FromState: types.StateExecuting, ToState: types.StateEvaluating,
			Result: types.StepCompleteNote, Params: map[string]string{types.AuditDetailParam: poison}},
		// Written before it: the result is withheld by the record's kind.
		{IncidentID: "inc-1", Actor: "system", Action: "replace", FromState: types.StateExecuting, ToState: types.StateExecuting,
			Result: types.FailedStepPrefix + poison},
		{IncidentID: "inc-1", Actor: "system", Action: "quarantine", FromState: types.StateExecuting, ToState: types.StateNeedsHuman,
			Result: "KubeNeuron stopped.", Params: map[string]string{types.AuditCauseParam: poison}},
	}
	s, _, _ := basicAuthServer(t)
	s.EnableOperatorAPI(&auditOperator{fakeOperator: &fakeOperator{}, inc: inc, audit: audit}, "static-token")
	return s, s.Routes()
}

// An ordinary read of an incident carries none of the text from a cloud or
// an agent and says where it was left out; the diagnostics route carries it:
// in the two records, the cause, the successor record and its facts.
func TestIncidentDetailWithholdsWhatTheDiagnosticsRouteServes(t *testing.T) {
	_, handler := diagnosticsServer(t)
	plain := getBackup(handler, operatorRequest("GET", "/api/v1/incidents/inc-1", "static-token", ""))
	if plain.Code != http.StatusOK || strings.Contains(plain.Body.String(), "poison") || strings.Contains(plain.Body.String(), "10.9.8.7") {
		t.Fatalf("ordinary read = %d %s", plain.Code, plain.Body.String())
	}
	withheld, _ := json.Marshal(types.AuditDetailsWithheld)
	for _, want := range []string{`"details_withheld":true`, types.StepCompleteNote, string(withheld), "KubeNeuron stopped."} {
		if !strings.Contains(plain.Body.String(), want) {
			t.Fatalf("ordinary read lacks %q: %s", want, plain.Body.String())
		}
	}
	list := getBackup(handler, operatorRequest("GET", "/api/v1/incidents", "static-token", ""))
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), "poison") {
		t.Fatalf("list = %d %s", list.Code, list.Body.String())
	}
	full := getBackup(handler, operatorRequest("GET", "/api/v1/incidents/inc-1/diagnostics", "static-token", ""))
	if full.Code != http.StatusOK || strings.Count(full.Body.String(), "poison") != 5 || strings.Contains(full.Body.String(), "details_withheld") {
		t.Fatalf("diagnostics = %d %s", full.Code, full.Body.String())
	}
}

// An earlier release could end a replacement with the provider's text as the
// reason, and a remove-first plan too. An ordinary reader gets neither it nor
// the fact made of it.
func TestIncidentReadsWithholdTheReasonOfAnEarlierRelease(t *testing.T) {
	for name, inc := range map[string]*types.Incident{
		"add first":    {Successor: &types.SuccessorRecord{Outcome: types.SuccessorHandedOver, Reason: poison}},
		"remove first": {RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstNeedsOperator, Reason: poison}},
	} {
		inc.ID, inc.State, inc.Target.Node = "inc-1", types.StateNeedsHuman, "n1"
		s, _, _ := basicAuthServer(t)
		s.EnableOperatorAPI(&auditOperator{fakeOperator: &fakeOperator{incidents: []*types.Incident{inc}}, inc: inc}, "static-token")
		handler := s.Routes()
		for path, shown := range map[string]bool{"": false, "/inc-1": false, "/inc-1/diagnostics": true} {
			got := getBackup(handler, operatorRequest("GET", "/api/v1/incidents"+path, "static-token", ""))
			if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"outcome"`) || strings.Contains(got.Body.String(), "poison") != shown {
				t.Errorf("%s: incidents%s = %d %s; want the text: %v", name, path, got.Code, got.Body.String(), shown)
			}
		}
	}
}

// Every panel session is refused the diagnostics route and told how to read
// the details instead; its ordinary read keeps working.
func TestDiagnosticsRefusesEveryPanelSession(t *testing.T) {
	s, handler := diagnosticsServer(t)
	signIn := login(t, handler, `{"username":"alice","password":"s3cret-pass"}`)
	if signIn.Code != http.StatusOK {
		t.Fatalf("password sign-in = %d", signIn.Code)
	}
	ssoID, err := s.sessions.create(session{actor: "bob@example.com", method: "oidc"}, sessionTTL)
	if err != nil {
		t.Fatal(err)
	}
	for method, cookie := range map[string]*http.Cookie{"basic": signIn.Result().Cookies()[0], "oidc": {Name: sessionCookie, Value: ssoID}} {
		req := operatorRequest("GET", "/api/v1/incidents/inc-1/diagnostics", "static-token", "")
		req.AddCookie(cookie)
		rec := getBackup(handler, req)
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "poison") ||
			!strings.Contains(rec.Body.String(), "kubeneurons/diagnostics") || !strings.Contains(rec.Body.String(), "--details") {
			t.Fatalf("%s session diagnostics = %d %q, want 403 naming the right", method, rec.Code, rec.Body.String())
		}
		read := operatorRequest("GET", "/api/v1/incidents/inc-1", "", "")
		read.AddCookie(cookie)
		if rec := getBackup(handler, read); rec.Code != http.StatusOK {
			t.Fatalf("%s session read = %d, want 200", method, rec.Code)
		}
	}
}

// A Kubernetes identity needs get on the diagnostics subresource; an
// authenticator that cannot check a subresource refuses it.
func TestDiagnosticsNeedsTheDiagnosticsSubresource(t *testing.T) {
	identity := OperatorIdentity{Actor: "system:serviceaccount:ops:reader", Method: "kubernetes"}
	for _, tc := range []struct {
		name string
		auth OperatorAuthenticator
		want int
	}{
		{"reader", &subresourceAuth{identity: identity, object: map[string]bool{"get": true}}, http.StatusForbidden},
		{"backup right", &subresourceAuth{identity: identity, object: map[string]bool{"get": true}, sub: map[string]bool{"get backup": true}}, http.StatusForbidden},
		{"diagnostics right", &subresourceAuth{identity: identity, object: map[string]bool{"get": true}, sub: map[string]bool{"get diagnostics": true}}, http.StatusOK},
		{"no subresource check", objectOnlyAuth{identity: identity}, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, handler := diagnosticsServer(t)
			s.SetOperatorAuthenticator(tc.auth)
			rec := getBackup(handler, operatorRequest("GET", "/api/v1/incidents/inc-1/diagnostics", "k8s-token", ""))
			if rec.Code != tc.want {
				t.Fatalf("diagnostics = %d %q, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if tc.want == http.StatusForbidden {
				if strings.Contains(rec.Body.String(), "poison") {
					t.Fatalf("refusal carries the details: %q", rec.Body.String())
				}
				if _, ok := tc.auth.(*subresourceAuth); ok && !strings.Contains(rec.Body.String(), `resources: ["kubeneurons/diagnostics"]`) {
					t.Fatalf("refusal does not name the rule: %q", rec.Body.String())
				}
				if rec := getBackup(handler, operatorRequest("GET", "/api/v1/incidents/inc-1", "k8s-token", "")); rec.Code != http.StatusOK {
					t.Fatalf("ordinary read = %d", rec.Code)
				}
			}
		})
	}
}
