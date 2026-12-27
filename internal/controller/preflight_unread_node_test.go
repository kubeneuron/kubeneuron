// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// unreadNodePlatform is the resetless fixture's platform with an exact label
// lookup, whose node reads can be made to fail or to omit the node.
type unreadNodePlatform struct {
	*resetlessPlatform
	listErr, labelsErr error
	omitted, deleted   bool
	labels             map[string]string
	lists, lookups     atomic.Int32
	// failFrom is the first ListNodes call that fails; zero fails none.
	failFrom int32
}

func (p *unreadNodePlatform) ListNodes(ctx context.Context) ([]types.Node, error) {
	n := p.lists.Add(1)
	if p.listErr != nil {
		return nil, p.listErr
	}
	if p.failFrom != 0 && n >= p.failFrom {
		return nil, errors.New("read failed")
	}
	if p.omitted {
		return nil, nil
	}
	return p.resetlessPlatform.ListNodes(ctx)
}

func (p *unreadNodePlatform) NodeLabels(context.Context, string) (map[string]string, bool, error) {
	// The decision snapshot asks first, and the holders' check after it.
	if n := p.lookups.Add(1); p.labelsErr != nil && n%2 == 0 {
		return nil, false, p.labelsErr
	}
	return p.labels, !p.deleted, nil
}

