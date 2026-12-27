// SPDX-License-Identifier: Apache-2.0

package sqlcore

import "github.com/kubeneuron/kubeneuron/internal/store"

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
