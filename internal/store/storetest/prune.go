// SPDX-License-Identifier: Apache-2.0

// Package storetest holds the checks every SQL store engine passes.
package storetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// PruneCase is what an engine's retention checks need from it.
type PruneCase struct {
	// Open returns an empty store.
	Open func(t *testing.T) *sqlcore.Core
	// RefuseAuditDelete makes the store fail a statement that deletes audit
	// of incident, until allow runs.
	RefuseAuditDelete func(t *testing.T, c *sqlcore.Core, incident string) (allow func())
}

// window is both retention windows of every check.
const window = 24 * time.Hour

// pruned is what a pass over the fixture deletes.
var pruned = sqlcore.PruneStats{
	Events: 10, Outbox: 7, Actions: 10, Incidents: 7, Audit: 14, Approvals: 5, ImpactPreviews: 5,
	OperationalResources: 3, OperationalIdempotency: 3, OperationalAudit: 6, OperationalAuditHeads: 4,
}

// small is a batch size that splits every kind of row the fixture deletes.
var small = sqlcore.PruneBatches{Rows: 2, Incidents: 2}

// Prune checks a retention pass over a store that holds rows of every kind
// the pass deletes or keeps. Batches of any size delete the same rows. The
// store serves a reader and a writer between two batches. A pass stopped
// after any batch, or failing inside one, leaves every incident and every
// audit chain whole, and the next pass deletes the rest.
func Prune(t *testing.T, pc PruneCase) {
	t.Run("batches of any size", func(t *testing.T) {
		for _, batches := range []sqlcore.PruneBatches{{}, {Rows: 1, Incidents: 1}, small, {Rows: 3, Incidents: 3}} {
			c := pc.Open(t)
			f := seed(t, c)
			c.PruneBatches = batches
			stats, err := c.Prune(context.Background(), window, window)
			if err != nil || stats != pruned {
				t.Fatalf("Prune in batches of %+v = %+v, %v; want %+v", batches, stats, err, pruned)
			}
			f.left(t)
			if again, err := c.Prune(context.Background(), window, window); err != nil || again != (sqlcore.PruneStats{}) {
				t.Fatalf("second Prune in batches of %+v = %+v, %v; want nothing deleted", batches, again, err)
			}
		}
	})

	t.Run("store serves between batches", func(t *testing.T) {
		c := pc.Open(t)
		f := seed(t, c)
		left := f.count(t, context.Background())
		batches := 0
		c.PruneBatches = small
		c.PruneBatches.Between = func(ctx context.Context) {
			batches++
			// A writer whose batch still held the store would hold up both.
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			now := f.count(t, ctx)
			if now >= left {
				t.Fatalf("after batch %d another connection counts %d rows, %d before it", batches, now, left)
			}
			left = now
			if err := c.SaveSafetyState(ctx, "storetest", []byte(`{}`)); err != nil {
				t.Fatalf("write after batch %d: %v", batches, err)
			}
		}
		if stats, err := c.Prune(context.Background(), window, window); err != nil || stats != pruned {
			t.Fatalf("Prune = %+v, %v; want %+v", stats, err, pruned)
		}
		if batches < 10 {
			t.Fatalf("Prune in batches of %+v ran %d batches", small, batches)
		}
	})

	t.Run("stopped after any batch", func(t *testing.T) {
		batches := 0
		c := pc.Open(t)
		seed(t, c)
		c.PruneBatches = small
		c.PruneBatches.Between = func(context.Context) { batches++ }
		if _, err := c.Prune(context.Background(), window, window); err != nil {
			t.Fatalf("Prune: %v", err)
		}
		for stop := 1; stop <= batches; stop++ {
			c := pc.Open(t)
			f := seed(t, c)
			ctx, cancel := context.WithCancel(context.Background())
			done := 0
			c.PruneBatches = small
			c.PruneBatches.Between = func(context.Context) {
				if done++; done == stop {
					cancel()
				}
			}
			first, err := c.Prune(ctx, window, window)
			cancel()
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("Prune stopped after batch %d: %v", stop, err)
			}
			f.whole(t, fmt.Sprintf("after batch %d", stop))
			c.PruneBatches = small
			second, err := c.Prune(context.Background(), window, window)
			if err != nil || sum(first, second) != pruned {
				t.Fatalf("Prune stopped after batch %d deleted %+v, the next pass %+v, %v; want %+v in all",
					stop, first, second, err, pruned)
			}
			f.left(t)
		}
	})

	t.Run("batch that fails", func(t *testing.T) {
		c := pc.Open(t)
		f := seed(t, c)
		allow := pc.RefuseAuditDelete(t, c, "inc-old-3")
		c.PruneBatches = small
		first, err := c.Prune(context.Background(), window, window)
		if err == nil {
			t.Fatal("Prune deleted the audit the store refused to delete")
		}
		f.whole(t, "after a failed batch")
		if !f.present(t)["incidents"]["inc-old-3"] {
			t.Fatal("the incident whose audit the store refused to delete is gone")
		}
		allow()
		second, err := c.Prune(context.Background(), window, window)
		if err != nil || sum(first, second) != pruned {
			t.Fatalf("Prune with a failed batch deleted %+v, the next pass %+v, %v; want %+v in all", first, second, err, pruned)
		}
		f.left(t)
	})
}

