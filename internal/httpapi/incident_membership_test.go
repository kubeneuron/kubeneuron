// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestIncidentMembershipResponses(t *testing.T) {
	for _, order := range []string{"add", "remove"} {
		t.Run(order, func(t *testing.T) {
			inc := &types.Incident{ID: order, State: types.StateNeedsHuman, Target: types.Target{Node: "gpu"}}
			state := map[string]string{
				"members":           "original-list",
				"members_elsewhere": ";other-zone-b;other-zone-c",
				"aks_members":       "private-subscription",
				"before":            "public-count",
			}
			if order == "add" {
				state["leaving"] = "departing-machine"
				inc.Successor = &types.SuccessorRecord{Reason: types.SuccessorRetryReasonPrefix + "private-cause"}
				inc.Successor.State = state
			} else {
				inc.RemoveFirst = &types.RemoveFirstRecord{Reason: types.RemoveFirstUnavailableNoted + "private-cause"}
				inc.RemoveFirst.State = state
			}
			s, _, _ := basicAuthServer(t)
			s.EnableOperatorAPI(&auditOperator{fakeOperator: &fakeOperator{incidents: []*types.Incident{inc}}, inc: inc}, "static-token")
			h := s.Routes()
			for _, suffix := range []string{"", "/" + order, "/" + order + "/diagnostics"} {
				route := "/api/v1/incidents" + suffix
				r := getBackup(h, operatorRequest("GET", route, "static-token", ""))
				if r.Code != 200 {
					t.Fatal(route, r.Code)
				}
				data := r.Body.String()
				diag := strings.HasSuffix(route, "/diagnostics")
				for marker, want := range map[string]bool{
					"aks_members": false, "private-subscription": false,
					`"members"`: diag, "original-list": diag,
					"members_elsewhere": diag, "other-zone-b": diag, "other-zone-c": diag,
					`"leaving"`: diag && order == "add", "departing-machine": diag && order == "add",
					"private-cause": diag, "public-count": true,
				} {
					if strings.Contains(data, marker) != want {
						t.Errorf("%s: presence of %q, want %t", route, marker, want)
					}
				}
				if order == "add" && state["leaving"] != "departing-machine" {
					t.Fatal("response changed the recorded machine")
				}
				if state["members"] != "original-list" ||
					state["members_elsewhere"] != ";other-zone-b;other-zone-c" ||
					state["aks_members"] != "private-subscription" {
					t.Fatal("response changed stored membership")
				}
			}
		})
	}
}
