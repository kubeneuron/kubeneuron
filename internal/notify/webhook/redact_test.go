// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The endpoint URL (and any token) is a credential: no delivery error may
// repeat its path, query or userinfo.
func TestDeliveryErrorsNeverCarryTheEndpointSecret(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer failing.Close()

	for name, base := range map[string]string{"unreachable": closed.URL, "non-2xx": failing.URL} {
		target := strings.Replace(base, "://", "://user:pw@", 1) + "/services/T0/B0/pathsecret?token=querysecret"
		n := &Notifier{URL: target, Token: "bearer-secret"}
		err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventOpened, Incident: &types.Incident{ID: "inc-1"}})
		if err == nil {
			t.Fatalf("%s: want a delivery error", name)
		}
		for _, leak := range []string{"pathsecret", "querysecret", "user:pw", "/services/", "bearer-secret", "routing-secret"} {
			if strings.Contains(err.Error(), leak) {
				t.Fatalf("%s: error leaks %q: %v", name, leak, err)
			}
		}
	}
}

type replyTransport struct{ err error }

func (r replyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	if r.err != nil {
		return nil, r.err
	}
	return &http.Response{StatusCode: 599, Status: "599 receiver-private", Body: io.NopCloser(strings.NewReader("receiver-private"))}, nil
}

func TestWebhookClassifiesReceiverAndClientFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		url   string
		cause error
		want  string
	}{
		{"status", "https://example.invalid", nil, "webhook: endpoint returned HTTP 599"},
		{"transport", "https://example.invalid", errors.New("transport-private"), "webhook: request failed"},
		{"timeout", "https://example.invalid", context.DeadlineExceeded, "webhook: request failed"},
		{"request", "https://bad host/private", nil, "webhook: could not build request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &Notifier{URL: tc.url, HTTPClient: &http.Client{Transport: replyTransport{tc.cause}}}
			err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventOpened, Incident: &types.Incident{ID: "test"}})
			if err == nil || err.Error() != tc.want || (tc.cause != nil && !errors.Is(err, tc.cause)) {
				t.Fatalf("got %v, want %s with cause preserved", err, tc.want)
			}
		})
	}
}

// Exercise the actual worker, including the last error recorded for a
// failed approval request. The notice text is still part of the log.
func TestWebhookStatusInRetryAndDeadLetterLogs(t *testing.T) {
	for _, kind := range []string{"notification", "approval request"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				n := New("https://example.invalid/sink-private", "bearer-private")
				n.HTTPClient = &http.Client{Transport: replyTransport{}}
				a := notify.NewAsync(n, slog.New(slog.NewJSONHandler(&logs, nil)))
				a.Channel = "webhook"
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				inc := &types.Incident{ID: "inc-test"}
				const message = "operator resolved the incident"
				var err error
				if kind == "notification" {
					err = a.Notify(ctx, notify.NotifyEvent{Kind: notify.EventOpened, Incident: inc, Message: message})
				} else {
					err = a.RequestApproval(ctx, inc, "reboot")
				}
				if err != nil {
					t.Fatal(err)
				}
				a.Start(ctx)
				time.Sleep(time.Minute)
				synctest.Wait()
				if strings.Contains(logs.String(), "-private") {
					t.Fatalf("log contains receiver or credential text: %s", logs.String())
				}
				var retries, last int
				dec := json.NewDecoder(&logs)
				for dec.More() {
					var line struct{ Msg, Err, Message string }
					if err := dec.Decode(&line); err != nil {
						t.Fatal(err)
					}
					if line.Err != "webhook: endpoint returned HTTP 599" {
						t.Fatalf("unexpected delivery error %q", line.Err)
					}
					switch {
					case strings.Contains(line.Msg, "retrying"):
						retries++
					case line.Msg == kind+" dead-lettered after retries":
						last++
						if kind == "notification" && line.Message != message {
							t.Errorf("dead letter lost original message: %q", line.Message)
						}
					}
				}
				if retries != 3 || last != 1 {
					t.Fatalf("got %d retries, %d dead letters", retries, last)
				}
			})
		})
	}
}
