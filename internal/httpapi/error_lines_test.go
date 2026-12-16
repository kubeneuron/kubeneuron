// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var errStoreDown = errors.New("store down")

// failingOperator fails every read and the pause the error lines below
// answer for.
type failingOperator struct{ *fakeOperator }

func (failingOperator) ListIncidents(context.Context, []string, string, int) ([]*types.Incident, error) {
	return nil, errStoreDown
}
func (failingOperator) Nodes(context.Context) ([]*types.Node, error)  { return nil, errStoreDown }
func (failingOperator) SetPaused(context.Context, bool, string) error { return errStoreDown }
func (failingOperator) KeptMachines(context.Context) ([]types.KeptIncident, error) {
	return nil, errStoreDown
}
func (failingOperator) RecoveryReport(context.Context, time.Duration) (*types.RecoveryReport, error) {
	return nil, errStoreDown
}

// A failed list, report, pause or resume answers with what to do next and
// writes the error, and only the error, to the controller log: the answer
// says the log has it.
func TestFailedReadsAndPauseSayWhatToDoAndLogTheError(t *testing.T) {
	const pauseLine = "the pause or resume was not completed, and automation may be paused or not: check it with kubeneuronctl status, then send the request again; the controller log has the error"
	for _, tc := range []struct {
		method, path, body string
		code               int
		answer, logged     string
	}{
		{"GET", "/api/v1/incidents?node=gpu-query-7&state=OPEN", "", http.StatusInternalServerError,
			"listing incidents failed; the controller log has the error", "listing incidents failed"},
		{"GET", "/api/v1/nodes", "", http.StatusInternalServerError,
			"listing nodes failed; the controller log has the error", "listing nodes failed"},
		{"GET", "/api/v1/targets", "", http.StatusInternalServerError,
			"listing nodes failed; the controller log has the error", "listing nodes failed"},
		{"GET", "/api/v1/incidents?kept_machines=true", "", http.StatusInternalServerError,
			"listing kept machines failed; the controller log has the error", "listing kept machines failed"},
		{"GET", "/api/v1/report/recovery?window=24h", "", http.StatusInternalServerError,
			"recovery report failed; the controller log has the error", "recovery report failed"},
		{"POST", "/api/v1/pause", `{"actor":"alice"}`, http.StatusServiceUnavailable,
			pauseLine, "pausing or resuming automation failed"},
		{"DELETE", "/api/v1/pause?actor=alice", "", http.StatusServiceUnavailable,
			pauseLine, "pausing or resuming automation failed"},
	} {
		logged := captureLog(t)
		rec := httptest.NewRecorder()
		operatorServer(failingOperator{&fakeOperator{}}, "secret").ServeHTTP(rec, operatorRequest(tc.method, tc.path, "secret", tc.body))
		if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.answer {
			t.Errorf("%s %s: %d %q, want %d %q", tc.method, tc.path, rec.Code, rec.Body.String(), tc.code, tc.answer)
		}
		log := logged.String()
		if !strings.Contains(log, "level=ERROR") || !strings.Contains(log, `msg="`+tc.logged+`"`) || !strings.Contains(log, `err="store down"`) {
			t.Errorf("%s %s: log %q, want %q with the error", tc.method, tc.path, log, tc.logged)
		}
		for _, kept := range []string{"gpu-query-7", "alice", "secret", "Bearer"} {
			if strings.Contains(log, kept) {
				t.Errorf("%s %s: log %q holds %q", tc.method, tc.path, log, kept)
			}
		}
	}
}
