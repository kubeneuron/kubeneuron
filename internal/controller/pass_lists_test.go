// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apitypes "k8s.io/apimachinery/pkg/types"

	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// listCounter counts the lists that the decisions of a pass read, and can
// refuse them.
type listCounter struct {
	*sqlite.Store
	incidents []store.IncidentFilter
	nodes     int
	nodesRead time.Time // when the last list of the nodes was read
	err       error
	// versionsErr refuses the versions of the incidents.
	versionsErr error
	versions    int
	// beforeList runs before each list of incidents.
	beforeList func()
}

func (s *listCounter) IncidentVersions(ctx context.Context, states []types.IncidentState) ([]store.IncidentVersion, error) {
	s.versions++
	if s.versionsErr != nil {
		return nil, s.versionsErr
	}
	return s.Store.IncidentVersions(ctx, states)
}

func (s *listCounter) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	s.incidents = append(s.incidents, f)
	if s.beforeList != nil {
		s.beforeList()
	}
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.ListIncidents(ctx, f)
}

func (s *listCounter) ListNodes(ctx context.Context) ([]*types.Node, error) {
	s.nodes++
	s.nodesRead = time.Now()
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.ListNodes(ctx)
}

// readyPlatform answers for the readiness of the nodes in one list and one by
// one, and counts both.
type readyPlatform struct {
	autoCloudPlatform
	mu sync.Mutex
	// notReady are the nodes that are not Ready, unlisted those the list lacks.
	notReady, unlisted map[string]bool
	listErr, getErr    error
	lists              int
	listed             time.Time // when the last list was read
	gets               []string
	// asked runs when a decision asks for the eligibility of its node, which
	// is before it reads anything about the others.
	asked func()
}

func (p *readyPlatform) NodesReady(context.Context) (map[string]bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lists++
	p.listed = time.Now()
	if p.listErr != nil {
		return nil, p.listErr
	}
	ready := map[string]bool{}
	for i := 1; i <= 9; i++ {
		if name := nodeName(i); !p.unlisted[name] {
			ready[name] = !p.notReady[name]
		}
	}
	return ready, nil
}

func (p *readyPlatform) NodeReady(_ context.Context, node string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gets = append(p.gets, node)
	return !p.notReady[node] && p.getErr == nil, p.getErr
}

func (p *readyPlatform) RecoveryEligibility(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	if p.asked != nil {
		p.asked()
	}
	return p.autoCloudPlatform.RecoveryEligibility(ctx, pin)
}

