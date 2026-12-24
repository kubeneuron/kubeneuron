// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// The readiness state filter takes every state, NotApplicable included, and
// names them all when it refuses one.
func TestReadinessStateFilterTakesEveryState(t *testing.T) {
	handler, closeStore := newOperationalHTTPServer(t)
	defer closeStore()
	for state, want := range map[string]string{
		"Eligible": `"node":"gpu-a"`, "ObservedOnly": `"items":[]`, "Blocked": `"items":[]`,
		"Unknown": `"items":[]`, "NotApplicable": `"items":[]`,
		" eLiGiBlE ": `"node":"gpu-a"`, "bLoCkEd": `"items":[]`,
		"NOTAPPLICABLE": `"items":[]`, "   ": `"node":"gpu-a"`,
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/readiness?state="+url.QueryEscape(state), "secret", ""))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("state=%s: %d %s", state, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/readiness?state=NoGPUs", "secret", ""))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "state must be Eligible, ObservedOnly, Blocked, Unknown, or NotApplicable") {
		t.Errorf("state=NoGPUs: %d %s", rec.Code, rec.Body.String())
	}
}