// sum adds up what passes deleted.
func sum(passes ...sqlcore.PruneStats) sqlcore.PruneStats {
	var total sqlcore.PruneStats
	out := reflect.ValueOf(&total).Elem()
	for _, pass := range passes {
		in := reflect.ValueOf(pass)
		for i := range in.NumField() {
			out.Field(i).SetInt(out.Field(i).Int() + in.Field(i).Int())
		}
	}
	return total
}

// tables names each row the fixture writes by a column that tells it apart
// from the others of its table.
var tables = []struct{ name, keys string }{
	{"events", `SELECT event_id FROM events`},
	{"event_outbox", `SELECT events.event_id FROM event_outbox JOIN events ON events.id=event_outbox.event_row_id`},
	{"actions", `SELECT id FROM actions`},
	{"incidents", `SELECT id FROM incidents`},
	{"audit_log", `SELECT actor FROM audit_log`},
	{"approvals", `SELECT actor FROM approvals`},
	{"impact_previews", `SELECT digest FROM impact_previews`},
	{"node_remediation_followers", `SELECT incident_id FROM node_remediation_followers`},
	{"operational_idempotency", `SELECT idempotency_key FROM operational_idempotency`},
	{"operational_resources", `SELECT id FROM operational_resources`},
	{"operational_audit", `SELECT hash FROM operational_audit`},
	{"operational_audit_heads", `SELECT resource_id FROM operational_audit_heads`},
}

type row struct{ table, key string }

// fixture is what seed wrote: whether each row goes, and the groups of rows
// that go together or not at all.
type fixture struct {
	c      *sqlcore.Core
	goes   map[row]bool
	groups [][]row
}

