// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// routeRights lists every public route with the right a Kubernetes identity
// needs for it: "get" or "update" on the installation's KubeNeuron object,
// "get backup" and "get diagnostics" for get on its backup and diagnostics
// subresources, "webhook token" for the alert webhooks, and "none" for the
// routes in unauthenticatedRoutes. Before
// adding a route here, decide what its response holds and whether every
// caller with that right may see it: a reader with "get" includes the shared
// operator token and every panel session.
var routeRights = map[string]string{
	"POST /api/v1/webhooks/alertmanager":          "webhook token",
	"POST /api/v1/webhooks/vmalert/api/v2/alerts": "webhook token",
	"GET /healthz":                                              "none",
	"GET /readyz":                                               "none",
	"GET /metrics":                                              "none",
	"GET /{$}":                                                  "none",
	"GET /ui/":                                                  "none",
	"POST /api/v1/login":                                        "none",
	"POST /api/v1/logout":                                       "none",
	"GET /api/v1/session":                                       "none",
	"POST /api/v1/session/token":                                "none",
	"GET /api/v1/auth/oidc/login":                               "none",
	"GET /api/v1/auth/oidc/callback":                            "none",
	"GET /api/v1/incidents":                                     "get",
	"GET /api/v1/incidents/{id}":                                "get",
	"GET /api/v1/incidents/{id}/diagnostics":                    "get diagnostics",
	"POST /api/v1/incidents":                                    "update",
	"POST /api/v1/incidents/{id}/approve":                       "update",
	"POST /api/v1/incidents/{id}/reject":                        "update",
	"GET /api/v1/incidents/{id}/impact-preview":                 "get",
	"POST /api/v1/incidents/{id}/impact-preview/recompute":      "update",
	"POST /api/v1/incidents/{id}/acknowledge":                   "update",
	"POST /api/v1/incidents/{id}/resolve":                       "update",
	"GET /api/v1/readiness":                                     "get",
	"GET /api/v1/audit-events":                                  "get",
	"GET /api/v1/inventory-summary":                             "get",
	"GET /api/v1/nodes":                                         "get",
	"GET /api/v1/nodes/{node}":                                  "get",
	"GET /api/v1/nodes/{node}/readiness":                        "get",
	"GET /api/v1/nodes/{node}/evidence":                         "get",
	"GET /api/v1/nodes/{node}/health-checks":                    "get",
	"GET /api/v1/nodes/{node}/accelerators":                     "get",
	"GET " + types.PoolAvailabilityPath:                         "get",
	"GET " + types.AcceleratorHealthPath:                        "get",
	"GET /api/v1/nodes/{node}/runtime-contract":                 "get",
	"GET /api/v1/nodes/{node}/topology":                         "get",
	"GET /api/v1/runtime-contracts/coverage":                    "get",
	"POST /api/v1/runtime-contract-qualifications":              "update",
	"GET /api/v1/runtime-contract-qualifications":               "get",
	"GET /api/v1/runtime-contract-qualifications/{id}":          "get",
	"POST /api/v1/runtime-contract-qualifications/{id}/observe": "update",
	"POST /api/v1/candidates":                                   "update",
	"GET /api/v1/candidates":                                    "get",
	"GET /api/v1/candidates/{id}":                               "get",
	"DELETE /api/v1/candidates/{id}":                            "update",
	"POST /api/v1/candidates/{id}/preview":                      "update",
	"GET /api/v1/candidates/{id}/preview":                       "get",
	"GET /api/v1/previews":                                      "get",
	"GET /api/v1/previews/{id}":                                 "get",
	"POST /api/v1/health-checks":                                "update",
	"GET /api/v1/health-checks":                                 "get",
	"GET /api/v1/health-checks/{id}":                            "get",
	"POST /api/v1/health-checks/{id}/cancel":                    "update",
	"POST /api/v1/simulations":                                  "update",
	"GET /api/v1/simulations":                                   "get",
	"GET /api/v1/simulations/{id}":                              "get",
	"POST /api/v1/incidents/from-simulation":                    "update",
	"POST /api/v1/autonomy/plans":                               "update",
	"GET /api/v1/autonomy/plans":                                "get",
	"GET /api/v1/autonomy/plans/{id}":                           "get",
	"GET /api/v1/autonomy/plans/{id}/rollout":                   "get",
	"POST /api/v1/autonomy/plans/{id}/simulation":               "update",
	"POST /api/v1/autonomy/plans/{id}/approve":                  "update",
	"POST /api/v1/autonomy/plans/{id}/pause":                    "update",
	"POST /api/v1/autonomy/plans/{id}/resume":                   "update",
	"POST /api/v1/autonomy/plans/{id}/rollback":                 "update",
	"GET /api/v1/report/recovery":                               "get",
	"GET /api/v1/targets":                                       "get",
	"GET /api/v1/runtime-config":                                "get",
	"GET " + StoreRetentionPath:                                 "get",
	"GET " + NotificationDropsPath:                              "get",
	"GET " + ProviderHoldsPath:                                  "get",
	"GET /api/v1/version":                                       "get",
	"GET /api/v1/pause":                                         "get",
	"POST /api/v1/pause":                                        "update",
	"DELETE /api/v1/pause":                                      "update",
	"GET /api/v1/backup":                                        "get backup",
}