// drainFirstEngine is modeEngine with a ladder whose first step is the policy's to
// authorise.
func drainFirstEngine(t *testing.T, settings *recoverymode.Settings) *playbook.Engine {
	t.Helper()
	book := &playbook.Playbook{Name: "drain-first", Target: "node", Steps: []playbook.Step{
		{Name: "drain", Action: "platform.drain", Approval: "required"},
		{Name: "replace", Action: "platform.replace_node", Approval: "required"},
	}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"drain-first": book}, []playbook.Policy{{
		Name: autoPolicy, Class: types.ClassFellOffBus, Playbook: "drain-first", Mode: recoverymode.Automatic, Automatic: settings,
		ReplacementStrategy: recoverymode.RemoveFirst,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

// waitForOnePass opens an incident for each signal and brings all of them to
// where the next pass decides about their first step.
func waitForOnePass(t *testing.T, c *Controller, st failoverStore, signals ...types.Signal) []*types.Incident {
	t.Helper()
	ctx := context.Background()
	for _, sig := range signals {
		if err := c.ingest(ctx, sig); err != nil {
			t.Fatal(err)
		}
	}
	opened, err := st.ListIncidents(ctx, store.IncidentFilter{})
	if err != nil || len(opened) != len(signals) {
		t.Fatalf("%d incidents opened, %v, want %d", len(opened), err, len(signals))
	}
	pause := func(paused bool) {
		for _, sig := range signals {
			setNodePaused(t, st, sig.Target.Node, paused)
		}
	}
	pause(true)
	for _, inc := range opened {
		c.appendEvidenceRow(ctx, inc, map[string]string{"fault_location": `{"location":"this-node","rule":"test"}`})
	}
	for range 5 {
		c.reconcile(ctx)
	}
	pause(false)
	for _, inc := range opened {
		if got := mustIncident(t, st, inc.ID); got.State != types.StateEvaluating {
			t.Fatalf("incident on %s is in %s, want EVALUATING before the pass", got.Target.Node, got.State)
		}
		ageHoldRow(c, inc.ID, holdRowInterval)
	}
	return opened
}

func startedByPolicy(t *testing.T, c *Controller, incidents []*types.Incident) int {
	t.Helper()
	started := 0
	for _, inc := range incidents {
		authorised, err := c.authorisedBy(context.Background(), inc.ID, policyActor(autoPolicy), time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if authorised {
			started++
		}
	}
	return started
}

// The decisions of a pass share what they read, and each limit still holds as
// if each decision read for itself: a step that started earlier in the pass
// counts for the next decision.
func TestLimitsHoldInAPassThatReadsOnce(t *testing.T) {
	fault := func(node, gpu string) types.Signal { return signal(types.ClassFellOffBus, node, gpu) }
	faults := func(nodes int) (signals []types.Signal) {
		for i := 1; i <= nodes; i++ {
			signals = append(signals, fault(nodeName(i), "GPU-"+nodeName(i)))
		}
		return signals
	}
	for _, tc := range []struct {
		name     string
		set      func(s *recoverymode.Settings)
		signals  []types.Signal
		notReady map[string]bool
		started  int
		// held is in the reason of each incident whose step did not start. A
		// trip of the breaker is in the reason of the first one, and the others
		// find the breaker open.
		held  string
		trips bool
	}{
		{name: "no limit is reached", signals: faults(6), started: 6,
			set: func(s *recoverymode.Settings) { s.MaxConcurrentNodes = 6 }},
		{name: "concurrency of one", signals: faults(6), started: 1, held: "already recovering 1 node(s), its limit",
			set: func(s *recoverymode.Settings) { s.MaxConcurrentNodes = 1 }},
		{name: "concurrency of three", signals: faults(6), started: 3, held: "already recovering 3 node(s), its limit",
			set: func(s *recoverymode.Settings) { s.MaxConcurrentNodes = 3 }},
		// The odd nodes are in one pool and the even ones in another.
		{name: "two in each pool", signals: faults(6), started: 4, held: "already recovering 2 node(s) in this pool, its limit",
			set: func(s *recoverymode.Settings) {
				s.PoolLabel, s.MaxConcurrentNodes, s.MaxConcurrentNodesPerPool = "group", 6, 2
			}},
		{name: "half of the pool is unhealthy", signals: faults(4), started: 4,
			set: func(s *recoverymode.Settings) { s.MaxConcurrentNodes, s.MaxUnhealthyPercent = 8, 50 }},
		{name: "more than half of the pool has an incident", signals: faults(5), held: "5 of 8 nodes in the pool are unhealthy", trips: true,
			set: func(s *recoverymode.Settings) { s.MaxConcurrentNodes, s.MaxUnhealthyPercent = 8, 50 }},
		{name: "a node without an incident is not Ready", signals: faults(4), notReady: map[string]bool{"n8": true},
			held: "5 of 8 nodes in the pool are unhealthy", trips: true,
			set: func(s *recoverymode.Settings) { s.MaxConcurrentNodes, s.MaxUnhealthyPercent = 8, 50 }},
		{name: "cool-down of a node with two incidents", signals: []types.Signal{fault("n1", "GPU-a"), fault("n1", "GPU-b")},
			started: 1, held: "started a recovery of the node less than 1h0m0s ago",
			set: func(s *recoverymode.Settings) { s.MaxConcurrentNodes = 8 }},
	} {
		for _, shared := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/shared=%v", tc.name, shared), func(t *testing.T) {
				settings := autoSettings()
				settings.MaxUnhealthyPercent = 100
				tc.set(settings)
				c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 8)
				c.SetEngine(drainFirstEngine(t, settings))
				for i := 1; i <= 8; i++ {
					n, err := st.GetNode(context.Background(), nodeName(i))
					if err != nil {
						t.Fatal(err)
					}
					n.Labels = map[string]string{"pool": "train", "group": []string{"even", "odd"}[i%2]}
					if err := st.UpsertNode(context.Background(), n); err != nil {
						t.Fatal(err)
					}
				}
				p := &readyPlatform{notReady: tc.notReady}
				c.platform = p
				opened := waitForOnePass(t, c, st, tc.signals...)
				p.lists, p.gets = 0, nil
				if !shared {
					p.asked = c.facts.end
				}
				c.reconcile(context.Background())
				if got := startedByPolicy(t, c, opened); got != tc.started {
					t.Fatalf("%d steps started in the pass, want %d", got, tc.started)
				}
				tripped := 0
				for _, inc := range opened {
					if authorised, _ := c.authorisedBy(context.Background(), inc.ID, policyActor(autoPolicy), time.Time{}); authorised {
						continue
					}
					_, results := auditActors(t, st, inc.ID)
					reasons := strings.Join(results, "\n")
					switch {
					case strings.Contains(reasons, tc.held):
						tripped++
					case tc.trips && strings.Contains(reasons, "the circuit breaker tripped for this revision of the policy"):
					default:
						t.Fatalf("incident on %s: %q, want it held because %q", inc.Target.Node, results, tc.held)
					}
				}
				if tc.trips && tripped != 1 {
					t.Fatalf("%d incidents tripped the breaker, want one", tripped)
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				want := 1 + tc.started // ordinary list, then a live confirmation per start
				if tc.trips {
					want++
				}
				if shared && (p.lists != want || len(p.gets) != 0) {
					t.Fatalf("%d lists and %d single reads of the readiness, want %d lists", p.lists, len(p.gets), want)
				}
				if !shared && p.lists != 0 {
					t.Fatalf("%d lists of the readiness, want each decision to read for itself", p.lists)
				}
			})
		}
	}
}

// Whatever happens to the incidents during a pass, its decisions see the rows
// that a list of the open incidents gives at that moment, in that order.
func TestIncidentsOfAPassAreThoseOfTheStore(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 0)
	counter := &listCounter{Store: st}
	c.store = counter
	rng := rand.New(rand.NewPCG(1, 2))
	opened := time.Now().UTC().Truncate(time.Second)
	states := append(activeIncidentStates(), types.StateResolved, types.StateSuperseded, types.StateExpired)
	var ids []string
	c.facts.begin()
	defer c.facts.end()
	for i := range 400 {
		switch op := rng.IntN(10); {
		case op < 3 || len(ids) == 0:
			id := fmt.Sprintf("inc-%03d", rng.IntN(1000)*1000+i)
			if err := st.CreateIncident(ctx, &types.Incident{ID: id, Target: types.Target{Node: id}, Class: types.ClassFellOffBus, State: types.StateOpen,
				OpenedAt: opened.Add(time.Duration(rng.IntN(5)) * time.Second), StateChangedAt: opened, UpdatedAt: opened}); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		case op < 9:
			for range 1 + rng.IntN(3) {
				inc := mustIncident(t, st, ids[rng.IntN(len(ids))])
				inc.State, inc.StepIndex, inc.Attempt = states[rng.IntN(len(states))], rng.IntN(4), rng.IntN(3)
				if err := st.WithTx(ctx, func(tx store.Tx) error { return tx.UpdateIncident(ctx, inc) }); err != nil {
					t.Fatal(err)
				}
			}
		default:
			c.facts.begin()
		}
		want, err := c.openIncidents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.passIncidents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("after change %d: %d incidents, want %d", i, len(got), len(want))
		}
		for j := range got {
			if !reflect.DeepEqual(got[j], want[j]) {
				t.Fatalf("after change %d: incident %d = %+v, want %+v", i, j, *got[j], *want[j])
			}
		}
		counter.incidents = nil
		if _, err := c.passIncidents(ctx); err != nil || len(counter.incidents) != 0 {
			t.Fatalf("after change %d: %d lists, %v, want none for unchanged incidents", i, len(counter.incidents), err)
		}
	}
	c.facts.end()
	if _, err := c.passIncidents(ctx); err != nil || len(counter.incidents) != 1 {
		t.Fatalf("outside a pass: %d lists, %v, want one", len(counter.incidents), err)
	}
}