// lit quotes s as an SQL string literal; the fixture writes literal SQL, which
// every engine reads alike.
func lit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func (f *fixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	query = fmt.Sprintf(query, args...)
	if _, err := f.c.SQL.ExecContext(context.Background(), query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) add(table, key string, goes bool) row {
	r := row{table, key}
	f.goes[r] = goes
	return r
}

// seed writes rows of every kind a pass with both windows of a day deletes,
// and of every kind it keeps.
func seed(t *testing.T, c *sqlcore.Core) *fixture {
	t.Helper()
	f := &fixture{c: c, goes: map[row]bool{}}
	now := time.Now()
	fresh, old, older, oldest := now.Add(-time.Hour), now.Add(-36*time.Hour), now.Add(-48*time.Hour), now.Add(-72*time.Hour)
	at := func(t time.Time) string { return lit(sqlcore.TS(t)) }

	// Events, several at one timestamp, in an order that puts the ones the
	// outbox still pins between the ones that go.
	event := func(id string, when time.Time, goes bool) {
		f.add("events", id, goes)
		f.exec(t, `INSERT INTO events (event_id, node, xid, timestamp) VALUES (%s, 'node-a', 48, %s)`, lit(id), at(when))
	}
	outbox := func(event, state string, when time.Time, goes bool) {
		f.add("event_outbox", event, goes)
		f.exec(t, `INSERT INTO event_outbox (event_row_id, state, created_at, updated_at)
			SELECT id, %s, %s, %s FROM events WHERE event_id=%s`, lit(state), at(when), at(when), lit(event))
	}
	for i := 1; i <= 3; i++ {
		event(fmt.Sprintf("bare-%d", i), oldest, true)
	}
	for i, id := range []string{"sent-1", "pinned-1", "sent-2", "sent-3", "pinned-2", "sent-4", "pinned-3", "sent-5"} {
		if strings.HasPrefix(id, "sent") {
			event(id, older, true)
			outbox(id, "done", older, true)
		} else {
			event(id, older, false)
			outbox(id, []string{"pending", "leased", "pending"}[i%3], older, false)
		}
	}
	for _, id := range []string{"dead-1", "dead-2"} {
		event(id, old, true)
		outbox(id, "dead", old, true)
	}
	for _, id := range []string{"sent-lately-1", "sent-lately-2"} {
		event(id, old, false)
		outbox(id, "done", fresh, false)
	}
	event("fresh-1", fresh, false)
	event("fresh-2", fresh, false)

	action := func(id, state, incident string, when time.Time, goes bool) row {
		f.exec(t, `INSERT INTO actions (id, node, incident_id, type, state, created_at, updated_at)
			VALUES (%s, 'node-a', %s, 'gpu_reset', %s, %s, %s)`, lit(id), lit(incident), lit(state), at(when), at(when))
		return f.add("actions", id, goes)
	}
	action("done-1", "done", "", older, true)
	action("done-2", "done", "", older, true)
	action("dead-1", "dead", "", older, true)
	action("dead-2", "dead", "", old, true)
	action("cancelled-1", "cancelled", "", old, true)
	action("pending-old", "pending", "", older, false)
	action("done-lately", "done", "", fresh, false)

	key := func(id string, expires time.Time, goes bool) {
		f.add("operational_idempotency", id, goes)
		f.exec(t, `INSERT INTO operational_idempotency (kind, actor, idempotency_key, request_digest, resource_id, created_at, expires_at)
			VALUES (%s, 'alice', %s, 'digest', 'hc-1', %s, %s)`, lit(string(types.ResourceHealthCheckRun)), lit(id), at(expires.Add(-time.Hour)), at(expires))
	}
	key("expired-1", older, true)
	key("expired-2", older, true)
	key("expired-3", oldest, true)
	key("expired-lately", fresh, false)
	key("live", now.Add(time.Hour), false)

	// A summary with an expiry in the past goes once its state is terminal;
	// its audit chain goes in the audit pass of the same pass.
	resource := func(kind types.OperationalResourceKind, id, state, expires string, goes bool) {
		f.add("operational_resources", id, goes)
		f.exec(t, `INSERT INTO operational_resources (kind, id, state, payload, created_at, updated_at, expires_at)
			VALUES (%s, %s, %s, '{}', %s, %s, %s)`, lit(string(kind)), lit(id), lit(state), at(oldest), at(oldest), expires)
	}
	for i := 1; i <= 3; i++ {
		resource(types.ResourceHealthCheckRun, fmt.Sprintf("hc-gone-%d", i), "completed", at(older), true)
	}
	resource(types.ResourceRuntimeContractQualification, "rcq-observing", "Observing", at(older), false)
	resource(types.ResourceHealthCheckRun, "hc-live", "completed", at(now.Add(window)), false)
	resource(types.ResourceHealthCheckRun, "hc-kept", "completed", "NULL", false)

	chain := func(kind types.OperationalResourceKind, id string, goes bool, events ...time.Time) {
		group := []row{f.add("operational_audit_heads", id, goes)}
		f.exec(t, `INSERT INTO operational_audit_heads (kind, resource_id) VALUES (%s, %s)`, lit(string(kind)), lit(id))
		for i, when := range events {
			hash := fmt.Sprintf("%s/%d", id, i)
			group = append(group, f.add("operational_audit", hash, goes))
			f.exec(t, `INSERT INTO operational_audit (kind, resource_id, time, actor, action, hash)
				VALUES (%s, %s, %s, 'alice', 'created', %s)`, lit(string(kind)), lit(id), lit(when.UTC().Format(time.RFC3339Nano)), lit(hash))
		}
		f.groups = append(f.groups, group)
	}
	for i := 1; i <= 3; i++ {
		chain(types.ResourceHealthCheckRun, fmt.Sprintf("hc-gone-%d", i), true, oldest, older)
	}
	chain(types.ResourceRecoveryPolicy, "rp-tripped", false, oldest, older)
	chain(types.ResourceHealthCheckRun, "hc-live", false, oldest, older)
	chain(types.ResourceHealthCheckRun, "hc-lately", false, older, fresh)
	chain(types.ResourceHealthCheckRun, "hc-headless", true)

	// An incident with its audit and, if full, an approval, an impact preview
	// and an action stamped with it: all go together or none.
	incident := func(id, state string, when time.Time, goes, full bool, open string) {
		group := []row{f.add("incidents", id, goes)}
		f.exec(t, `INSERT INTO incidents (id, node, gpu_uuid, class, state, opened_at, updated_at, successor_open, remove_first_open, successor_notice_pending, successor_kept, remove_first_unsettled)
			VALUES (%s, 'node-a', %s, %s, %s, %s, %s, %s)`,
			lit(id), lit("GPU-"+id), lit(string(types.ClassECCDBE)), lit(state), at(when.Add(-time.Hour)), at(when), open)
		for i := 1; i <= 2; i++ {
			actor := fmt.Sprintf("%s/audit-%d", id, i)
			group = append(group, f.add("audit_log", actor, goes))
			f.exec(t, `INSERT INTO audit_log (incident_id, time, from_state, to_state, actor) VALUES (%s, %s, 'OPEN', %s, %s)`,
				lit(id), at(when), lit(state), lit(actor))
		}
		if full {
			group = append(group, f.add("approvals", id+"/approval", goes), f.add("impact_previews", id+"/preview", goes),
				action(id+"/action", "pending", id, when, goes))
			f.exec(t, `INSERT INTO approvals (incident_id, step_name, decision, actor, channel, at)
				VALUES (%s, 'gpu_reset', 'approved', %s, 'slack', %s)`, lit(id), lit(id+"/approval"), at(when))
			f.exec(t, `INSERT INTO impact_previews (incident_id, epoch, computed_at, version, digest)
				VALUES (%s, 1, %s, 'v1', %s)`, lit(id), at(when), lit(id+"/preview"))
		}
		f.groups = append(f.groups, group)
	}
	follows := func(follower, owner string, goes bool) {
		f.add("node_remediation_followers", follower, goes)
		f.exec(t, `INSERT INTO node_remediation_followers (incident_id, owner_id) VALUES (%s, %s)`, lit(follower), lit(owner))
	}
	const closed = "0, 0, 0, 0, 0"
	for i, state := range []string{"RESOLVED", "EXPIRED", "SUPERSEDED", "RESOLVED", "EXPIRED"} {
		incident(fmt.Sprintf("inc-old-%d", i+1), state, []time.Time{older, old}[i/3], true, true, closed)
	}
	incident("inc-successor-open", "RESOLVED", older, false, false, "1, 0, 0, 0, 0")
	incident("inc-remove-first-open", "EXPIRED", older, false, false, "0, 1, 0, 0, 0")
	incident("inc-successor-notice", "RESOLVED", older, false, false, "0, 0, 1, 0, 0")
	incident("inc-successor-kept", "SUPERSEDED", older, false, false, "0, 0, 0, 1, 0")
	incident("inc-remove-first-unsettled", "RESOLVED", older, false, false, "0, 0, 0, 0, 1")
	incident("inc-owner", "RESOLVED", older, false, false, closed)
	incident("inc-follower", "OPEN", fresh, false, false, closed)
	follows("inc-follower", "inc-owner", false)
	incident("inc-owner-ended", "RESOLVED", older, true, false, closed)
	incident("inc-follower-ended", "RESOLVED", older, true, false, closed)
	follows("inc-follower-ended", "inc-owner-ended", true)
	incident("inc-needs-human", "NEEDS_HUMAN", older, false, true, closed)
	incident("inc-open", "OPEN", fresh, false, false, closed)
	incident("inc-resolved-lately", "RESOLVED", fresh, false, false, closed)
	return f
}

// present reads which rows of the fixture's tables are there.
func (f *fixture) present(t *testing.T) map[string]map[string]bool {
	t.Helper()
	present := map[string]map[string]bool{}
	for _, table := range tables {
		present[table.name] = map[string]bool{}
		rows, err := f.c.SQL.QueryContext(context.Background(), table.keys)
		if err != nil {
			t.Fatalf("%s: %v", table.keys, err)
		}
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				t.Fatalf("%s: %v", table.keys, err)
			}
			present[table.name][key] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatalf("%s: %v", table.keys, err)
		}
	}
	return present
}