// unreadNodes rebuilds the fixture's controller on such a platform.
func (f *resetlessFixture) unreadNodes(t *testing.T, books map[string]*playbook.Playbook, profile config.AcceleratorRuntimeProfile) *unreadNodePlatform {
	t.Helper()
	engine, err := playbook.NewEngine(books, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &unreadNodePlatform{resetlessPlatform: f.platform, labels: map[string]string{
		"accelerator": "nvidia-h100", acceleratorDeployLabelPrefix + "dcgm": acceleratorDeployLabelEnabled,
	}}
	f.c = New(f.st, f.st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, p, nil, f.notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.profiles(t, profile)
	return p
}

// heldReport stores a fresh report that offers the reset and names a process
// of the GPU Operator's DCGM on the GPU.
func (f *resetlessFixture) heldReport(t *testing.T) {
	t.Helper()
	f.holders(t, holder("nv-hostengine", 41, "/dev/nvidia0"))
}

// holders stores a fresh report that offers the reset and names the processes
// on the GPU.
func (f *resetlessFixture) holders(t *testing.T, holders ...types.AgentDeviceHolder) {
	t.Helper()
	report := readyNVIDIAResetReport(time.Now().UTC(), f.profile.ProfileDigest)
	report.DeviceHolders = append([]types.AgentDeviceHolder{}, holders...)
	if err := f.st.UpsertAcceleratorReport(t.Context(), &report); err != nil {
		t.Fatal(err)
	}
}

// A failed read of the node before a reset playbook's first step holds the
// incident: it is neither a node that can be reset nor a holder nobody
// manages. The read is made again after the wait, and what it then shows
// decides.
func TestUnreadNodeHoldsTheResetPreflight(t *testing.T) {
	unread := errors.New("read failed")
	for _, tc := range []struct {
		name    string
		profile config.AcceleratorRuntimeProfile
		report  func(*testing.T, *resetlessFixture)
		fail    func(*unreadNodePlatform, error)
		reads   func(*unreadNodePlatform) int32
		perPass int32
		hold    string
		after   func(*types.Incident) bool
	}{
		{"the report that the GPU cannot be reset", testNVIDIAResetProfile(),
			func(t *testing.T, f *resetlessFixture) {
				f.report(t, time.Now(), func(*types.AgentAcceleratorReport) {})
			},
			func(p *unreadNodePlatform, err error) { p.listErr = err },
			func(p *unreadNodePlatform) int32 { return p.lists.Load() }, 1,
			"cordon held: the node inventory cannot be read (",
			func(inc *types.Incident) bool { return inc.Playbook == "reboot" && inc.Attempt == 1 }},
		{"the profile that does not allow the reset", observeOnlyProfile(),
			func(*testing.T, *resetlessFixture) {},
			func(p *unreadNodePlatform, err error) { p.listErr = err },
			func(p *unreadNodePlatform) int32 { return p.lists.Load() }, 1,
			"cordon held: the node inventory cannot be read (",
			func(inc *types.Incident) bool {
				return inc.State == types.StateNeedsHuman && inc.Playbook == "drain-and-reset"
			}},
		{"the labels that tell who manages a holder", testNVIDIAResetProfile(),
			func(t *testing.T, f *resetlessFixture) { f.heldReport(t) },
			func(p *unreadNodePlatform, err error) { p.labelsErr = err },
			func(p *unreadNodePlatform) int32 { return p.lookups.Load() }, 2,
			"cordon held: the node's labels cannot be read (",
			func(inc *types.Incident) bool { return inc.Playbook == "drain-and-reset" && inc.StepIndex == 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			books := map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()}
			f := newResetlessFixture(t, books)
			p := f.unreadNodes(t, books, tc.profile)
			tc.report(t, f)
			tc.fail(p, unread)
			f.open(t, "inc-u", "drain-and-reset", false)
			_, passAt := passesAt(t, f.c)

			deferred := func() float64 {
				return testutil.ToFloat64(metrics.DestructiveStepsDeferred.WithLabelValues(metrics.DeferRecoveryUnavailable))
			}
			held := func(at time.Duration, reads int32) {
				t.Helper()
				before, deferrals := tc.reads(p), deferred()
				passAt(at)
				if n := deferred() - deferrals; n != 1 {
					t.Fatalf("pass at %s: counted %v times as deferred, want once in every pass", at, n)
				}
				if n := tc.reads(p) - before; n != reads {
					t.Fatalf("pass at %s: %d reads, want %d", at, n, reads)
				}
				inc, entries := mustIncident(t, f.st, "inc-u"), trail(t, f.st, "inc-u")
				if inc.State != types.StateEvaluating || inc.Playbook != "drain-and-reset" || inc.StepIndex != 0 || inc.Attempt != 0 || p.count("cordon ") != 0 {
					t.Fatalf("pass at %s: %s on %s at step %d, attempt %d, %d cordons; want held before the first step",
						at, inc.State, inc.Playbook, inc.StepIndex, inc.Attempt, p.count("cordon "))
				}
				if h := types.CurrentHold(entries); h == nil || !strings.HasPrefix(h.Result, tc.hold) || strings.Contains(h.Result, unread.Error()) {
					t.Fatalf("pass at %s: hold %+v, want %q without the raw error", at, h, tc.hold)
				}
				holds := 0
				for _, e := range entries {
					if e.Action == "recovery-held" {
						holds++
					}
				}
				if holds != 1 {
					t.Fatalf("pass at %s: %d hold rows, want one", at, holds)
				}
				if got := f.messages(); len(got) != 0 {
					t.Fatalf("pass at %s: messages %q, want none", at, got)
				}
			}
			held(0, tc.perPass)
			held(10*time.Second, 0)
			held(checkTurnAge, tc.perPass)
			tc.fail(p, nil)
			held(checkTurnAge+10*time.Second, 0)
			passAt(2 * checkTurnAge)
			if inc := mustIncident(t, f.st, "inc-u"); !tc.after(inc) {
				t.Fatalf("after the read: %s on %s at step %d, attempt %d%s", inc.State, inc.Playbook, inc.StepIndex, inc.Attempt, dump(trail(t, f.st, "inc-u")))
			}
		})
	}
}

// The accelerator list omits a live node while its device plugin restarts. The
// labels of the node itself still tell that the GPU Operator manages the
// holder, so the reset is not refused for it.
func TestHolderOfAnOmittedNodeIsJudgedByItsLabels(t *testing.T) {
	books := map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")}
	f := newResetlessFixture(t, books)
	p := f.unreadNodes(t, books, testNVIDIAResetProfile())
	p.omitted = true
	f.heldReport(t)
	inc := f.open(t, "inc-o", "drain-and-reset", false)
	if err := f.c.refuseInfeasibleReset(t.Context(), inc, books["drain-and-reset"]); err != nil {
		t.Fatalf("refused: %v", err)
	}
	p.labels = map[string]string{"accelerator": "nvidia-h100"}
	if err := f.c.refuseInfeasibleReset(t.Context(), inc, books["drain-and-reset"]); err == nil {
		t.Fatal("a holder that nobody manages was accepted")
	}
	// Without the Node nothing tells who manages the holder, and no read
	// failed: the reset is neither refused nor held here.
	p.deleted = true
	if err := f.c.refuseInfeasibleReset(t.Context(), inc, books["drain-and-reset"]); err != nil {
		t.Fatalf("a deleted node: %v", err)
	}
	// The same on a platform whose node list is its only lookup, when the
	// stored node has no labels either.
	if err := f.st.UpdateNodeLabels(t.Context(), "node-a", "node-uid-a", nil); err != nil {
		t.Fatal(err)
	}
	f.c.platform = struct{ platform.Platform }{p}
	if err := f.c.refuseInfeasibleReset(t.Context(), inc, books["drain-and-reset"]); err != nil {
		t.Fatalf("a node that is not listed: %v", err)
	}
}

// A holder that nothing can release, or that the configuration forbids to stop,
// is refused whatever the node's labels say, so also when they cannot be read.
// The refusal then names no holder that only the labels tell about.
func TestHolderThatNoLabelReleasesIsRefusedWithoutTheLabels(t *testing.T) {
	dcgm, python := holder("nv-hostengine", 41, "/dev/nvidia0"), holder("python3", 42, "/dev/nvidia0")
	forbidden := []string{" nv-hostengine "}
	for _, node := range []struct {
		name string
		set  func(*testing.T, *resetlessFixture, *unreadNodePlatform)
		both bool // the labels are read and tell that nobody manages the holder
	}{
		{"labels that were read", func(_ *testing.T, _ *resetlessFixture, p *unreadNodePlatform) { p.labels = nil }, true},
		{"labels that cannot be read", func(_ *testing.T, _ *resetlessFixture, p *unreadNodePlatform) {
			p.labelsErr = errors.New("read failed")
		}, false},
		{"a node that does not exist", func(_ *testing.T, _ *resetlessFixture, p *unreadNodePlatform) { p.deleted = true }, false},
		{"a node that is not listed", func(t *testing.T, f *resetlessFixture, p *unreadNodePlatform) {
			if err := f.st.UpdateNodeLabels(t.Context(), "node-a", "node-uid-a", nil); err != nil {
				t.Fatal(err)
			}
			p.omitted = true
			f.c.platform = struct{ platform.Platform }{p}
		}, false},
	} {
		for _, tc := range []struct {
			name      string
			forbidden []string
			holders   []types.AgentDeviceHolder
			named     []string
			lookups   int32
		}{
			{"nothing can release it", nil, []types.AgentDeviceHolder{python}, []string{"python3"}, 1},
			{"forbidden", forbidden, []types.AgentDeviceHolder{dcgm}, []string{"nv-hostengine", "forbidResetWhenPresent, so"}, 1},
			{"forbidden beside one nothing can release", forbidden, []types.AgentDeviceHolder{dcgm, python}, []string{"nv-hostengine", "python3"}, 1},
			{"beside one that may be managed", nil, []types.AgentDeviceHolder{dcgm, python}, []string{"python3"}, 2},
		} {
			t.Run(node.name+"/"+tc.name, func(t *testing.T) {
				books := map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")}
				f := newResetlessFixture(t, books)
				p := f.unreadNodes(t, books, testNVIDIAResetProfile())
				f.c.SetQuiesceForbiddenHolders(tc.forbidden)
				f.holders(t, tc.holders...)
				node.set(t, f, p)
				inc := f.open(t, "inc-h", "drain-and-reset", false)
				err := f.c.refuseInfeasibleReset(t.Context(), inc, books["drain-and-reset"])
				var unread unreadResetInventory
				if err == nil || errors.As(err, &unread) {
					t.Fatalf("%v, want a refusal", err)
				}
				for _, name := range tc.named {
					if !strings.Contains(err.Error(), name) {
						t.Fatalf("%v, want %q named", err, name)
					}
				}
				if tc.lookups == 2 && strings.Contains(err.Error(), "nv-hostengine") != node.both {
					t.Fatalf("%v; nv-hostengine named: want %v", err, node.both)
				}
				// The first lookup is the decision snapshot's. The platform that
				// only lists has none.
				want := tc.lookups
				if p.omitted {
					want = 0
				}
				if n := p.lookups.Load(); n != want {
					t.Fatalf("%d label reads, want %d", n, want)
				}
			})
		}
	}
}

// Without an exact lookup, a node that is not listed gives the holders' check
// no answer: the steps before the reset run, and the check before the reset
// holds it for as long as the node is not listed.
func TestResetOfANodeThatIsNotListedIsHeldBeforeTheReset(t *testing.T) {
	books := map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()}
	f := newResetlessFixture(t, books)
	p := f.unreadNodes(t, books, testNVIDIAResetProfile())
	f.heldReport(t)
	if err := f.st.UpdateNodeLabels(t.Context(), "node-a", "node-uid-a", nil); err != nil {
		t.Fatal(err)
	}
	p.omitted = true
	f.c.platform = struct{ platform.Platform }{p}
	f.open(t, "inc-l", "drain-and-reset", false)
	_, passAt := passesAt(t, f.c)
	passAt(0)
	passAt(10 * time.Second)
	passAt(20 * time.Second)
	if p.count("cordon ") != 1 || p.count("drain ") != 1 {
		t.Fatalf("%d cordons and %d drains, want one each", p.count("cordon "), p.count("drain "))
	}
	f.approvedResetHeld(t, "inc-l", func() { passAt(30 * time.Second) })
}

