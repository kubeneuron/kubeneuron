// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"maps"
	"slices"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	operatorReason        = "operator"
	controllerReason      = "controller"
	legacyAutonomyReason  = "Earlier autonomy transition reason withheld."
	autonomyEffectFailed  = "autonomy effect failed"
	autonomyEffectBlocked = "autonomy effect was blocked"
)

func knownAutonomyReasonSource(source string) bool {
	return source == operatorReason || source == controllerReason
}

func autonomyEffectFailureSummary(state string) string {
	switch state {
	case "failed":
		return autonomyEffectFailed
	case "blocked":
		return autonomyEffectBlocked
	}
	return ""
}

// The hashes still identify the original stored rows. Change only a copy of the
// fields displayed by the audit explorer, never the chain or the backing maps.
func publicAutonomyAudit(events []*types.OperationalAuditEvent) []*types.OperationalAuditEvent {
	shown := slices.Clone(events)
	for i, event := range events {
		switch event.Kind {
		case types.ResourceAutonomyPlan:
			if event.Action != "paused" && event.Action != "rolledback" {
				continue
			}
			source := event.Params["reason_source"]
			if knownAutonomyReasonSource(source) || event.Params["reason"] == "" || (source == "" && event.Actor != "system" && event.Actor != "") {
				continue
			}
			row := *event
			row.Params = maps.Clone(event.Params)
			row.Params["reason"] = legacyAutonomyReason
			shown[i] = &row
		case types.ResourceAutonomyEffect:
			if event.Action == "block-effect" {
				row := *event
				row.Result = autonomyEffectBlocked
				shown[i] = &row
			}
		}
	}
	return shown
}