// Every public route is listed in routeRights with the right it asks
// Kubernetes for. A new route fails here until it is listed, and a route that
// changes the right it asks for fails until the list says so.
func TestEveryPublicRouteIsListedWithItsRight(t *testing.T) {
	s, _, _ := basicAuthServer(t)
	s.SetMetricsHandler(http.NotFoundHandler())
	s.ui = http.NotFoundHandler()
	s.SetBackupStore(t.Context(), nopBackupStore{}, t.TempDir())
	// It refuses everything, so no handler runs, and keeps what each request
	// asked for.
	auth := &subresourceAuth{}
	s.SetOperatorAuthenticator(auth)
	rec := &routeRecorder{}
	s.registerPublicRoutes(rec)
	registered := map[string]bool{}
	for i, route := range rec.routes {
		registered[route.pattern] = true
		want, listed := routeRights[route.pattern]
		if !listed {
			t.Errorf("%s is not in routeRights; list it with the right it needs, after checking what its response holds", route.pattern)
			continue
		}
		if _, public := unauthenticatedRoutes[route.pattern]; public != (want == "none") {
			t.Errorf("%s: routeRights says %q, unauthenticatedRoutes disagrees", route.pattern, want)
		}
		if want == "none" {
			continue
		}
		auth.asked = nil
		method, path, _ := strings.Cut(route.pattern, " ")
		req := operatorRequest(method, concretePath(path), "kubernetes-token", "{}")
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = fmt.Sprintf("10.%d.%d.2:40000", i/250, i%250)
		route.handler(httptest.NewRecorder(), req)
		got := "webhook token"
		if len(auth.asked) > 0 {
			got = strings.Join(auth.asked, ", ")
		}
		if got != want {
			t.Errorf("%s asks for %q, routeRights says %q", route.pattern, got, want)
		}
	}
	for pattern := range routeRights {
		if !registered[pattern] {
			t.Errorf("routeRights lists %s, which is not registered; remove it", pattern)
		}
	}
}

// agentRoutes lists every route of the agent listener and what its response
// holds. Each one answers only an authenticated agent, about its own node.
var agentRoutes = map[string]string{
	"POST /api/v1/events":                                 "status only",
	"GET " + types.AgentRegistrationPath:                  "the protocol the controller speaks",
	"POST " + types.AgentRegistrationPath:                 "status only",
	"GET " + types.AgentRegistrationV2Path:                "the protocol the controller speaks",
	"POST " + types.AgentRegistrationV2Path:               "status only",
	"GET " + types.AgentAcceleratorProfilePath:            "the runtime profile of the agent's own node",
	"POST " + types.AgentSignalSourcesPath:                "status only",
	"POST " + types.AgentAcceleratorReportPath:            "status only",
	"GET " + types.AgentActionLeasePath:                   "the next action for the agent's own node",
	"POST " + types.AgentActionLeasePath + "/{id}/result": "status only",
}

// A new agent route fails here until it is listed with what it returns.
func TestEveryAgentRouteIsListed(t *testing.T) {
	rec := &routeRecorder{}
	New(&registrationBackend{}).registerAgentRoutes(rec)
	registered := map[string]bool{}
	for _, route := range rec.routes {
		registered[route.pattern] = true
		if _, listed := agentRoutes[route.pattern]; !listed {
			t.Errorf("%s is not in agentRoutes; list it with what its response holds", route.pattern)
		}
	}
	for pattern := range agentRoutes {
		if !registered[pattern] {
			t.Errorf("agentRoutes lists %s, which is not registered; remove it", pattern)
		}
	}
}
