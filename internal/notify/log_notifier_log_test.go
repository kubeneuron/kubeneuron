// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// logRecord returns the attributes of the only record of msg in buf.
func logRecord(t *testing.T, buf *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	var found map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec["msg"] == msg {
			if found != nil {
				t.Fatalf("more than one %q record:\n%s", msg, buf.String())
			}
			found = rec
		}
	}
	if found == nil {
		t.Fatalf("no %q record:\n%s", msg, buf.String())
	}
	return found
}

// The log notifier writes an incident notification with the text in the
// message field, so an operator can grep for it and read what happened.
func TestLogNotifierIncidentNotificationFields(t *testing.T) {
	var buf bytes.Buffer
	l := &Log{Logger: slog.New(slog.NewJSONHandler(&buf, nil))}
	inc := &types.Incident{ID: "inc-1", Target: types.Target{Node: "gpu-1"},
		Class: types.ClassXIDApp, State: types.StateExecuting}
	if err := l.Notify(context.Background(), NotifyEvent{Kind: EventOpened, Incident: inc, Message: "opened on gpu-1"}); err != nil {
		t.Fatal(err)
	}
	rec := logRecord(t, &buf, "incident notification")
	want := map[string]any{
		"level": "INFO", "kind": string(EventOpened), "incident": "inc-1", "node": "gpu-1",
		"class": string(types.ClassXIDApp), "state": string(types.StateExecuting), "message": "opened on gpu-1",
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%s = %v, want %v", k, rec[k], v)
		}
	}
}

// An approval request through the log notifier is a warning naming the
// incident, node, class and step.
func TestLogNotifierApprovalRequiredFields(t *testing.T) {
	var buf bytes.Buffer
	l := &Log{Logger: slog.New(slog.NewJSONHandler(&buf, nil))}
	inc := &types.Incident{ID: "inc-2", Target: types.Target{Node: "gpu-2"},
		Class: types.ClassXIDApp, ApprovalEpoch: 1}
	if err := l.RequestApproval(context.Background(), inc, "reboot"); err != nil {
		t.Fatal(err)
	}
	rec := logRecord(t, &buf, "approval required")
	want := map[string]any{
		"level": "WARN", "incident": "inc-2", "node": "gpu-2",
		"class": string(types.ClassXIDApp), "step": "reboot",
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%s = %v, want %v", k, rec[k], v)
		}
	}
}

// A store notice carries no incident; the log notifier writes it as a
// controller notification.
func TestLogNotifierStoreNotices(t *testing.T) {
	for _, ev := range []NotifyEvent{
		{Kind: EventStoreOlder, Message: StoreOlderMessage},
		{Kind: EventStoreOther, Message: StoreOtherMessage},
	} {
		var buf bytes.Buffer
		l := &Log{Logger: slog.New(slog.NewJSONHandler(&buf, nil))}
		if err := l.Notify(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		rec := logRecord(t, &buf, "controller notification")
		if rec["level"] != "WARN" || rec["kind"] != string(ev.Kind) || rec["message"] != ev.Message {
			t.Errorf("%s: record %v", ev.Kind, rec)
		}
	}
}
