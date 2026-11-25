// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
)

// StoreRetentionPath reports how long the workflow store keeps records.
const StoreRetentionPath = "/api/v1/store-retention"

// StoreRetentionInfo is the body of GET /api/v1/store-retention: each window
// as configured and as the next retention pass applies it, the history that
// raises a shorter one, and how the last pass stands. Durations are in
// seconds; 0 keeps records until the store is deleted.
type StoreRetentionInfo struct {
	Incidents    RetentionWindowInfo `json:"incidents"`
	Events       RetentionWindowInfo `json:"events"`
	FloorSeconds int64               `json:"floor_seconds"`
	FloorReason  string              `json:"floor_reason"`
	// LastPass is absent on a standby, which runs no pass, and when both
	// windows keep records until the store is deleted.
	LastPass *RetentionPassInfo `json:"last_pass,omitempty"`
}

// RetentionPassInfo is how the leader's last retention pass since it became
// the leader stands: State "none" before the first, "running" since At, or
// "finished", "interrupted" or "failed" at At, with the windows it applies in
// seconds.
type RetentionPassInfo struct {
	State            string     `json:"state"`
	At               *time.Time `json:"at,omitempty"`
	EventsSeconds    int64      `json:"events_seconds"`
	IncidentsSeconds int64      `json:"incidents_seconds"`
}

// RetentionWindowInfo is one retention window, in seconds.
type RetentionWindowInfo struct {
	ConfiguredSeconds int64 `json:"configured_seconds"`
	AppliedSeconds    int64 `json:"applied_seconds"`
}

// StoreRetentionReporter is the optional extension that reports the
// retention the next pass applies and how the last pass stands.
type StoreRetentionReporter interface {
	StoreRetention(context.Context) store.Retention
	LastRetentionPass() (store.RetentionPass, bool)
}

func (s *Server) handleStoreRetention(w http.ResponseWriter, r *http.Request) {
	reporter, ok := s.operator.(StoreRetentionReporter)
	if !ok {
		http.Error(w, "store retention unavailable", http.StatusServiceUnavailable)
		return
	}
	retention := reporter.StoreRetention(r.Context())
	inSeconds := func(d time.Duration) int64 { return int64(d / time.Second) }
	info := StoreRetentionInfo{
		Incidents:    RetentionWindowInfo{ConfiguredSeconds: inSeconds(retention.ConfiguredIncidents), AppliedSeconds: inSeconds(retention.Incidents)},
		Events:       RetentionWindowInfo{ConfiguredSeconds: inSeconds(retention.ConfiguredEvents), AppliedSeconds: inSeconds(retention.Events)},
		FloorSeconds: inSeconds(retention.Floor),
		FloorReason:  retention.FloorReason,
	}
	if s.isLeader() && (retention.Events > 0 || retention.Incidents > 0) {
		info.LastPass = &RetentionPassInfo{State: "none"}
		if pass, ok := reporter.LastRetentionPass(); ok {
			at := pass.At.UTC()
			info.LastPass = &RetentionPassInfo{State: string(pass.State), At: &at,
				EventsSeconds: inSeconds(pass.Events), IncidentsSeconds: inSeconds(pass.Incidents)}
		}
	}
	writeJSON(w, info)
}
