// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type decisionLookupStore struct {
	*sqlite.Store
	reads, injectAt int
	value           *types.Approval
	err             error
}

func (s *decisionLookupStore) FirstApprovalDecision(ctx context.Context, id string, epoch int) (*types.Approval, error) {
	s.reads++
	if s.injectAt == s.reads || s.injectAt < 0 {
		return s.value, s.err
	}
	return s.Store.FirstApprovalDecision(ctx, id, epoch)
}

func lookupFixture(t *testing.T) (*Controller, *decisionLookupStore, string, http.Handler) {
	t.Helper()
	c, st, _, run := alertFixtureWith(t, types.ClassECCDBE, autoSettings())
	id := parkedOnAlert(t, c, st, run)
	s := &decisionLookupStore{Store: st}
	c.store = s
	api := httpapi.New(c)
	api.EnableOperatorAPI(c, "test-token")
	return c, s, id, api.Routes()
}

func lookupRequest(t *testing.T, h http.Handler, method, url, body string, want int) *httptest.ResponseRecorder {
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

// The list needs no decision. Each vote checks the round itself, even when
// the incident still awaits the controller's response to an earlier vote.
func TestApprovalLookupFailure(t *testing.T) {
	_, s, id, h := lookupFixture(t)
	st := s.Store
	const path = "/api/v1/incidents"
	const vote = `{"actor":"tester","park_epoch":1}`
	checkRefusals := func(fail bool, want types.ApprovalDecision) {
		t.Helper()
		if fail {
			s.injectAt = -1
			s.err = errors.New("decision lookup failed")
		} else {
			s.injectAt = 0
		}
		trail := mustTrail(t, st, id)
		before, err := st.LatestApproval(t.Context(), id)
		if err != nil || before == nil || before.Decision != want || before.ParkEpoch != 1 {
			t.Fatalf("before = %+v, %v, want %s in round 1", before, err, want)
		}
		reads := s.reads
		list := lookupRequest(t, h, http.MethodGet, path, "", http.StatusOK)
		var rows []map[string]any
		if err := json.Unmarshal(list.Body.Bytes(), &rows); err != nil || len(rows) != 1 || rows[0]["id"] != id ||
			rows[0]["state"] != string(types.StateAwaitingApproval) || rows[0]["decision"] != nil || s.reads != reads {
			t.Fatalf("list = %s, decision reads = %d, err = %v", list.Body, s.reads-reads, err)
		}
		for _, verb := range []string{"approve", "reject"} {
			rec := lookupRequest(t, h, http.MethodPost, path+"/"+id+"/"+verb, vote, http.StatusConflict)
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
	s.injectAt = 0
	lookupRequest(t, h, http.MethodPost, path+"/"+id+"/approve", vote, http.StatusNoContent)
	if n := countAudit(mustTrail(t, st, id), "approval-approved"); n != 1 {
		t.Fatalf("approval-approved rows = %d, want 1", n)
	}
	checkRefusals(true, types.ApprovalApproved)
	checkRefusals(false, types.ApprovalApproved)
}

// A second lookup could hide the first failure or report a decision
// different from the one used to decide whether to show a request.
func TestApprovalDetailUsesOneDecision(t *testing.T) {
	_, s, id, h := lookupFixture(t)
	for _, tc := range []struct {
		name    string
		value   *types.Approval
		err     error
		want    int
		pending bool
	}{
		{"failed", nil, errors.New("lookup failed"), 503, false},
		{"nil", nil, nil, 503, false},
		{"empty", &types.Approval{}, nil, 503, false},
		{"undecided", nil, fmt.Errorf("lookup: %w", store.ErrNotFound), 200, true},
		{"withdrawn", &types.Approval{Decision: types.ApprovalWithdrawn}, nil, 200, false},
		{"approved", &types.Approval{Decision: types.ApprovalApproved}, nil, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, suffix := range []string{"", "/diagnostics"} {
				s.reads, s.injectAt, s.value, s.err = 0, 1, tc.value, tc.err
				rec := lookupRequest(t, h, http.MethodGet, "/api/v1/incidents/"+id+suffix, "", tc.want)
				if s.reads != 1 {
					t.Fatalf("decision reads = %d, want 1", s.reads)
				}
				if tc.want == 200 {
					var detail httpapi.IncidentDetail
					if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
						t.Fatal(err)
					}
					wantDecision := ""
					if tc.value != nil {
						wantDecision = string(tc.value.Decision)
					}
					if (detail.ApprovalStep != "") != tc.pending || (detail.ApprovalDeadline != nil) != tc.pending || detail.Decision != wantDecision {
						t.Fatalf("step=%v deadline=%v decision=%v", detail.ApprovalStep, detail.ApprovalDeadline, detail.Decision)
					}
				}
			}
		})
	}
}

func TestApprovalVoteChecksBothLookups(t *testing.T) {
	for _, verb := range []string{"approve", "reject"} {
		for _, at := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/read-%d", verb, at), func(t *testing.T) {
				_, s, id, h := lookupFixture(t)
				before := mustTrail(t, s.Store, id)
				for _, tc := range []struct {
					value *types.Approval
					err   error
				}{
					{nil, errors.New("lookup failed")}, {nil, nil}, {&types.Approval{}, nil},
				} {
					s.reads, s.injectAt, s.value, s.err = 0, at, tc.value, tc.err
					rec := lookupRequest(t, h, http.MethodPost, "/api/v1/incidents/"+id+"/"+verb, `{"actor":"tester","park_epoch":1}`, 409)
					if s.reads != at || rec.Body.String() != "the decision was not recorded; the controller log has the error\n" {
						t.Fatalf("reads=%d, response=%q", s.reads, rec.Body)
					}
					if _, err := s.Store.FirstApprovalDecision(t.Context(), id, 1); !errors.Is(err, store.ErrNotFound) || !reflect.DeepEqual(before, mustTrail(t, s.Store, id)) {
						t.Fatalf("failed read changed decision or audit: %v", err)
					}
				}
				s.reads, s.injectAt, s.err, s.value = 0, at, fmt.Errorf("lookup: %w", store.ErrNotFound), nil
				lookupRequest(t, h, http.MethodPost, "/api/v1/incidents/"+id+"/"+verb, `{"actor":"tester","park_epoch":1}`, 204)
				if s.reads != 2 {
					t.Fatalf("got %d decision reads", s.reads)
				}
			})
		}
	}
}

func TestApprovalWalkDistinguishesMissingDecision(t *testing.T) {
	c, s, id, _ := lookupFixture(t)
	inc := mustIncident(t, s.Store, id)
	s.injectAt, s.err = -1, fmt.Errorf("lookup: %w", store.ErrNotFound)
	if r, err := c.readApprovalRound(t.Context(), inc); err != nil || r.decision != nil {
		t.Fatalf("wrapped missing decision: round=%+v err=%v", r, err)
	}
	s.err = nil
	if _, err := c.readApprovalRound(t.Context(), inc); err == nil {
		t.Fatal("an empty answer was taken as undecided")
	}
}
