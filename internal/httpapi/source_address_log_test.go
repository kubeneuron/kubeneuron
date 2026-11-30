// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The operator API and the webhook log the source address of a request they
// refuse for its credentials, and the webhook that of an alert it drops for a
// node it does not know. The address is the connection's, not one a header
// names.
func TestRefusalsLogTheSourceAddressOfTheConnection(t *testing.T) {
	var logged bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(saved) })

	withToken := New(&registrationBackend{})
	withToken.EnableOperatorAPI(&inventoryOperator{fakeOperator: &fakeOperator{}, known: map[string]bool{"known-node": true}}, "op")
	withToken.SetWebhookToken("hook")
	withoutToken := New(&registrationBackend{})
	unknownNode := `{"alerts":[{"status":"firing","labels":{"alertname":"GpuRowRemapFailure","node":"ghost-node"}}]}`
	for _, tc := range []struct {
		name, method, path, token, body, line string
		handler                               http.Handler
		code                                  int
	}{
		{"operator API, wrong token", http.MethodGet, "/api/v1/pause", "wrong", "", "operator authentication failed", withToken.Routes(), http.StatusUnauthorized},
		{"operator API, no token", http.MethodGet, "/api/v1/pause", "", "", "operator authentication failed", withToken.Routes(), http.StatusUnauthorized},
		{"webhook, wrong token", http.MethodPost, "/api/v1/webhooks/alertmanager", "wrong", `{"alerts":[]}`, "webhook authentication failed", withToken.Routes(), http.StatusUnauthorized},
		{"webhook without a configured token", http.MethodPost, "/api/v1/webhooks/alertmanager", "hook", `{"alerts":[]}`, "no webhook token configured", withoutToken.Routes(), http.StatusUnauthorized},
		{"webhook, alert for an unknown node", http.MethodPost, "/api/v1/webhooks/alertmanager", "hook", unknownNode, "dropping Alertmanager alert for unknown node", withToken.Routes(), http.StatusAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged.Reset()
			req := operatorRequest(tc.method, tc.path, tc.token, tc.body)
			req.RemoteAddr = "198.51.100.7:40000"
			req.Header.Set("X-Forwarded-For", "203.0.113.9")
			rec := httptest.NewRecorder()
			tc.handler.ServeHTTP(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("status = %d, want %d", rec.Code, tc.code)
			}
			out := logged.String()
			if !strings.Contains(out, tc.line) || !strings.Contains(out, "remote=198.51.100.7") {
				t.Fatalf("log does not name the source address with %q:\n%s", tc.line, out)
			}
			if strings.Contains(out, "203.0.113.9") {
				t.Fatalf("log names the address of a header, not of the connection:\n%s", out)
			}
		})
	}
}
