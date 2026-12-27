// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Fail the selected read at the guard, leaving later reads (including the one
// that records the hold) alone.
type preflightReadStore struct {
	failoverStore
	store.AcceleratorReportStore
	fail      string
	afterList bool
	failures  int
}

func (s *preflightReadStore) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	if f.UnsettledRemoveFirst && (s.fail == "pending" || s.fail == "trail") {
		s.afterList = true
	}
	if (f.UnsettledRemoveFirst && s.fail == "unsettled") ||
		(s.afterList && f.SuccessorNotice && s.fail == "pending") {
		s.afterList = false
		s.failures++
		return nil, errors.New("list failed")
	}
	return s.failoverStore.ListIncidents(ctx, f)
}

func (s *preflightReadStore) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	if s.afterList && s.fail == "trail" {
		s.afterList = false
		s.failures++
		return nil, errors.New("trail failed")
	}
	return s.failoverStore.AuditMatches(ctx, id, f)
}

func (s *preflightReadStore) ListAcceleratorReports(ctx context.Context, node string) ([]*types.AgentAcceleratorReport, error) {
	if (s.fail == "reports" || s.fail == "snapshot") && node == "n1" && s.failures == 0 {
		s.failures++
		if s.fail == "snapshot" {
			// An empty list succeeds. A list error is not a missing node.
			return nil, store.ErrNotFound
		}
		return nil, errors.New("reports failed")
	}
	return s.AcceleratorReportStore.ListAcceleratorReports(ctx, node)
}

func (s *preflightReadStore) GetAcceleratorReport(ctx context.Context, node string, vendor types.AcceleratorVendor) (*types.AgentAcceleratorReport, error) {
	if s.fail == "holders" && node == "n1" && s.failures == 0 {
		s.failures++
		return nil, errors.New("holders failed")
	}
	return s.AcceleratorReportStore.GetAcceleratorReport(ctx, node, vendor)
}

func TestUnreadablePreflight(t *testing.T) {
	for _, read := range []string{"unsettled", "trail", "pending", "reports", "snapshot", "holders"} {
		t.Run(read+"/sqlite", func(t *testing.T) {
			st, err := sqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			checkUnreadablePreflight(t, st, read)
		})
		t.Run(read+"/postgres", func(t *testing.T) {
			dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
			if dsn == "" {
				t.Skip("PostgreSQL test DSN not set")
			}
			st, err := postgres.Open(t.Context(), storetest.PostgresSchema(t, dsn))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			checkUnreadablePreflight(t, st, read)
		})
	}
}

func checkUnreadablePreflight(t *testing.T, base failoverStore, read string) {
	ctx := t.Context()
	st := &preflightReadStore{failoverStore: base, AcceleratorReportStore: base.(store.AcceleratorReportStore)}
	p := newSizedPlatform()
	c, _ := successorOnStore(t, st, recoverymode.Approval, p.successorPlatform, recoverymode.RemoveFirst, 0)
	c.platform = p
	var other *types.Incident
	if read == "trail" {
		other = leaveForOperator(t, c, st, "n3", "train")
	}
	var id string
	reason := "whether the node can be replaced by removing it first could not be read"
	if read == "reports" || read == "snapshot" || read == "holders" {
		book := &playbook.Playbook{Name: "reset-nv", Target: "gpu", Steps: []playbook.Step{
			{Name: "cordon", Action: "platform.cordon"},
			{Name: "reset", Action: "agent.gpu_reset"},
		}}
		engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.SetEngine(engine)
		now := time.Now()
		if err := st.UpsertNode(ctx, &types.Node{Name: "n1", UID: "uid-n1", AgentLastSeen: now}); err != nil {
			t.Fatal(err)
		}
		id = "reset"
		// A known vendor skips the separate list at the vendor check.
		var vendor types.AcceleratorVendor
		if read != "reports" {
			vendor = types.AcceleratorVendorNVIDIA
		}
		if err := st.CreateIncident(ctx, &types.Incident{
			ID: id, Vendor: vendor, Target: types.Target{Node: "n1", GPUUUID: "GPU-n1"},
			Class: types.ClassECCDBE, State: types.StateEvaluating, Playbook: book.Name,
			OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		reason = "the node inventory cannot be read"
	} else {
		id = openOn(t, c, "n1")
		if err := c.advance(ctx, mustIncident(t, st, id)); err != nil {
			t.Fatal(err)
		}
	}
	advance := func() {
		t.Helper()
		turnsDue(c)
		c.reconcile(ctx)
		waitStepDone(t, c, id)
	}
	st.fail = read
	for i := 1; i <= 2; i++ {
		st.failures = 0
		if id == "reset" && i > 1 {
			// The next read is made after the wait; until then the incident
			// stays held by the failure.
			advance()
			if st.failures != 0 || p.cordonedNode("n1") {
				t.Fatalf("read again before the wait: %d failures, cordoned %t", st.failures, p.cordonedNode("n1"))
			}
			afterRetryWait(c)
		}
		advance()
		if p.cordonedNode("n1") {
			t.Fatalf("cordoned on pass %d after failed %s read", i, read)
		}
		if st.failures != 1 {
			t.Fatalf("pass %d: %d failures for %s", i, st.failures, read)
		}
	}
	st.fail = ""
	inc := mustIncident(t, st, id)
	if inc.State != types.StateEvaluating || inc.StepIndex != 0 {
		t.Fatalf("after failed %s read: cordoned=%t state=%s step=%d", read, p.cordonedNode("n1"), inc.State, inc.StepIndex)
	}
	trail, err := st.AuditTrail(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	holds := 0
	for _, e := range trail {
		if e.ToState == types.StateExecuting {
			t.Fatal("step started despite the failed read")
		}
		if strings.Contains(e.Result, "list failed") || strings.Contains(e.Result, "trail failed") || strings.Contains(e.Result, read+" failed") || strings.Contains(e.Result, store.ErrNotFound.Error()) {
			t.Fatal("raw store error in the audit")
		}
		if e.Action == "recovery-held" {
			holds++
		}
	}
	if holds != 1 {
		t.Fatalf("got %d hold rows for two failed checks", holds)
	}
	if h := types.CurrentHold(trail); h == nil || !strings.Contains(h.Result, reason) {
		t.Fatalf("current hold = %+v, want %q", h, reason)
	}
	if other != nil {
		advance()
		if p.cordonedNode("n1") {
			t.Fatal("ignored the confirmed hold")
		}
		if _, _, err := c.ResolveSettledCloudOperation(ctx, other.ID, "operator", "set the pool back", 0, "settle"); err != nil {
			t.Fatal(err)
		}
	}
	afterRetryWait(c)
	advance()
	if !p.cordonedNode("n1") {
		t.Fatalf("no cordon on retry, state %s", mustIncident(t, st, id).State)
	}
	trail, err = st.AuditTrail(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if types.CurrentHold(trail) != nil {
		t.Fatal("hold still shown after cordon")
	}
}
