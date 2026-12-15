// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
)

// A refusal for roles is printed as the controller words it: the roles
// missing, what a role is and where the documentation explains them. A 403
// from an earlier controller, without the mark, reads as before.
func TestRoleRefusalIsPrintedAsTheControllerWordsIt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health-checks":
			w.Header().Set(httpapi.RefusalHeader, httpapi.RefusalRoles)
			http.Error(w, httpapi.RoleRefusal("an Extended health check", []string{"diagnostics-extended", "disruption-budget-approver"}, []string{"disruption-budget-approver"}), http.StatusForbidden)
		case "/api/v1/autonomy/plans/plan-a/approve":
			var body struct{ Role string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set(httpapi.RefusalHeader, httpapi.RefusalRoles)
			http.Error(w, httpapi.RoleRefusal("this approval", []string{body.Role}, nil), http.StatusForbidden)
		case "/api/v1/autonomy/plans/plan-b/approve":
			http.Error(w, `authenticated role "safety" is required`, http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"Extended health check", []string{"health-check", "gpu-a", "--profile", "Extended", "--reason", "r"},
			`an Extended health check needs the roles "diagnostics-extended" and "disruption-budget-approver"; this token lacks "disruption-budget-approver". A role is the right "use" on kubeneurons/role-<role> in the API group kubeneuron.io, granted with a ClusterRoleBinding: see ` + httpapi.RolesDocs + "\ncause: 403 Forbidden"},
		{"autonomy approve with the shared operator token", []string{"autonomy", "approve", "plan-a", "--role", "safety"},
			`this approval needs the role "safety"; the shared operator token cannot hold roles. Use your own Kubernetes token: see ` + httpapi.RolesDocs + "\ncause: 403 Forbidden"},
		{"an earlier controller", []string{"autonomy", "approve", "plan-b", "--role", "safety"},
			"The controller recognised the credentials, but they do not allow this request. Use a token whose role allows this command\ncause: 403 Forbidden: authenticated role \"safety\" is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runRoot(t, append([]string{"--server", server.URL, "--token", "kube-token"}, tc.args...)...)
			if err == nil || err.Error() != tc.want {
				t.Errorf("error:\n%v\nwant:\n%s", err, tc.want)
			}
		})
	}
}
