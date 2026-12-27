// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
)

// notificationDropLines says what the controller's notification channels lost
// since it started, each cause apart; "" when they lost nothing, and when the
// controller is from a release that does not count. Only when approval
// requests are among the losses does it point to the incidents that may wait
// for them.
func notificationDropLines(c *client) string {
	var info httpapi.NotificationDropsInfo
	if err := c.do("GET", httpapi.NotificationDropsPath, nil, &info); err != nil {
		var response *responseError
		if errors.As(err, &response) && response.code == http.StatusNotFound {
			return ""
		}
		return "lost notifications unknown: " + err.Error() + "\n"
	}
	if info.QueueFull.Count == 0 && info.DeadLetter.Count == 0 {
		return ""
	}
	lines := "notifications lost since the controller started (" + humanTime(info.Since) + "):\n"
	for _, cause := range []struct {
		label string
		lost  httpapi.NotificationDropInfo
	}{{"no room in queue", info.QueueFull}, {"delivery failed after retries", info.DeadLetter}} {
		if cause.lost.Count == 0 {
			continue
		}
		line := fmt.Sprintf("  %s: %d", cause.label, cause.lost.Count)
		switch n := cause.lost.ApprovalRequests; {
		case n == 1:
			line += ", 1 of them an approval request"
		case n > 1:
			line += fmt.Sprintf(", %d of them approval requests", n)
		}
		if cause.lost.LastAt != nil {
			line += "; last at " + humanTime(*cause.lost.LastAt)
			if cause.lost.LastChannel != "" {
				line += " on " + cause.lost.LastChannel
			}
		}
		lines += line + "\n"
	}
	if info.QueueFull.ApprovalRequests+info.DeadLetter.ApprovalRequests > 0 {
		return lines + "  An incident can wait for an approval nobody was asked for. Check the channels, then the incidents waiting for approval: kubeneuronctl incidents --state AWAITING_APPROVAL\n"
	}
	return lines + "  Check the notification channels\n"
}
