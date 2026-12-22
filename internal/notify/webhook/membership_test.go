// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestWebhookWithholdsReplacementMembership(t *testing.T) {
	for key, list := range map[string]string{
		"aks_members":       `{"Original":[{"Name":"private-machine","ResourceID":"/subscriptions/private-sub/resourceGroups/group/providers/Microsoft.Compute/virtualMachineScaleSets/pool/virtualMachines/2"}]}`,
		"members":           "private-machine,another-machine",
		"leaving":           "private-machine",
		"members_elsewhere": ";private-machine,another-machine;third-machine",
	} {
		for _, order := range []string{"add", "remove"} {
			t.Run(order+"/"+key, func(t *testing.T) {
				inc := &types.Incident{ID: "incident", State: types.StateNeedsHuman, Target: types.Target{Node: "gpu-1"}}
				state := map[string]string{"before": "3", "zone": "example"}
				if order == "add" {
					inc.Successor = &types.SuccessorRecord{Reason: "kept"}
					inc.Successor.State = state
				} else {
					inc.RemoveFirst = &types.RemoveFirstRecord{Reason: "held"}
					inc.RemoveFirst.State = state
				}
				want, err := json.Marshal(inc)
				if err != nil {
					t.Fatal(err)
				}
				state[key] = list
				original := inc.Clone()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					var got struct {
						Incident json.RawMessage `json:"incident"`
					}
					if err := json.Unmarshal(body, &got); err != nil {
						t.Error(err)
						return
					}
					for _, marker := range []string{key, "private-machine", "private-sub"} {
						if bytes.Contains(body, []byte(marker)) {
							t.Errorf("payload includes %s", marker)
						}
					}
					if !bytes.Equal(got.Incident, want) {
						t.Errorf("incident differs from the original without membership: %s", got.Incident)
					}
				}))
				defer server.Close()
				n := New(server.URL, "")
				if err := n.Notify(t.Context(), notify.NotifyEvent{Kind: notify.EventNeedsHuman, Incident: inc, Message: "check the pool"}); err != nil {
					t.Fatal(err)
				}
				if err := n.RequestApproval(t.Context(), inc, "replace"); err != nil {
					t.Fatal(err)
				}
				if original.Successor != nil && inc.Successor.State[key] != list || original.RemoveFirst != nil && inc.RemoveFirst.State[key] != list {
					t.Fatal("delivery changed the stored membership")
				}
			})
		}
	}
}
