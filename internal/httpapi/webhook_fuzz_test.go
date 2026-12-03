// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// fuzzWebhookNodes are the nodes the inventory behind the webhook fuzz
// targets knows; an alert for any other node is dropped.
var fuzzWebhookNodes = map[string]bool{"n1": true, "gpu-node-1": true}

var webhookFuzzSeeds = []string{
	`{"version":"4","groupKey":"{}:{}","status":"firing","receiver":"kubeneuron","alerts":[{"status":"firing","labels":{"alertname":"GpuDoubleBitEccVolatile","node":"n1","UUID":"GPU-1","gpu":"0","severity":"critical"},"annotations":{"summary":"s","runbook_url":"https://runbooks.example/ecc"},"startsAt":"2026-07-01T12:00:00Z","endsAt":"0001-01-01T00:00:00Z","fingerprint":"abc"}]}`,
	`{"alerts":[{"status":"firing","labels":{"alertname":"GpuRowRemapFailure","node":"ghost-node"}}]}`,
	`{"alerts":[{"status":"firing","labels":{"alertname":"GpuRowRemapFailure","node":" n1\t"}}]}`,
	`{"alerts":[{"status":"firing","labels":{"alertname":"GpuTempCritical","instance":"gpu-node-1:9400","gpu":"-1"}}]}`,
	`{"alerts":[{"status":"resolved","labels":{"alertname":"GpuPowerBrake","Hostname":"n1"},"endsAt":"2026-07-01T12:00:00Z"}]}`,
	`{"alerts":[{"status":"firing","labels":{"alertname":"KubeNeuronAgentDown","node":"n1","severity":"emergency"},"endsAt":"2999-01-01T00:00:00Z"}]}`,
	`{"alerts":[{"status":"firing","labels":{"alertname":5}}]}`,
	`{"alerts":[{"status":"firing","labels":{"node\u001b[2J\nX":1}}]}`,
	`{"alerts":[]} {"alerts":[]}`,
	`{"alerts":`,
	`[]`,
	``,
}

// FuzzAlertmanagerWebhook posts arbitrary bodies to the Alertmanager webhook
// with its token, so each one reaches the decoder and the alert mapping. A
// body is refused whole, with a 400 or 413 that records nothing and echoes
// nothing unescaped, or it is accepted with a 202 and becomes exactly the
// signals of its firing, mapped alerts for known nodes.
func FuzzAlertmanagerWebhook(f *testing.F) {
	for _, seed := range webhookFuzzSeeds {
		f.Add([]byte(seed))
	}
	logs := captureFuzzLogs(f)
	f.Fuzz(func(t *testing.T, body []byte) {
		var payload detect.AlertmanagerWebhook
		decoded := json.Unmarshal(body, &payload) == nil && len(body) <= maxAlertmanagerBytes
		checkWebhookPost(t, logs, "/api/v1/webhooks/alertmanager", body, http.StatusAccepted, decoded, func() []detect.Alert {
			return payload.Alerts
		})
	})
}

// FuzzVMAlertWebhook is FuzzAlertmanagerWebhook for the route vmalert posts
// to: a bare list of alerts, each firing until its endsAt has passed.
func FuzzVMAlertWebhook(f *testing.F) {
	for _, seed := range webhookFuzzSeeds {
		f.Add([]byte(seed))
		var payload detect.AlertmanagerWebhook
		if json.Unmarshal([]byte(seed), &payload) == nil && len(payload.Alerts) > 0 {
			list, err := json.Marshal(payload.Alerts)
			if err != nil {
				f.Fatal(err)
			}
			f.Add(list)
		}
	}
	logs := captureFuzzLogs(f)
	f.Fuzz(func(t *testing.T, body []byte) {
		var posted []detect.Alert
		decoded := json.Unmarshal(body, &posted) == nil && len(body) <= maxAlertmanagerBytes
		before := time.Now()
		checkWebhookPost(t, logs, vmalertPath, body, http.StatusOK, decoded, func() []detect.Alert {
			after := time.Now()
			for i := range posted {
				if end := posted[i].EndsAt; !end.Before(before) && !end.After(after) {
					return nil // firing or resolved depends on the handler's clock
				}
				posted[i].Status = "resolved"
				if posted[i].EndsAt.IsZero() || posted[i].EndsAt.After(after) {
					posted[i].Status = "firing"
				}
			}
			return posted
		})
	})
}

