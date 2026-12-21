// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRefusalTextEscapesWhatATerminalActsOn(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`bad request: json: unknown field "x"`, `bad request: json: unknown field "x"`},
		{"naïve résumé ✓", "naïve résumé ✓"},
		{"a\nb\r\tc", `a\nb\r\tc`},
		{"\x1b[2J\x00\x7f\a", `\x1b[2J\x00\x7f\a`},
		{"left\u202eright\u2028\u00a0", `left\u202eright\u2028\u00a0`},
		{"cut \xe2\x82", `cut \xe2\x82`},
	} {
		if got := refusalText(errors.New(tc.in)); got != tc.want {
			t.Errorf("refusalText(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// A decoder refusal names the problem without copying keys or values.
func TestRefusalsDoNotEchoDecoderText(t *testing.T) {
	webhook := New(&recordingBackend{})
	webhook.SetWebhookToken("hook")
	operational, closeStore := newOperationalHTTPServer(t)
	defer closeStore()

	post := func(path, token, contentType, body string) *http.Request {
		request := operatorRequest(http.MethodPost, path, token, body)
		request.Header.Set("Content-Type", contentType)
		request.Header.Set("Idempotency-Key", "refusal")
		return request
	}
	for _, tc := range []struct {
		name    string
		handler http.Handler
		request *http.Request
		quoted  string
		want    string
	}{{
		name:    "alert label key",
		handler: webhook.Routes(),
		request: post("/api/v1/webhooks/alertmanager", "hook", "application/json", `{"alerts":[{"status":"firing","labels":{"node\u001b[2J\nX":1}}]}`),
		quoted:  `node\x1b[2J\nX`,
		want:    "a JSON value has the wrong type",
	}, {
		name:    "agent fault attribute key",
		handler: authenticatedAgentRoutes(&recordingBackend{}),
		request: post("/api/v1/events", "", "application/json", `{"node":"node-a","fault":{"vendor":"nvidia","source":"x","code":"y","attributes":{"k\u001b]0;t\u0007":2}}}`),
		quoted:  `k\x1b]0;t\a`,
		want:    "a JSON value has the wrong type",
	}, {
		name:    "autonomy plan selector key",
		handler: operational,
		request: post("/api/v1/autonomy/plans", "secret", "application/json", `{"actor":"alice","selector":{"pool\u202e":1}}`),
		quoted:  `pool\u202e`,
		want:    "a JSON value has the wrong type",
	}, {
		name:    "candidate YAML value",
		handler: operational,
		request: post("/api/v1/candidates?actor=alice", "secret", "application/yaml", `"\e[2J\nX"`),
		quoted:  "`\\x1b[2J\\nX`",
		want:    "candidate schema:",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tc.handler.ServeHTTP(rec, tc.request)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; answer %q", rec.Code, rec.Body.String())
			}
			requireSafeRefusal(t, rec)
			if strings.Contains(rec.Body.String(), tc.quoted) || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("unclassified refusal %q or echoed input %s", rec.Body.String(), tc.quoted)
			}
		})
	}
}
