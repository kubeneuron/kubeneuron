// SPDX-License-Identifier: Apache-2.0

package sqlcore

import (
	"slices"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// PostgreSQL indexes the first 128 characters of a text key. Always
// compare the full value as well, even for keys that are usually short.
func (q *Queries) keyEqual(expr, value string, args *[]any) string {
	*args = append(*args, value)
	if !q.Postgres {
		return expr + "=?"
	}
	*args = append(*args, value)
	return "substr(" + expr + ",1,128)=substr(?,1,128) AND " + expr + "=?"
}

func (q *Queries) planPool(f store.IncidentFilter, args *[]any) string {
	plan := "successor"
	if f.OpenRemoveFirst || f.UnsettledRemoveFirst {
		plan = "remove_first"
	}
	pool := "COALESCE(json_extract(" + plan + ", '$.pool'), '')"
	provider := "COALESCE(substr(json_extract(cloud_identity, '$.provider_id'), 1, max(0, instr(json_extract(cloud_identity, '$.provider_id'), '://') - 1)), '')"
	if q.Postgres {
		pool = "COALESCE(" + plan + "::json->>'pool', '')"
		provider = "COALESCE(left(cloud_identity::json->>'provider_id', greatest(0, strpos(cloud_identity::json->>'provider_id', '://') - 1)), '')"
	}
	return " AND " + q.keyEqual(pool, f.PlanPool.Name, args) + " AND " + q.keyEqual(provider, f.PlanPool.Provider, args)
}

// Read both indexes in one snapshot. IN keeps one row even when the
// pinned identity and the delete target name the same machine.
func (q *Queries) machineCandidates(node, uid string, args *[]any) string {
	pin, target := "json_extract(cloud_identity, '$.node_uid')", "json_extract(remove_first, '$.delete_target.node_uid')"
	if q.Postgres {
		pin, target = "cloud_identity::json->>'node_uid'", "remove_first::json->'delete_target'->>'node_uid'"
	}
	onNode := func(expr string) string {
		cond := ""
		if node != "" {
			cond = q.keyEqual("node", node, args) + " AND "
		}
		return cond + q.keyEqual(expr, uid, args)
	}
	return " AND id IN (SELECT id FROM incidents WHERE dry_run=0 AND cloud_identity<>'null' AND " + onNode(pin) +
		" UNION ALL SELECT id FROM incidents WHERE dry_run=0 AND remove_first<>'null' AND " + onNode(target) + ")"
}

const (
	endedStates = "('RESOLVED','EXPIRED','SUPERSEDED')"
	notEnded    = "state NOT IN " + endedStates
	endTime     = "COALESCE(NULLIF(resolved_at, ''), NULLIF(state_changed_at, ''), updated_at)"
)

func (q *Queries) keySince(expr, value string, args *[]any) string {
	*args = append(*args, value)
	if !q.Postgres {
		return expr + ">=?"
	}
	*args = append(*args, value)
	return "substr(" + expr + ",1,128)>=substr(?,1,128) AND " + expr + ">=?"
}

func (q *Queries) incidentScope(f store.IncidentFilter, args *[]any) string {
	var where string
	if f.Node != "" {
		where += " AND " + q.keyEqual("node", f.Node, args)
	}
	// Spell out the partial index predicate only for this precise set.
	// Other state lists, including any future states, keep their own bounds.
	if f.Class == types.ClassCloudInterruption && slices.Equal(f.States, []types.IncidentState{
		types.StateOpen, types.StateObserving, types.StateEvaluating, types.StateAwaitingApproval,
		types.StateExecuting, types.StateVerifying, types.StateNeedsHuman,
	}) {
		where += " AND class='cloud-interruption' AND state IN ('OPEN','OBSERVING','EVALUATING','AWAITING_APPROVAL','EXECUTING','VERIFYING','NEEDS_HUMAN')"
		if q.Postgres {
			where += " AND substr(class,1,128)='cloud-interruption'"
		}
		return where
	}
	if f.Class != "" {
		where += " AND " + q.keyEqual("class", string(f.Class), args)
	}
	if f.Nonterminal || (len(f.States) > 0 && !slices.ContainsFunc(f.States, types.IncidentState.Terminal)) {
		where += " AND " + notEnded
	}
	if len(f.States) > 0 {
		where += " AND state IN (?" + repeat(",?", len(f.States)-1) + ")"
		for _, st := range f.States {
			*args = append(*args, string(st))
		}
		if q.Postgres && f.Node != "" {
			where += " AND substr(state,1,128) IN (substr(?,1,128)" + repeat(",substr(?,1,128)", len(f.States)-1) + ")"
			for _, st := range f.States {
				*args = append(*args, string(st))
			}
		}
	}
	return where
}
