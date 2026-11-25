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
// as configured and as the next retention pass applies it, and the history
// that raises a shorter one. Durations are in seconds; 0 keeps records until
// the store is deleted.
type StoreRetentionInfo struct {
	Incidents    RetentionWindowInfo `json:"incidents"`
	Events       RetentionWindowInfo `json:"events"`
	FloorSeconds int64               `json:"floor_seconds"`
	FloorReason  string              `json:"floor_reason"`
}

// RetentionWindowInfo is one retention window, in seconds.
type RetentionWindowInfo struct {
	ConfiguredSeconds int64 `json:"configured_seconds"`
	AppliedSeconds    int64 `json:"applied_seconds"`
}

// StoreRetentionReporter is the optional extension that reports the
// retention the next pass applies.
type StoreRetentionReporter interface {
	StoreRetention(context.Context) store.Retention
}

func (s *Server) handleStoreRetention(w http.ResponseWriter, r *http.Request) {
	reporter, ok := s.operator.(StoreRetentionReporter)
	if !ok {
		http.Error(w, "store retention unavailable", http.StatusServiceUnavailable)
		return
	}
	retention := reporter.StoreRetention(r.Context())
	inSeconds := func(d time.Duration) int64 { return int64(d / time.Second) }
	writeJSON(w, StoreRetentionInfo{
		Incidents:    RetentionWindowInfo{ConfiguredSeconds: inSeconds(retention.ConfiguredIncidents), AppliedSeconds: inSeconds(retention.Incidents)},
		Events:       RetentionWindowInfo{ConfiguredSeconds: inSeconds(retention.ConfiguredEvents), AppliedSeconds: inSeconds(retention.Events)},
		FloorSeconds: inSeconds(retention.Floor),
		FloorReason:  retention.FloorReason,
	})
}