// checkWebhookPost posts body to path with the webhook token and checks the
// answer against what the body decodes to: alerts returns the decoded
// alerts once the request is served, or nil when they cannot be told.
func checkWebhookPost(t *testing.T, logs *fuzzLogs, path string, body []byte, accepted int, decoded bool, alerts func() []detect.Alert) {
	t.Helper()
	backend := &recordingBackend{}
	server := New(backend)
	server.SetWebhookToken("hook")
	server.EnableOperatorAPI(&inventoryOperator{fakeOperator: &fakeOperator{}, known: fuzzWebhookNodes}, "op")
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer hook")
	rec := httptest.NewRecorder()
	server.Routes().ServeHTTP(rec, request)
	logs.check(t)

	switch rec.Code {
	case accepted:
		if !decoded {
			t.Fatalf("accepted a body that does not decode: %q", body)
		}
		var want []types.Signal
		list := alerts()
		if list == nil {
			return
		}
		for _, alert := range list {
			if sig, ok := detect.SignalFromAlert(alert); ok && fuzzWebhookNodes[sig.Target.Node] {
				want = append(want, sig)
			}
		}
		if got, wantJSON := mustJSON(t, backend.signals), mustJSON(t, want); got != wantJSON {
			t.Fatalf("signals = %s, want %s", got, wantJSON)
		}
		if wantRecorded := min(len(want), 1); backend.recorded != wantRecorded {
			t.Fatalf("recorded the first accepted alert %d times for %d signals", backend.recorded, len(want))
		}
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		if decoded {
			t.Fatalf("refused with %d a body that decodes: %q", rec.Code, body)
		}
		if len(backend.signals) != 0 || backend.recorded != 0 {
			t.Fatalf("refused body recorded %d signals", len(backend.signals))
		}
		requireSafeRefusal(t, rec)
	default:
		t.Fatalf("status = %d for %q", rec.Code, body)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// requireSafeRefusal fails unless rec refuses in plain text that a browser
// may not sniff as markup and that echoes nothing unescaped.
func requireSafeRefusal(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Fatalf("refusal %d has Content-Type %q", rec.Code, got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("refusal %d has X-Content-Type-Options %q", rec.Code, got)
	}
	if text, ok := strings.CutSuffix(rec.Body.String(), "\n"); !ok || !printable(text) {
		t.Fatalf("refusal %d echoes input unescaped: %q", rec.Code, rec.Body.String())
	}
}

// printable reports whether s is valid UTF-8 and every rune of it is
// printable by strconv.IsPrint: no control character, no line or paragraph
// separator, no format character such as a bidirectional override, and no
// space but U+0020. Such a rune is what a terminal or a log reader acts on.
func printable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !strconv.IsPrint(r) {
			return false
		}
	}
	return true
}

// fuzzLogs keeps the messages logged through the default logger while a
// fuzz target runs. Messages must be fixed text: the default handler writes
// a message as it is, and quotes only attribute values.
type fuzzLogs struct {
	mu       sync.Mutex
	messages []string
}

func captureFuzzLogs(f *testing.F) *fuzzLogs {
	logs := &fuzzLogs{}
	saved := slog.Default()
	slog.SetDefault(slog.New(logs))
	f.Cleanup(func() { slog.SetDefault(saved) })
	return logs
}

func (l *fuzzLogs) check(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, message := range l.messages {
		if !printable(message) {
			t.Fatalf("logged a message with input in it: %q", message)
		}
	}
	l.messages = l.messages[:0]
}

func (l *fuzzLogs) Enabled(context.Context, slog.Level) bool { return true }

func (l *fuzzLogs) Handle(_ context.Context, record slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.messages = append(l.messages, record.Message)
	return nil
}

func (l *fuzzLogs) WithAttrs([]slog.Attr) slog.Handler { return l }

func (l *fuzzLogs) WithGroup(string) slog.Handler { return l }