// approvedResetHeld approves the reset step and requires that pass holds it:
// the reset is not started and the incident does not leave the playbook.
func (f *resetlessFixture) approvedResetHeld(t *testing.T, id string, pass func()) {
	t.Helper()
	if inc := mustIncident(t, f.st, id); inc.State != types.StateAwaitingApproval || inc.StepIndex != 2 {
		t.Fatalf("%s at step %d, want the reset step awaiting approval", inc.State, inc.StepIndex)
	}
	if err := f.c.DecideApproval(t.Context(), id, "test-approver", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	pass()
	inc, entries := mustIncident(t, f.st, id), trail(t, f.st, id)
	if inc.Playbook != "drain-and-reset" || inc.StepIndex != 2 || inc.Attempt != 0 || inc.State.Terminal() || inc.State == types.StateNeedsHuman || stepStarted(entries, "reset") {
		t.Fatalf("%s on %s at step %d, attempt %d, reset started: %v; want the reset step held%s",
			inc.State, inc.Playbook, inc.StepIndex, inc.Attempt, stepStarted(entries, "reset"), dump(entries))
	}
	if h := types.CurrentHold(entries); h == nil || !strings.HasPrefix(h.Result, "reset held: ") {
		t.Fatalf("hold %+v, want the reset step's", h)
	}
}

// No holder, no read of its own: the labels only tell who manages one.
func TestResetPreflightReadsNoLabelsWithoutAHolder(t *testing.T) {
	books := map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")}
	f := newResetlessFixture(t, books)
	p := f.unreadNodes(t, books, testNVIDIAResetProfile())
	f.holders(t)
	inc := f.open(t, "inc-n", "drain-and-reset", false)
	if err := f.c.refuseInfeasibleReset(t.Context(), inc, books["drain-and-reset"]); err != nil || p.lookups.Load() != 1 {
		t.Fatalf("err %v after %d label reads, want no error and the snapshot's read alone", err, p.lookups.Load())
	}
}

// In a pass whose time for failed calls is used up, the preflight is left for a
// later one. Until then the incident neither starts nor moves on.
func TestResetPreflightNotMadeInAPassIsNoAnswer(t *testing.T) {
	books := map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()}
	f := newResetlessFixture(t, books)
	p := f.unreadNodes(t, books, testNVIDIAResetProfile())
	f.report(t, time.Now(), func(*types.AgentAcceleratorReport) {})
	inc := f.open(t, "inc-b", "drain-and-reset", false)
	clock, passAt := passesAt(t, f.c)
	f.c.turns.begin()
	ctx := withPassTurns(t.Context(), &f.c.turns)
	try, done := retryIn(ctx, retryKey{"other", retryResetPreflight})
	if !try {
		t.Fatal("the first call of the pass was refused")
	}
	clock.add(passRetryBudget)
	done(errors.New("read failed"))
	lists := p.lists.Load()
	if err := f.c.checkInfeasibleReset(ctx, inc, books["drain-and-reset"]); !errors.Is(err, errRetryLater) {
		t.Fatalf("err %v, want errRetryLater", err)
	}
	if err := f.c.advance(ctx, mustIncident(t, f.st, "inc-b")); !errors.Is(err, errRetryLater) {
		t.Fatalf("advance: %v, want errRetryLater", err)
	}
	waitStepDone(t, f.c, "inc-b")
	if got := mustIncident(t, f.st, "inc-b"); got.State != types.StateEvaluating || got.Playbook != "drain-and-reset" || got.StepIndex != 0 ||
		p.count("cordon ") != 0 || p.lists.Load() != lists {
		t.Fatalf("%s on %s at step %d, %d cordons, %d reads; want untouched and not read",
			got.State, got.Playbook, got.StepIndex, p.count("cordon "), p.lists.Load()-lists)
	}
	f.c.turns.end()
	passAt(checkTurnAge)
	if got := mustIncident(t, f.st, "inc-b"); got.Playbook != "reboot" {
		t.Fatalf("on %s in a later pass, want the next playbook", got.Playbook)
	}
}