// A decision reads the changed incidents alone, up to a number of them. One
// that is closed between the two reads is not open, and a failed read is
// remembered until the next pass.
func TestAPassReadsOnlyTheChangedIncidents(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 0)
	counter := &listCounter{Store: st}
	c.store = counter
	now := time.Now().UTC()
	create := func(from, to int) {
		t.Helper()
		if err := st.WithTx(ctx, func(tx store.Tx) error {
			for i := from; i < to; i++ {
				id := fmt.Sprintf("inc-%04d", i)
				if err := tx.CreateIncident(ctx, &types.Incident{ID: id, Target: types.Target{Node: id}, Class: types.ClassFellOffBus,
					State: types.StateOpen, OpenedAt: now, StateChangedAt: now, UpdatedAt: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	reads := func(when string, open, byID int) {
		t.Helper()
		counter.incidents = nil
		got, err := c.passIncidents(ctx)
		if err != nil || len(got) != open {
			t.Fatalf("%s: %d incidents, %v, want %d", when, len(got), err, open)
		}
		if len(counter.incidents) != 1 || len(counter.incidents[0].IDs) != byID || !slices.Equal(counter.incidents[0].States, activeIncidentStates()) {
			t.Fatalf("%s: lists %+v, want one with %d IDs and the open states", when, counter.incidents, byID)
		}
	}
	c.facts.begin()
	defer c.facts.end()
	create(0, 256)
	reads("256 are new", 256, 256)
	create(256, 257)
	reads("one is new", 257, 1)
	create(257, 257+257)
	reads("257 are new", 257+257, 0)

	resolve := func(id string) {
		inc := mustIncident(t, st, id)
		inc.State = types.StateResolved
		if err := st.WithTx(ctx, func(tx store.Tx) error { return tx.UpdateIncident(ctx, inc) }); err != nil {
			t.Fatal(err)
		}
	}
	create(600, 602)
	counter.beforeList = func() { resolve("inc-0600") }
	reads("one of two new ones is closed between the reads", 257+257+1, 2)
	counter.beforeList = nil

	create(700, 701)
	counter.err = errors.New("connection refused")
	if got, err := c.passIncidents(ctx); err == nil {
		t.Fatalf("a failed list gave %d incidents", len(got))
	}
	counter.err, counter.versionsErr = nil, counter.err
	before := counter.versions
	if _, err := c.passIncidents(ctx); err == nil || counter.versions != before {
		t.Fatal("retried the failed list in the same pass")
	}
	c.facts.begin()
	if got, err := c.passIncidents(ctx); err == nil {
		t.Fatalf("a failed read of the versions gave %d incidents", len(got))
	}
	counter.versionsErr = nil
	if _, err := c.passIncidents(ctx); err == nil || counter.versions != before+1 {
		t.Fatal("retried failed versions in the same pass")
	}
	c.facts.begin()
	reads("after a failed list", 257+257+2, 0)
}

// The nodes of the store and the readiness of the pool are read once for the
// decisions of five seconds. The clock only discards what was read: it never
// lets an older answer start a step.
func TestNodeReadsOfAPassHaveAnAge(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 3)
	counter, p := &listCounter{Store: st}, &readyPlatform{notReady: map[string]bool{"n2": true}}
	c.store, c.platform = counter, p
	read := func(when string, nodeLists, readyLists int, gets ...string) {
		t.Helper()
		counter.nodes, p.lists, p.gets = 0, 0, nil
		for range 2 {
			nodes, err := c.passNodes(ctx)
			if err != nil || len(nodes) != 3 {
				t.Fatalf("%s: %d nodes, %v, want 3", when, len(nodes), err)
			}
			for i := 1; i <= 3; i++ {
				ready, err := c.poolNodeReady(ctx, p, nodeName(i))
				if err != nil || ready == p.notReady[nodeName(i)] {
					t.Fatalf("%s: %s ready = %v, %v, want %v", when, nodeName(i), ready, err, !p.notReady[nodeName(i)])
				}
			}
		}
		if counter.nodes != nodeLists || p.lists != readyLists || !slices.Equal(p.gets, gets) {
			t.Fatalf("%s: %d lists of the nodes, %d of the readiness, single reads %v, want %d, %d, %v",
				when, counter.nodes, p.lists, p.gets, nodeLists, readyLists, gets)
		}
	}
	age := func(by time.Duration) {
		c.facts.pass.nodesAt = time.Now().Add(-by)
		c.facts.pass.readyAt = time.Now().Add(-by)
	}
	each := []string{"n1", "n2", "n3", "n1", "n2", "n3"}
	read("outside a pass", 2, 0, each...)
	c.facts.begin()
	read("in a pass", 1, 1)
	if c.facts.pass.nodesAt.After(counter.nodesRead) || c.facts.pass.readyAt.After(p.listed) {
		t.Fatal("the age of an answer counts from after the read, want from before it")
	}
	age(4 * time.Second)
	read("four seconds later", 0, 0)
	age(5 * time.Second)
	p.notReady = map[string]bool{"n3": true}
	read("five seconds later", 1, 1)
	c.facts.begin()
	read("in the next pass", 1, 1)

	// A node that the list lacks is asked for by its name, once per list.
	c.facts.begin()
	p.unlisted = map[string]bool{"n1": true, "n3": true}
	read("two nodes are not in the list", 1, 1, "n1", "n3")
	age(nodeReadAge)
	p.getErr = errors.New("connection refused")
	if ready, err := c.poolNodeReady(ctx, p, "n1"); err == nil || ready {
		t.Fatalf("a failed read of a node = %v, %v", ready, err)
	}
	c.facts.end()

	// A platform that has no list answers for each node.
	single := struct{ nodeReadiness }{p}
	c.platform = &autoCloudPlatform{}
	p.getErr = nil
	c.facts.begin()
	p.gets = nil
	if ready, err := c.poolNodeReady(ctx, single, "n1"); err != nil || !ready || !slices.Equal(p.gets, []string{"n1"}) {
		t.Fatalf("without a list: %v, %v, reads %v", ready, err, p.gets)
	}
	c.facts.end()
}

// A failed list of the readiness answers the decisions of the next seconds
// too, with the failure. A caller that was cancelled leaves none behind, and
// a failed list of the store's nodes is read again.
func TestFailedNodeReadsOfAPass(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 1)
	refused := errors.New("connection refused")
	counter, p := &listCounter{Store: st, err: refused}, &readyPlatform{listErr: refused}
	c.store, c.platform = counter, p
	c.facts.begin()
	defer c.facts.end()
	for range 3 {
		if ready, err := c.poolNodeReady(ctx, p, "n1"); !errors.Is(err, refused) || ready {
			t.Fatalf("ready = %v, %v, want the failure", ready, err)
		}
	}
	if p.lists != 1 || len(p.gets) != 0 {
		t.Fatalf("%d lists and %d single reads, want one list", p.lists, len(p.gets))
	}
	p.listErr = nil
	c.facts.pass.readyAt = time.Now().Add(-5 * time.Second)
	if ready, err := c.poolNodeReady(ctx, p, "n1"); err != nil || !ready {
		t.Fatalf("five seconds later: ready = %v, %v", ready, err)
	}

	c.facts.begin()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	p.listErr = context.Canceled
	if _, err := c.poolNodeReady(cancelled, p, "n1"); err == nil {
		t.Fatal("the cancelled caller got an answer")
	}
	p.listErr = nil
	if ready, err := c.poolNodeReady(ctx, p, "n1"); err != nil || !ready {
		t.Fatalf("after a cancelled caller: ready = %v, %v", ready, err)
	}

	if _, err := c.passNodes(ctx); !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the failure", err)
	}
	counter.err = nil
	c.facts.pass.nodesAt = time.Now().Add(-2 * nodeReadAge)
	if nodes, err := c.passNodes(ctx); !errors.Is(err, refused) || nodes != nil || counter.nodes != 1 {
		t.Fatal("failed inventory lost in the same pass")
	}
	c.facts.begin()
	if nodes, err := c.passNodes(ctx); err != nil || len(nodes) != 1 {
		t.Fatalf("after a failed list: %d nodes, %v", len(nodes), err)
	}
}

// A read that ends after its pass does not reach the next one.
func TestALateReadStaysInItsPass(t *testing.T) {
	ctx := context.Background()
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 1)
	openOn(t, c, "n1")
	p := &readyPlatform{}
	c.platform = p
	c.store = &listCounter{Store: st, beforeList: c.facts.begin}
	c.facts.begin()
	defer c.facts.end()
	if open, err := c.passIncidents(ctx); err != nil || len(open) != 1 {
		t.Fatalf("%d incidents, %v, want one", len(open), err)
	}
	if len(c.facts.current().incidents) != 0 {
		t.Fatal("the next pass has the incidents of the pass before")
	}
}

// What the policy cannot read about the pool holds the step: a list that
// failed, and a node that neither the list nor a read of its own shows.
func TestUnreadablePoolHoldsTheStepsOfAPass(t *testing.T) {
	refused := errors.New("connection refused")
	for _, tc := range []struct {
		name string
		p    *readyPlatform
		node string // the node that the reason names
		gets int
	}{
		{"the list fails", &readyPlatform{listErr: refused}, "n4", 0},
		{"a node is not in the list and its read fails", &readyPlatform{unlisted: map[string]bool{"n6": true}, getErr: refused}, "n6", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := autoSettings()
			settings.MaxConcurrentNodes = 8
			c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 8)
			c.SetEngine(drainFirstEngine(t, settings))
			var signals []types.Signal
			for i := 1; i <= 3; i++ {
				signals = append(signals, signal(types.ClassFellOffBus, nodeName(i), "GPU-"+nodeName(i)))
			}
			c.platform = tc.p
			opened := waitForOnePass(t, c, st, signals...)
			tc.p.lists, tc.p.gets = 0, nil
			c.reconcile(context.Background())
			if got := startedByPolicy(t, c, opened); got != 0 {
				t.Fatalf("%d steps started, want none", got)
			}
			for _, inc := range opened {
				if reason := parkReason(t, st, inc.ID); !strings.Contains(reason, "the readiness of pool node "+tc.node+" cannot be read") {
					t.Fatalf("incident on %s: %q, want the hold of node %s", inc.Target.Node, reason, tc.node)
				}
			}
			if tc.p.lists != 1 || len(tc.p.gets) != tc.gets {
				t.Fatalf("%d lists and single reads %v, want one list and %d reads", tc.p.lists, tc.p.gets, tc.gets)
			}
		})
	}
}