// count reads how many rows the fixture's tables hold.
func (f *fixture) count(t *testing.T, ctx context.Context) int {
	t.Helper()
	var counts []string
	for _, table := range tables {
		counts = append(counts, "(SELECT COUNT(*) FROM "+table.name+")")
	}
	var n int
	if err := f.c.SQL.QueryRowContext(ctx, "SELECT "+strings.Join(counts, " + ")).Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return n
}

// left fails unless the rows that stay are there and no others.
func (f *fixture) left(t *testing.T) {
	t.Helper()
	present := f.present(t)
	var missing, extra []string
	for r, goes := range f.goes {
		if !goes && !present[r.table][r.key] {
			missing = append(missing, r.table+" "+r.key)
		}
	}
	for table, keys := range present {
		for key := range keys {
			if goes, seeded := f.goes[row{table, key}]; !seeded || goes {
				extra = append(extra, table+" "+key)
			}
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing)+len(extra) > 0 {
		t.Fatalf("after the pass: missing %v, left over %v", missing, extra)
	}
}

// whole fails unless every group of rows is all there or all gone.
func (f *fixture) whole(t *testing.T, when string) {
	t.Helper()
	present := f.present(t)
	for _, group := range f.groups {
		var there []string
		for _, r := range group {
			if present[r.table][r.key] {
				there = append(there, r.table+" "+r.key)
			}
		}
		if len(there) > 0 && len(there) < len(group) {
			t.Fatalf("%s: of %s %s only %v are there", when, group[0].table, group[0].key, there)
		}
	}
}

// PruneIndexes is the index a statement of a retention pass reads by, of the
// statements PruneStatements names whose index this schema added for them.
var PruneIndexes = map[string]string{
	"outbox":          "idx_event_outbox_finished",
	"events":          "idx_events_timestamp",
	"actions":         "idx_actions_finished",
	"incident batch":  "idx_incidents_ended",
	"incident rows 0": "idx_approvals_incident",
	"incident rows 3": "idx_actions_incident",
	"incident rows 4": "idx_pending_notices_incident",
}
