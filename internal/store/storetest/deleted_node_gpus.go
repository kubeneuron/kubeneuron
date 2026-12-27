// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func installSchema(t *testing.T, db *sql.DB, migrations fs.FS, last int, at string) func(string) {
	t.Helper()
	execute := func(stmt string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	execute("CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)")
	for version := 1; version <= last; version++ {
		files, err := fs.Glob(migrations, fmt.Sprintf("migrations/%04d_*.sql", version))
		if err != nil || len(files) != 1 {
			t.Fatalf("migration %d: %v, %v", version, files, err)
		}
		stmt, err := fs.ReadFile(migrations, files[0])
		if err != nil {
			t.Fatal(err)
		}
		execute(string(stmt))
		execute(fmt.Sprintf("INSERT INTO schema_version (version, applied_at) VALUES (%d, '%s')", version, at))
	}
	return execute
}

// SeedDeletedNodeRC2 applies only the migrations shipped through rc.2 and
// creates registrations with and without incident opening inventory.
func SeedDeletedNodeRC2(t *testing.T, db *sql.DB, migrations fs.FS, last int) time.Time {
	t.Helper()
	age := time.Now().UTC().Add(-31 * 24 * time.Hour)
	at := sqlcore.TS(age)
	execute := installSchema(t, db, migrations, last, at)
	execute(fmt.Sprintf(`INSERT INTO nodes(name,platform,node_uid,gpus,agent_last_seen,deleted_at) VALUES
			('worker','kubernetes','old','[{},{}]','%[1]s','%[1]s'),
			('live','kubernetes','current','[{}]','%[1]s',NULL)`, at))
	execute(fmt.Sprintf(`INSERT INTO incidents(id,node,class,state,opened_at,updated_at,state_changed_at,repair_node_uid,accelerators) VALUES
			('missing','worker','driver-hang','RESOLVED','%[1]s','%[1]s','%[1]s','old','[]'),
			('other','worker','driver-hang','RESOLVED','%[1]s','%[1]s','%[1]s','different','[]'),
			('recorded','worker','driver-hang','RESOLVED','%[1]s','%[1]s','%[1]s','old','[{"unit":"gpu","count":8}]'),
			('active','live','driver-hang','RESOLVED','%[1]s','%[1]s','%[1]s','current','[]')`, at))
	return age
}

// CheckDeletedNodeUpgrade checks the backfill, the preserved age of the
// registration and its eligibility without a second 30-day wait.
func CheckDeletedNodeUpgrade(t *testing.T, s *sqlcore.Core, age time.Time) {
	t.Helper()
	ctx := t.Context()
	n, err := s.GetNode(ctx, "worker")
	if err != nil || n.DeletedAt == nil || !n.DeletedAt.Equal(age) {
		t.Fatalf("marked node after migration = %+v, %v", n, err)
	}
	for _, id := range []string{"missing", "other", "recorded", "active"} {
		inc, err := s.GetIncident(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !inc.UpdatedAt.Equal(age) || (id == "missing") != (inc.DeletedNodeGPUs != nil) ||
			inc.DeletedNodeGPUs != nil && *inc.DeletedNodeGPUs != 2 {
			t.Fatalf("unexpected migration for %s: %+v", id, inc)
		}
		if id == "recorded" && (len(inc.Accelerators) != 1 || inc.Accelerators[0].Count != 8) {
			t.Fatal("opening inventory changed")
		}
	}
	rows, err := s.ListGoneNodes(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	if err != nil || len(rows) != 1 || rows[0].Name != "worker" {
		t.Fatalf("expected worker to be eligible on the first sweep, got %v, %v", rows, err)
	}
}

// SeedDeletedNodePins exercises the same incidents at upgrade, at the
// deletion mark and at final removal. Some belong to a different worker
// that used the same name. A registration without a UID matches no pin.
func SeedDeletedNodePins(t *testing.T, db *sql.DB, age time.Time) {
	t.Helper()
	at := sqlcore.TS(age)
	for _, tc := range deletedNodePins {
		var identity *cloud.NodeIdentity
		if tc.cloudUID != "" {
			identity = &cloud.NodeIdentity{Node: "worker", NodeUID: tc.cloudUID,
				ProviderID: "aws:///example/i-" + tc.cloudUID, InstanceID: "i-" + tc.cloudUID, BootID: "boot"}
		}
		raw, err := json.Marshal(identity)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `INSERT INTO incidents
            (id,node,class,state,opened_at,updated_at,state_changed_at,repair_node_uid,cloud_identity,accelerators)
            VALUES ($1,'worker','driver-hang','RESOLVED',$2,$2,$2,$3,$4,'[]')`,
			tc.id, at, tc.repairUID, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
}

var deletedNodePins = []struct {
	id, repairUID, cloudUID string
	wantCount               bool
}{
	{"unpinned", "", "", true},
	{"repair-only", "old", "", true},
	{"cloud-only", "", "old", true},
	{"both", "old", "old", true},
	{"other-cloud", "", "different", false},
	{"other-repair", "different", "old", false},
	{"conflicting-cloud", "old", "different", false},
}

// CheckDeletedNodePins checks whether the two GPUs of the registration
// were attributed only to incidents whose known UIDs agreed with it.
func CheckDeletedNodePins(t *testing.T, s *sqlcore.Core, uid string) {
	t.Helper()
	for _, tc := range deletedNodePins {
		inc, err := s.GetIncident(t.Context(), tc.id)
		if err != nil {
			t.Fatal(err)
		}
		want := tc.wantCount && (uid != "" || tc.id == "unpinned")
		if want != (inc.DeletedNodeGPUs != nil) || want && *inc.DeletedNodeGPUs != 2 {
			t.Errorf("registration %q, repair %q, cloud %q: expected count saved=%t, got %+v", uid, tc.repairUID, tc.cloudUID, want, inc)
		}
	}
}

func deletedNodeUIDs(t *testing.T, s *sqlcore.Core, uid string, afterMark bool) {
	ctx := t.Context()
	age := time.Now().UTC().Add(-31 * 24 * time.Hour)
	node := &types.Node{Name: "worker", UID: uid, GPUs: make([]types.GPUInfo, 2), AgentLastSeen: age}
	if err := s.UpsertAgentRegistration(ctx, node); err != nil {
		t.Fatal(err)
	}
	if !afterMark {
		SeedDeletedNodePins(t, s.SQL, age)
	}
	if err := s.MarkAgentNodeDeleted(ctx, node.Name, uid, age); err != nil {
		t.Fatal(err)
	}
	if afterMark {
		SeedDeletedNodePins(t, s.SQL, age.Add(time.Hour))
		if ok, err := s.DeleteGoneNode(ctx, node.Name, uid, age.Add(24*time.Hour)); err != nil || !ok {
			t.Fatalf("delete registration: %v, %v", ok, err)
		}
	}
	CheckDeletedNodePins(t, s, uid)
}