// A read that failed holds the incident until it is made again, also in a pass
// that has no time left for it when its wait is over.
func TestResetPreflightIsHeldByItsLastFailureInAPassWithoutTime(t *testing.T) {
	books := map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()}
	f := newResetlessFixture(t, books)
	p := f.unreadNodes(t, books, testNVIDIAResetProfile())
	f.report(t, time.Now(), func(*types.AgentAcceleratorReport) {})
	p.listErr = errors.New("read failed")
	f.open(t, "inc-k", "drain-and-reset", false)
	clock, _ := passesAt(t, f.c)
	// Another call failed first, so it is the one that a pass always makes.
	pass := func(took time.Duration) error {
		t.Helper()
		f.c.turns.begin()
		defer f.c.turns.end()
		ctx := withPassTurns(t.Context(), &f.c.turns)
		try, done := retryIn(ctx, retryKey{"other", retryResetPreflight})
		if !try {
			t.Fatal("the other call was not made")
		}
		clock.add(took)
		done(errors.New("read failed"))
		clock.add(time.Millisecond)
		err := f.c.advance(ctx, mustIncident(t, f.st, "inc-k"))
		waitStepDone(t, f.c, "inc-k")
		f.c.turns.walkedAll()
		return err
	}
	if err := pass(0); err != nil || p.lists.Load() != 1 {
		t.Fatalf("first pass: %v after %d reads, want one read and a hold", err, p.lists.Load())
	}
	clock.add(checkTurnAge)
	deferred := metrics.DestructiveStepsDeferred.WithLabelValues(metrics.DeferRecoveryUnavailable)
	before := testutil.ToFloat64(deferred)
	if err := pass(passRetryBudget); err != nil || p.lists.Load() != 1 {
		t.Fatalf("pass without time: %v after %d reads in all, want a hold and no further read", err, p.lists.Load())
	}
	if n := testutil.ToFloat64(deferred) - before; n != 1 {
		t.Fatalf("counted %v times as deferred, want once", n)
	}
	inc := mustIncident(t, f.st, "inc-k")
	if h := types.CurrentHold(trail(t, f.st, "inc-k")); h == nil || !strings.HasPrefix(h.Result, "cordon held: the node inventory cannot be read (") ||
		inc.State != types.StateEvaluating || inc.Playbook != "drain-and-reset" || inc.StepIndex != 0 {
		t.Fatalf("%s on %s at step %d, hold %+v; want held before the first step", inc.State, inc.Playbook, inc.StepIndex, h)
	}
}

