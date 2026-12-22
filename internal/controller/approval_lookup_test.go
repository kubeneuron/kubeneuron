// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type decisionLookupStore struct {
	*sqlite.Store
	fail  bool
	reads int
}

func (s *decisionLookupStore) FirstApprovalDecision(ctx context.Context, id string, epoch int) (*types.Approval, error) {
	s.reads++
	if s.fail {
		return nil, errors.New("decision lookup failed")
	}
	return s.Store.FirstApprovalDecision(ctx, id, epoch)
}

// The list needs no decision. Each vote checks the round itself, even when
// the incident still awaits the controller's response to an earlier vote.
func TestApprovalLookupFailure(t *testing.T) {
	c, st, _, run := alertFixtureWith(t, types.ClassECCDBE, autoSettings())
	id := parkedOnAlert(t, c, st, run)
	s := &decisionLookupStore{Store: st}
	c.store = s
	api := httpapi.New(c)
	api.EnableOperatorAPI(c, "test-token")
	h := api.Routes()
	const path = "/api/v1/incidents"
	request := func(method, url, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, url, rec.Code, rec.Body, want)
		}
		return rec
	}
	const vote = `{"actor":"tester","park_epoch":1}`
	checkRefusals := func(fail bool, want types.ApprovalDecision) {
		t.Helper()
		s.fail = fail
		trail := mustTrail(t, st, id)
		before, err := st.LatestApproval(t.Context(), id)
		if err != nil || before == nil || before.Decision != want || before.ParkEpoch != 1 {
			t.Fatalf("before = %+v, %v, want %s in round 1", before, err, want)
		}
		reads := s.reads
		list := request(http.MethodGet, path, "", http.StatusOK)
		var rows []map[string]any
		if err := json.Unmarshal(list.Body.Bytes(), &rows); err != nil || len(rows) != 1 || rows[0]["id"] != id ||
			rows[0]["state"] != string(types.StateAwaitingApproval) || rows[0]["decision"] != nil || s.reads != reads {
			t.Fatalf("list = %s, decision reads = %d, err = %v", list.Body, s.reads-reads, err)
		}
		for _, verb := range []string{"approve", "reject"} {
			rec := request(http.MethodPost, path+"/"+id+"/"+verb, vote, http.StatusConflict)
			if s.reads == reads {
				t.Fatalf("%s skipped the round lookup", verb)
			}
			reads = s.reads
			if fail {
				if rec.Body.String() != "the decision was not recorded; the controller log has the error\n" {
					t.Fatalf("%s during lookup failure = %q", verb, rec.Body)
				}
			} else if rec.Header().Get("X-Approval-Conflict") != "already-decided" || rec.Header().Get("X-Approval-Decision") != "approved" {
				t.Fatalf("%s after approval = %v", verb, rec.Header())
			}
			after, err := st.LatestApproval(t.Context(), id)
			if err != nil || after == nil || *after != *before || !reflect.DeepEqual(mustTrail(t, st, id), trail) {
				t.Fatalf("refused %s changed approval or audit: %+v, %v", verb, after, err)
			}
		}
	}
	checkRefusals(true, types.ApprovalRequested)
	s.fail = false
	request(http.MethodPost, path+"/"+id+"/approve", vote, http.StatusNoContent)
	if n := countAudit(mustTrail(t, st, id), "approval-approved"); n != 1 {
		t.Fatalf("approval-approved rows = %d, want 1", n)
	}
	checkRefusals(true, types.ApprovalApproved)
	checkRefusals(false, types.ApprovalApproved)
}
