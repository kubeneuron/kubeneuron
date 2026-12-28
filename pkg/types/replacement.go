// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
)

// Replacement names the node that replaced the incident's target, from the
// resolution that confirmed it, and how it was tied to the replacement; ""
// when the incident did not end in a verified replacement. kubeneuronctl
// incidents show prints it as the replaced line and the panel shows it in
// the incident drawer.
func Replacement(audit []*AuditEntry) string {
	for i := len(audit) - 1; i >= 0; i-- {
		e := audit[i]
		if e == nil || e.FromState == e.ToState || e.ToState == "" {
			continue
		}
		if e.Action != auditrows.ResolveAction || e.ToState != StateResolved || e.Params["infrastructure_evidence"] != "verified_replacement_node" {
			return ""
		}
		how := "named by the cloud operation"
		switch e.Params["replacement_correlation"] {
		case "resize-diff":
			how = "the only instance that joined the pool during the resize"
		case "pool":
			how = "the only node that joined its pool after the removal"
		}
		return fmt.Sprintf("node %s (uid %s), %s", e.Params["replacement_node"], e.Params["replacement_node_uid"], how)
	}
	return ""
}