// onBothStores runs check on SQLite and, where a test database is set, on
// PostgreSQL.
func onBothStores(t *testing.T, check func(*testing.T, failoverStore)) {
	t.Run("sqlite", func(t *testing.T) {
		st, err := sqlite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		check(t, st)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("PostgreSQL test DSN not set")
		}
		st, err := postgres.Open(t.Context(), storetest.PostgresSchema(t, dsn))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		check(t, st)
	})
}

// unreadStore fails the reads a test selects.
type unreadStore struct {
	failoverStore
	store.AcceleratorReportStore
	node, parked bool
}

func (s *unreadStore) GetNode(ctx context.Context, name string) (*types.Node, error) {
	if s.node {
		return nil, errors.New("store read failed")
	}
	return s.failoverStore.GetNode(ctx, name)
}

func (s *unreadStore) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	if s.parked && len(f.States) == 1 && f.States[0] == types.StateNeedsHuman {
		return nil, errors.New("store read failed")
	}
	return s.failoverStore.ListIncidents(ctx, f)
}

// Without a platform the node comes from the store. A failed read of it is
// told apart from a node the store does not have.
func TestStoredNodeReadFailureIsNotAMissingNode(t *testing.T) {
	onBothStores(t, func(t *testing.T, base failoverStore) {
		ctx := t.Context()
		st := &unreadStore{failoverStore: base, AcceleratorReportStore: base.(store.AcceleratorReportStore)}
		book := resetPlaybook("")
		engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, nil)
		if err != nil {
			t.Fatal(err)
		}
		c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1}), nil, nil, nil,
			&recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{observeOnlyProfile()}); err != nil {
			t.Fatal(err)
		}
		if node, err := c.acceleratorNode(ctx, "node-a"); node != nil || err != nil {
			t.Fatalf("a node the store does not have: (%v, %v), want no node and no error", node, err)
		}
		if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-uid-a", AgentLastSeen: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateNodeLabels(ctx, "node-a", "node-uid-a", map[string]string{"accelerator": "nvidia-h100"}); err != nil {
			t.Fatal(err)
		}
		inc := &types.Incident{ID: "inc-s", Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}, Vendor: types.AcceleratorVendorNVIDIA}
		var unread unreadResetInventory
		var refused resetNotAllowedError
		st.node = true
		if node, err := c.acceleratorNode(ctx, "node-a"); node != nil || err == nil {
			t.Fatalf("failed read: (%v, %v), want the error", node, err)
		}
		if err := c.refuseInfeasibleReset(ctx, inc, book); !errors.As(err, &unread) {
			t.Fatalf("failed read of the node: %v, want an unread inventory", err)
		}
		st.node = false
		if err := c.refuseInfeasibleReset(ctx, inc, book); !errors.As(err, &refused) {
			t.Fatalf("after the read: %v, want the profile's refusal", err)
		}

		// A holder: the same for the labels that tell who manages it.
		if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{testNVIDIAResetProfile()}); err != nil {
			t.Fatal(err)
		}
		report := readyNVIDIAResetReport(time.Now().UTC(), testNVIDIAResetProfile().ProfileDigest)
		report.DeviceHolders = []types.AgentDeviceHolder{holder("nv-hostengine", 41, "/dev/nvidia0")}
		if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
			t.Fatal(err)
		}
		st.node = true
		if err := c.refuseInfeasibleReset(ctx, inc, book); !errors.As(err, &unread) {
			t.Fatalf("failed read of the labels: %v, want an unread inventory", err)
		}

		// Nor is it a node that the inventory does not have, where the store
		// is asked after a node list without the node.
		c.platform = struct{ platform.Platform }{&unreadNodePlatform{omitted: true}}
		if _, err := c.nodeLabelsForConfinement(ctx, "node-a"); err == nil || errors.Is(err, errNodeNotListed) {
			t.Fatalf("failed read of the stored labels: %v, want the error", err)
		}
		st.node = false
		if _, err := c.nodeLabelsForConfinement(ctx, "node-b"); !errors.Is(err, errNodeNotListed) {
			t.Fatalf("neither listed nor stored: %v, want errNodeNotListed", err)
		}
	})
}

