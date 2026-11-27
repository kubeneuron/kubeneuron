// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type poolOperator struct {
	*fakeOperator
	reads int
	pools []types.PoolAvailability
}

func (p *poolOperator) PoolAvailability() types.PoolAvailabilityView {
	p.reads++
	if p.pools != nil {
		return types.PoolAvailabilityView{Pools: p.pools}
	}
	return types.PoolAvailabilityView{Pools: []types.PoolAvailability{{Pool: "workers", Cloud: "GKE", Status: "unknown", Reason: "not checked yet"}}}
}

func TestPoolAvailabilityEndpoint(t *testing.T) {
	op := &poolOperator{fakeOperator: &fakeOperator{}}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, "secret")
	h := s.Routes()
	for _, tc := range []struct {
		token  string
		leader bool
		code   int
	}{{"", true, http.StatusUnauthorized}, {"secret", false, http.StatusServiceUnavailable}, {"secret", true, http.StatusOK}} {
		s.SetReadyCheck(func() bool { return tc.leader })
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, operatorRequest("GET", types.PoolAvailabilityPath, tc.token, ""))
		if rec.Code != tc.code {
			t.Fatalf("got %d want %d", rec.Code, tc.code)
		}
		if rec.Code == http.StatusOK {
			var view types.PoolAvailabilityView
			if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || len(view.Pools) != 1 || view.Pools[0].Status != "unknown" {
				t.Fatalf("response: %s", rec.Body)
			}
		}
	}
	if op.reads != 1 {
		t.Fatalf("snapshot reads: %d", op.reads)
	}
}

// A pool says whether its last check read the pool's tags, and why not; a
// pool whose tags no check reads says nothing about them.
func TestPoolAvailabilitySaysWhetherTagsWereRead(t *testing.T) {
	read, unread := true, false
	op := &poolOperator{fakeOperator: &fakeOperator{}, pools: []types.PoolAvailability{
		{Pool: "read", Cloud: "AKS", TagsRead: &read},
		{Pool: "unread", Cloud: "AKS", TagsRead: &unread, TagsUnreadReason: types.PoolTagsReadFailed},
		{Pool: "unpinned", Cloud: "AKS", TagsRead: &unread, TagsUnreadReason: types.PoolTagsMachineUnknown},
		{Pool: "untagged", Cloud: "GKE"},
	}}
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(op, "secret")
	s.SetReadyCheck(func() bool { return true })
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, operatorRequest("GET", types.PoolAvailabilityPath, "secret", ""))
	var view struct {
		Pools []map[string]any `json:"pools"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || rec.Code != http.StatusOK || len(view.Pools) != 4 {
		t.Fatalf("%d: %s", rec.Code, rec.Body)
	}
	for i, want := range []map[string]any{
		{"tags_read": true},
		{"tags_read": false, "tags_unread_reason": "read-failed"},
		{"tags_read": false, "tags_unread_reason": "node-machine-unknown"},
		{},
	} {
		for _, key := range []string{"tags_read", "tags_unread_reason"} {
			if got, ok := view.Pools[i][key]; got != want[key] || ok != (want[key] != nil) {
				t.Errorf("pool %v: %s = %v, want %v", view.Pools[i]["pool"], key, got, want[key])
			}
		}
	}
}
