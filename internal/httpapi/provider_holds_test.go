// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type providerHoldOperator struct {
	fakeOperator
	lines []types.ProviderHoldLine
}

func (o *providerHoldOperator) ProviderHolds(context.Context) []types.ProviderHoldLine {
	return o.lines
}

// /api/v1/provider-holds gives an authenticated operator the lines of the
// provider holds incidents wait in, as kubeneuronctl status prints them; a
// standby, and a controller that does not report them, answer 503.
func TestProviderHoldsReportsTheLines(t *testing.T) {
	holds := &providerHoldOperator{lines: []types.ProviderHoldLine{{Codes: []string{"repair-unconfirmed"}, Incidents: []string{"a", "b"},
		Line: "2 incidents wait: the cloud provider cannot confirm the node's group."}}}
	for name, tc := range map[string]struct {
		operator OperatorBackend
		standby  bool
		token    string
		code     int
		body     string
	}{
		"holds": {holds, false, "secret", http.StatusOK,
			`{"holds":[{"codes":["repair-unconfirmed"],"incidents":["a","b"],"line":"2 incidents wait: the cloud provider cannot confirm the node's group."}]}` + "\n"},
		"none":            {&providerHoldOperator{}, false, "secret", http.StatusOK, `{"holds":[]}` + "\n"},
		"standby":         {holds, true, "secret", http.StatusServiceUnavailable, ""},
		"unauthenticated": {holds, false, "", http.StatusUnauthorized, ""},
		"not reported":    {&fakeOperator{}, false, "secret", http.StatusServiceUnavailable, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(&registrationBackend{})
			s.EnableOperatorAPI(tc.operator, "secret")
			s.SetReadyCheck(func() bool { return !tc.standby })
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, operatorRequest(http.MethodGet, ProviderHoldsPath, tc.token, ""))
			if rec.Code != tc.code || tc.body != "" && rec.Body.String() != tc.body {
				t.Fatalf("GET = %d %s, want %d %s", rec.Code, rec.Body.String(), tc.code, tc.body)
			}
			if tc.standby && rec.Header().Get(UnavailableHeader) != UnavailableStandby {
				t.Fatalf("standby answered without %s: %s", UnavailableHeader, UnavailableStandby)
			}
		})
	}
}
