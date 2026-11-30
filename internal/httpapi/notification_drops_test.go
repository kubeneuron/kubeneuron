// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
)

// /api/v1/notification-drops gives an authenticated operator what the
// leader's channels lost since it started, each cause apart, with times in
// UTC; a standby, and a controller that does not count, answer 503.
func TestNotificationDropsReportsWhatTheChannelsLost(t *testing.T) {
	cet := time.FixedZone("CET", 3600)
	since := time.Date(2026, 11, 29, 9, 0, 0, 0, cet)
	nothing := notify.DropSummary{Since: since}
	lost := notify.DropSummary{
		Since:      since,
		QueueFull:  notify.DropCount{Count: 3, ApprovalRequests: 1, Last: time.Date(2026, 11, 29, 10, 15, 0, 0, cet), LastChannel: "slack"},
		DeadLetter: notify.DropCount{Count: 1, Last: time.Date(2026, 11, 29, 10, 20, 0, 0, cet), LastChannel: "webhook"},
	}
	for name, tc := range map[string]struct {
		summary *notify.DropSummary
		standby bool
		token   string
		code    int
		body    string
	}{
		"nothing lost": {&nothing, false, "secret", http.StatusOK,
			`{"since":"2026-11-29T08:00:00Z","queue_full":{"count":0,"approval_requests":0},"dead_letter":{"count":0,"approval_requests":0}}` + "\n"},
		"lost on two channels": {&lost, false, "secret", http.StatusOK,
			`{"since":"2026-11-29T08:00:00Z","queue_full":{"count":3,"approval_requests":1,"last_at":"2026-11-29T09:15:00Z","last_channel":"slack"},"dead_letter":{"count":1,"approval_requests":0,"last_at":"2026-11-29T09:20:00Z","last_channel":"webhook"}}` + "\n"},
		"standby":         {&lost, true, "secret", http.StatusServiceUnavailable, ""},
		"unauthenticated": {&lost, false, "", http.StatusUnauthorized, ""},
		"not counted":     {nil, false, "secret", http.StatusServiceUnavailable, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(&registrationBackend{})
			s.EnableOperatorAPI(&fakeOperator{}, "secret")
			s.SetReadyCheck(func() bool { return !tc.standby })
			if tc.summary != nil {
				s.SetNotificationDrops(func() notify.DropSummary { return *tc.summary })
			}
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, operatorRequest(http.MethodGet, NotificationDropsPath, tc.token, ""))
			if rec.Code != tc.code || tc.body != "" && rec.Body.String() != tc.body {
				t.Fatalf("GET = %d %s, want %d %s", rec.Code, rec.Body.String(), tc.code, tc.body)
			}
			if tc.standby && rec.Header().Get(UnavailableHeader) != UnavailableStandby {
				t.Fatalf("standby answered without %s: %s", UnavailableHeader, UnavailableStandby)
			}
		})
	}
}

// The answer holds counts, times and channel names only: no webhook URL or
// routing key, no text of a notification, no cause of a failed delivery.
// Every JSON field of the body, at any depth, is one of these.
func TestNotificationDropsHoldNoMoreThanCountsTimesAndChannels(t *testing.T) {
	allowed := map[string]bool{
		"since": true, "queue_full": true, "dead_letter": true,
		"count": true, "approval_requests": true, "last_at": true, "last_channel": true,
	}
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if !allowed[name] {
				t.Errorf("%s.%s is in the answer as %q: only counts, times and channel names belong there", typ.Name(), field.Name, name)
			}
			if inner := field.Type; inner.Kind() == reflect.Struct && inner != reflect.TypeOf(time.Time{}) {
				walk(inner)
			}
		}
	}
	walk(reflect.TypeOf(NotificationDropsInfo{}))
}