// A node list that failed is no finding about the node's device topology. The
// approved reset is held, and goes neither on nor to the next playbook.
func TestTopologyOfAnUnreadNodeHoldsTheReset(t *testing.T) {
	books := map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")}
	f := newResetlessFixture(t, books)
	p := f.unreadNodes(t, books, testNVIDIAResetProfile())
	report := readyNVIDIAResetReport(time.Now().UTC(), f.profile.ProfileDigest)
	target := types.Target{Node: "node-a", GPUUUID: "GPU-a"}
	p.omitted = true
	if err := f.c.refuseUnqualifiedResetTopology(t.Context(), target, &report); !errors.Is(err, errTopologyRefused) {
		t.Fatalf("a node that is not listed: %v, want the topology refusal", err)
	}
	p.listErr = errors.New("read failed")
	if err := f.c.refuseUnqualifiedResetTopology(t.Context(), target, &report); !errors.Is(err, errUnreadInventory) || errors.Is(err, errTopologyRefused) {
		t.Fatalf("a failed list: %v, want an unread inventory", err)
	}

	books = map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("reboot"), "reboot": rebootPlaybook()}
	f = newResetlessFixture(t, books)
	p = f.unreadNodes(t, books, testNVIDIAResetProfile())
	f.holders(t)
	f.open(t, "inc-t", "drain-and-reset", false)
	_, passAt := passesAt(t, f.c)
	passAt(0)
	passAt(10 * time.Second)
	passAt(20 * time.Second)
	f.approvedResetHeld(t, "inc-t", func() {
		// The read before it, for the UID of the Node, goes through.
		before := p.lists.Load()
		p.failFrom = before + 2
		passAt(30 * time.Second)
		if n := p.lists.Load() - before; n < 2 {
			t.Fatalf("%d node lists, want the one of the topology too", n)
		}
	})
}
