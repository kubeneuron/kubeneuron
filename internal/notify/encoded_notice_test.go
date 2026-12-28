// SPDX-License-Identifier: Apache-2.0

package notify_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/notify/pagerduty"
	"github.com/kubeneuron/kubeneuron/internal/notify/slack"
	"github.com/kubeneuron/kubeneuron/internal/notify/webhook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type rejectingSink struct{ body []byte }

func (s *rejectingSink) RoundTrip(r *http.Request) (*http.Response, error) {
	defer func() { _ = r.Body.Close() }()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	s.body = b
	return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Body: http.NoBody}, nil
}

func TestEncodedNoticeOnRejection(t *testing.T) {
	const command = "kubeneuronctl resolve case-1"
	longID := strings.Repeat("界", 600)
	const url = "https://example.invalid"
	sink := &rejectingSink{}
	client := &http.Client{Transport: sink}
	channels := map[string]notify.Notifier{
		"slack":     &slack.Notifier{WebhookURL: url, HTTPClient: client},
		"webhook":   &webhook.Notifier{URL: url, HTTPClient: client},
		"pagerduty": &pagerduty.Notifier{Endpoint: url, RoutingKey: "test", HTTPClient: client},
	}
	for name, n := range channels {
		t.Run(name, func(t *testing.T) {
			for _, long := range []bool{false, true} {
				id := longID
				if name == "pagerduty" && !long {
					// A safe heading fits, but the deduplication key still needs hashing.
					id = strings.Repeat("a", 256)
				}
				msg := strings.Repeat("<&\x01界", 1000) + command
				if long {
					msg = command + strings.Repeat("<&\x01界", 12000)
				}
				delivered := false
				sink.body = nil
				err := notify.NotifyReported(t.Context(), n, notify.NotifyEvent{Kind: notify.EventSuccessorKept, Incident: &types.Incident{ID: id, Target: types.Target{Node: "node"}}, Message: msg, Delivered: func(string) { delivered = true }})
				if err == nil || delivered {
					t.Fatal("413 counted as acceptance")
				}
				b := sink.body
				t.Logf("%d message bytes, %d encoded bytes", len(msg), len(b))
				if !utf8.Valid(b) || len(b) <= len(msg) || !strings.Contains(string(b), command) {
					t.Fatal("missing command or unexpected encoding")
				}
				switch name {
				case "webhook":
					var p webhook.Payload
					if err := json.Unmarshal(b, &p); err != nil || p.Message != msg || p.Incident == nil || p.Incident.ID != id || !strings.Contains(string(b), "\\u0001") {
						t.Fatal("webhook lost data")
					}
				case "slack":
					var p struct{ Text string }
					escaped := strings.NewReplacer("<", "&lt;", "&", "&amp;", "\x01", " ").Replace(msg)
					if err := json.Unmarshal(b, &p); err != nil || !strings.HasSuffix(p.Text, escaped+"\nStep mode so far · could not be read") || !strings.Contains(p.Text, id) {
						t.Fatal("unexpected Slack text")
					}
				case "pagerduty":
					var p struct {
						Key     string `json:"dedup_key"`
						Payload struct {
							Summary string
							Details map[string]string `json:"custom_details"`
						}
					}
					if err := json.Unmarshal(b, &p); err != nil {
						t.Fatal(err)
					}
					summary, detail := p.Payload.Summary, p.Payload.Details["message"]
					const pointer = "This summary is shortened. Read the details of this event before you act."
					want := pointer
					if !long {
						want = "KubeNeuron: a replacement machine of incident " + id + " needs an operator. " + pointer
					}
					if summary != want {
						t.Fatalf("summary = %q, want %q", summary, want)
					}
					sum := sha256.Sum256([]byte("successor-kept/" + id + "/"))
					if p.Key != "sha256:"+hex.EncodeToString(sum[:]) || p.Payload.Details["incident_id"] != id {
						t.Fatal("unexpected deduplication key or incident ID")
					}
					if !strings.Contains(detail, command) || strings.ContainsRune(detail, utf8.RuneError) {
						t.Fatal("missing command or split character in details")
					}
					plain := strings.ReplaceAll(msg, "\x01", " ")
					if !long && detail != plain {
						t.Fatal("lost command beyond the summary")
					}
					if long && (len(detail) < 65534 || len(detail) > 65536 || !strings.HasSuffix(detail, "…") || !strings.HasPrefix(plain, strings.TrimSuffix(detail, "…"))) {
						t.Fatal("message was not cut at a character boundary")
					}
				}
			}
		})
	}
}
