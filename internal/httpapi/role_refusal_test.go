// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// A refusal for roles names every role the request needs and the token
// lacks, says that KubeNeuron reads roles from the token's Kubernetes groups
// and where the documentation explains them. It shows nothing the token
// holds: no other group, no user name. Who is allowed does not change.
func TestRoleRefusalNamesEveryMissingRole(t *testing.T) {
	const (
		lacks  = ". KubeNeuron reads roles from the Kubernetes groups of the token: see " + RolesDocs + "\n"
		shared = "; the shared operator token cannot hold roles. Use your own Kubernetes token: see " + RolesDocs + "\n"
		both   = `an Extended health check needs the roles "diagnostics-extended" and "disruption-budget-approver"`
	)
	handler, closeStore := newOperationalHTTPServer(t, roleTokenAuthenticator{
		"no-roles":         {Actor: "kn-private-user", Method: "kubernetes", Roles: []string{"kn-private-group", "system:authenticated"}},
		"diagnostics-only": {Actor: "kn-private-user", Method: "kubernetes", Roles: []string{"kn-private-group", roleExtendedDiagnostics}},
		"approver-only":    {Actor: "kn-private-user", Method: "kubernetes", Roles: []string{roleDisruptionBudgetApprover}},
		"both-roles":       {Actor: "kn-private-user", Method: "kubernetes", Roles: []string{"kn-private-group", roleDisruptionBudgetApprover, roleExtendedDiagnostics}},
		"platform":         {Actor: "kn-private-user", Method: "kubernetes", Roles: []string{"kn-private-group", "platform"}},
	})
	defer closeStore()

	send := func(t *testing.T, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := operatorRequest(http.MethodPost, path, token, body)
		request.Header.Set("Idempotency-Key", "role-refusal-"+token+"-"+strings.ReplaceAll(path, "/", "-"))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, request)
		return rec
	}
	refused := func(t *testing.T, rec *httptest.ResponseRecorder, want string) {
		t.Helper()
		if rec.Code != http.StatusForbidden || rec.Header().Get(RefusalHeader) != RefusalRoles {
			t.Fatalf("refusal = %d %q %s, want 403 with %s: %s", rec.Code, rec.Header().Get(RefusalHeader), rec.Body.String(), RefusalHeader, RefusalRoles)
		}
		if got := rec.Body.String(); got != want {
			t.Errorf("refusal:\n%s\nwant:\n%s", got, want)
		}
		for _, private := range []string{"kn-private", "system:authenticated"} {
			if strings.Contains(rec.Body.String(), private) {
				t.Errorf("refusal shows %q from the token: %s", private, rec.Body.String())
			}
		}
	}

	const extended = `{"actor":"someone","node":"gpu-a","profile":"Extended","reason":"investigate reset"}`
	for _, tc := range []struct{ name, token, want string }{
		{"none of the roles", "no-roles", both + `; this token lacks "diagnostics-extended" and "disruption-budget-approver"` + lacks},
		{"one role missing", "diagnostics-only", both + `; this token lacks "disruption-budget-approver"` + lacks},
		{"the other role missing", "approver-only", both + `; this token lacks "diagnostics-extended"` + lacks},
		{"the shared operator token", "secret", both + shared},
	} {
		t.Run("Extended health check, "+tc.name, func(t *testing.T) {
			refused(t, send(t, "/api/v1/health-checks", tc.token, extended), tc.want)
		})
	}
	t.Run("Extended health check, both roles", func(t *testing.T) {
		if rec := send(t, "/api/v1/health-checks", "both-roles", extended); rec.Code != http.StatusCreated {
			t.Fatalf("both roles = %d %s, want 201", rec.Code, rec.Body.String())
		}
	})

	const approve = `{"role":"safety","resource_version":1}`
	t.Run("autonomy approve, role missing", func(t *testing.T) {
		refused(t, send(t, "/api/v1/autonomy/plans/plan-a/approve", "platform", approve),
			`this approval needs the role "safety"; this token lacks it`+lacks)
	})
	t.Run("autonomy approve, the shared operator token", func(t *testing.T) {
		refused(t, send(t, "/api/v1/autonomy/plans/plan-a/approve", "secret", `{"actor":"someone","role":"safety","resource_version":1}`),
			`this approval needs the role "safety"`+shared)
	})
	t.Run("autonomy approve, role held", func(t *testing.T) {
		// Past the role check the plan is looked up, and there is none.
		rec := send(t, "/api/v1/autonomy/plans/plan-a/approve", "platform", `{"role":"platform","resource_version":1}`)
		if rec.Code == http.StatusForbidden {
			t.Fatalf("held role refused: %s", rec.Body.String())
		}
	})
}

// The section a role refusal points to is in the documentation, under the
// heading whose anchor it names.
func TestRoleRefusalPointsToADocsSection(t *testing.T) {
	file, anchor, _ := strings.Cut(RolesDocs, "#")
	raw, err := os.ReadFile("../../" + file)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		heading, ok := strings.CutPrefix(line, "### ")
		if ok && strings.ReplaceAll(strings.ToLower(heading), " ", "-") == anchor {
			return
		}
	}
	t.Fatalf("%s has no heading with the anchor %q", file, anchor)
}
