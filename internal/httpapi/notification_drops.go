// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
)

// NotificationDropsPath reports the notifications the controller lost since
// it started.
const NotificationDropsPath = "/api/v1/notification-drops"

// NotificationDropsInfo is the body of GET /api/v1/notification-drops: the
// notifications the controller lost since it started (Since), dropped because
// a channel's queue had no room for it or dead-lettered after the last delivery attempt
// failed. It holds counts, times and channel names, nothing a notification
// said and nothing about where a channel sends to.
type NotificationDropsInfo struct {
	Since      time.Time            `json:"since"`
	QueueFull  NotificationDropInfo `json:"queue_full"`
	DeadLetter NotificationDropInfo `json:"dead_letter"`
}

// NotificationDropInfo is one cause: how many notifications, how many of them
// approval requests, and when and on which channel the last one was lost.
type NotificationDropInfo struct {
	Count            int        `json:"count"`
	ApprovalRequests int        `json:"approval_requests"`
	LastAt           *time.Time `json:"last_at,omitempty"`
	LastChannel      string     `json:"last_channel,omitempty"`
}

// SetNotificationDrops makes GET /api/v1/notification-drops report the
// summary it returns, such as notify.Drops.Summary. Without it the endpoint
// answers 503.
func (s *Server) SetNotificationDrops(summary func() notify.DropSummary) {
	s.notificationDrops = summary
}

func (s *Server) handleNotificationDrops(w http.ResponseWriter, _ *http.Request) {
	if s.notificationDrops == nil {
		writeAPIError(w, "notification drops unavailable", http.StatusServiceUnavailable)
		return
	}
	summary := s.notificationDrops()
	cause := func(c notify.DropCount) NotificationDropInfo {
		info := NotificationDropInfo{Count: c.Count, ApprovalRequests: c.ApprovalRequests, LastChannel: c.LastChannel}
		if !c.Last.IsZero() {
			at := c.Last.UTC()
			info.LastAt = &at
		}
		return info
	}
	writeJSON(w, NotificationDropsInfo{Since: summary.Since.UTC(), QueueFull: cause(summary.QueueFull), DeadLetter: cause(summary.DeadLetter)})
}