// livePoolPlatform is the Kubernetes platform with the cloud of the fixture.
type livePoolPlatform struct {
	*kubernetes.Platform
	readyPlatform autoCloudPlatform
}

func (p *livePoolPlatform) CloudNode(ctx context.Context, node string) (cloud.NodeRef, error) {
	return p.readyPlatform.CloudNode(ctx, node)
}

func (p *livePoolPlatform) RecoveryEligibility(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	return p.readyPlatform.RecoveryEligibility(ctx, pin)
}

func (p *livePoolPlatform) CloudNodeDeleting(ctx context.Context, node string) (cloud.NodeRef, bool, error) {
	ref, err := p.CloudNode(ctx, node)
	ref.Ready = true
	return ref, false, err
}

func (p *livePoolPlatform) CloudRecyclingConfigured() bool { return true }

func (p *livePoolPlatform) RecyclePinnedNode(context.Context, cloud.NodeIdentity) error { return nil }

func (p *livePoolPlatform) ReplacePinnedNode(context.Context, cloud.NodeIdentity) error { return nil }

// poolAPI counts live node requests. Other resources can be served by extra.
func poolAPI(t *testing.T, list corev1.NodeList, extra func(*http.Request) any) (*kubernetes.Platform, func(func()) (lists, gets int)) {
	t.Helper()
	var mu sync.Mutex
	lists, gets := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("sendInitialEvents") != "" {
			// A server without this answers so, and the client lists.
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
				Status: metav1.StatusFailure, Reason: metav1.StatusReasonInvalid, Code: http.StatusUnprocessableEntity})
			return
		}
		if r.URL.Query().Get("watch") != "" {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if extra != nil {
			if reply := extra(r); reply != nil {
				if failure, ok := reply.(*metav1.Status); ok {
					w.WriteHeader(int(failure.Code))
				}
				if err := json.NewEncoder(w).Encode(reply); err != nil {
					t.Error(err)
				}
				return
			}
		}
		if node, ok := strings.CutPrefix(r.URL.Path, "/api/v1/nodes"); ok && r.Method == http.MethodGet {
			mu.Lock()
			defer mu.Unlock()
			if node == "" {
				lists++
				_ = json.NewEncoder(w).Encode(list)
				return
			}
			for _, n := range list.Items {
				if "/"+n.Name == node {
					gets++
					_ = json.NewEncoder(w).Encode(n)
					return
				}
			}
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
			Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound})
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(srv.CloseClientConnections)
	kubeconfig := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(kubeconfig, fmt.Appendf(nil, `{"apiVersion":"v1","kind":"Config","current-context":"a",
				"clusters":[{"name":"a","cluster":{"server":%q}}],"users":[{"name":"a","user":{}}],
				"contexts":[{"name":"a","context":{"cluster":"a","user":"a"}}]}`, srv.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	live, err := kubernetes.New(kubeconfig)
	if err != nil {
		t.Fatal(err)
	}

	requests := func(do func()) (int, int) {
		mu.Lock()
		lists, gets = 0, 0
		mu.Unlock()
		do()
		mu.Lock()
		defer mu.Unlock()
		return lists, gets
	}
	return live, requests
}

// The requests to the API server for the readiness of a pool do not grow with
// the incidents that wait in a pass, nor with the nodes of the pool.
func TestReadinessOfThePoolIsOneRequestInAPass(t *testing.T) {
	const poolNodes = 30
	storeLists := map[int]int{}
	for _, waiting := range []int{1, 6} {
		t.Run(fmt.Sprintf("%d waiting", waiting), func(t *testing.T) {
			name := func(i int) string { return fmt.Sprintf("pool-%02d", i) }
			list := corev1.NodeList{TypeMeta: metav1.TypeMeta{Kind: "NodeList", APIVersion: "v1"}, ListMeta: metav1.ListMeta{ResourceVersion: "5"}}
			for i := range poolNodes {
				list.Items = append(list.Items, corev1.Node{
					TypeMeta: metav1.TypeMeta{Kind: "Node", APIVersion: "v1"},
					ObjectMeta: metav1.ObjectMeta{Name: name(i), UID: apitypes.UID("uid-" + name(i)), ResourceVersion: "5",
						Labels: map[string]string{"pool": "train"}},
					Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
				})
			}
			live, requests := poolAPI(t, list, func(r *http.Request) any {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/pods" {
					selector := r.URL.Query().Get("fieldSelector")
					for i := range waiting {
						if selector == "spec.nodeName="+name(i) {
							return &corev1.PodList{TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"}}
						}
					}
				}
				return nil
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			live.StartNodeCache(ctx)
			eventually(t, "the node cache is synced", func() bool {
				lists, _ := requests(func() { _, _ = live.NodeInventory(ctx) })
				return lists == 0
			})
			st, err := sqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			for i := range poolNodes {
				if err := st.UpsertNode(ctx, &types.Node{Name: name(i), Labels: map[string]string{"pool": "train"}}); err != nil {
					t.Fatal(err)
				}
			}
			settings := autoSettings()
			settings.MaxConcurrentNodes, settings.MaxUnhealthyPercent = 0, 100
			gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8, DryRun: true})
			c := New(st, st, drainFirstEngine(t, settings), gate, safety.NewFlapDetector(100, time.Hour),
				&livePoolPlatform{Platform: live}, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			c.SetTimings(time.Millisecond, 0)
			qualifyAutoProfile(t, c)
			var signals []types.Signal
			for i := range waiting {
				signals = append(signals, signal(types.ClassFellOffBus, name(i), "GPU-"+name(i)))
			}
			opened := waitForOnePass(t, c, st, signals...)

			counter := &listCounter{Store: st}
			c.store = counter
			gotLists, gotGets := requests(func() { c.reconcile(ctx) })
			storeLists[waiting] = counter.nodes
			for _, inc := range opened {
				if reason := parkReason(t, st, inc.ID); !strings.Contains(reason, "already recovering 0 node(s), its limit") {
					t.Fatalf("incident on %s: %q, want its decision to reach the limit", inc.Target.Node, reason)
				}
			}
			if gotLists != 1 || gotGets != 0 {
				t.Fatalf("%d lists and %d single reads of the nodes in a pass, want one list", gotLists, gotGets)
			}
		})
	}
	if storeLists[1] != storeLists[6] {
		t.Fatalf("lists of the store's nodes by waiting incidents: %v, want the same number", storeLists)
	}
}
