// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// TestEveryCordonOwnerHasAJanitorBranch reads every CordonForOwner call in the
// module outside tests and checks that the janitor parses the owner it writes
// as what it is. An owner read as an incident ID that is none sends an operator
// a node_kept notice about an incident the store never had.
func TestEveryCordonOwnerHasAJanitorBranch(t *testing.T) {
	// Each owner argument as written, resolved through a local definition,
	// with an owner of that form and what the janitor must read it as.
	known := map[string]struct {
		sample string
		kind   cordonOwnerKind
	}{
		// The cordon step (cordonForIncident).
		"inc.ID": {"inc-1", ownerIncident},
		// releaseSuccessor, while it removes a successor.
		"successorReleaseOwner(inc.ID)": {successorReleaseOwner("inc-1"), ownerSuccessorRelease},
		// The exception: the bare-metal Cordon, which nothing in KubeNeuron
		// calls. No incident stands behind it, so the janitor leaves it alone
		// and says nothing.
		"unownedCordonOwner": {platform.UnownedCordonOwner, ownerUnowned},
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == ".git" || name == "node_modules" || name == "testdata" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "CordonForOwner" || len(call.Args) != 4 {
					return true
				}
				owner := definedAs(fn, call.Args[2])
				if _, ok := known[owner]; !ok {
					t.Errorf("%s: CordonForOwner writes owner %s; teach cordonOwnerOf and the janitor what it is, then list it here",
						fset.Position(call.Pos()), owner)
				}
				seen[owner] = true
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for owner, form := range known {
		if !seen[owner] {
			t.Errorf("no CordonForOwner call writes owner %s any more; take it off this list", owner)
		}
		if got, ok := cordonOwnerOf(form.sample); !ok || got.kind != form.kind {
			t.Errorf("cordonOwnerOf(%q) = %+v, %v; want kind %d", form.sample, got, ok, form.kind)
		}
	}
	// The platform writes the legacy entry itself, for a cordon from before
	// owner sets.
	legacy := platform.LegacyCordonOwner(cordonReason(sharedCordonIncident("inc-1", types.ClassECCDBE)))
	if got, ok := cordonOwnerOf(legacy); !ok || got.kind != ownerLegacy || got.incident != "inc-1" {
		t.Errorf("cordonOwnerOf(%q) = %+v, %v; want the legacy hold of inc-1", legacy, got, ok)
	}
	if got, ok := cordonOwnerOf(successorReleaseOwner("inc-1")); !ok || got.incident != "inc-1" {
		t.Errorf("cordonOwnerOf(%q) = %+v, %v; want incident inc-1", successorReleaseOwner("inc-1"), got, ok)
	}
}

// definedAs is expr as written, or, for a name defined in fn with :=, what it
// is defined as.
func definedAs(fn *ast.FuncDecl, expr ast.Expr) string {
	name, ok := expr.(*ast.Ident)
	if !ok {
		return gotypes.ExprString(expr)
	}
	found := ""
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || assign.Tok != token.DEFINE || len(assign.Lhs) != len(assign.Rhs) {
			return true
		}
		for i, lhs := range assign.Lhs {
			if id, ok := lhs.(*ast.Ident); ok && id.Name == name.Name {
				found = gotypes.ExprString(assign.Rhs[i])
			}
		}
		return true
	})
	if found == "" {
		return name.Name
	}
	return found
}

// TestEverySuccessorOutcomeIsKnownToTheJanitor reads the successor outcomes
// from pkg/types and checks that the janitor knows for each whether the
// successor stays in the pool. One it does not know keeps the cordon of
// releaseSuccessor on the node.
func TestEverySuccessorOutcomeIsKnownToTheJanitor(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "..", "pkg", "types", "types.go"), nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := []string{settledByOperator}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST || !declares(gen, "SuccessorReplaced") {
			continue
		}
		for _, spec := range gen.Specs {
			for _, value := range spec.(*ast.ValueSpec).Values {
				lit, ok := value.(*ast.BasicLit)
				if !ok {
					t.Fatalf("outcome %s is not a string literal", gotypes.ExprString(value))
				}
				outcome, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				outcomes = append(outcomes, outcome)
			}
		}
	}
	if len(outcomes) < 6 {
		t.Fatalf("outcomes = %v; the const block of SuccessorReplaced was not found", outcomes)
	}
	for _, outcome := range outcomes {
		if _, known := successorStays(outcome); !known {
			t.Errorf("successorStays(%q) does not know the outcome; say whether the successor stays in the pool", outcome)
		}
	}
}

func declares(gen *ast.GenDecl, name string) bool {
	for _, spec := range gen.Specs {
		for _, id := range spec.(*ast.ValueSpec).Names {
			if id.Name == name {
				return true
			}
		}
	}
	return false
}

// The hold releaseSuccessor takes is judged by how the successor operation
// ended, not by the incident's state, and never as the cordon of an incident
// the store does not know: while the removal runs, nothing happens; a
// successor that stays in the pool gets its node back; the Node of a removed
// machine stays cordoned and is reported once if it is still there ten
// minutes after the removal.
func TestTheCordonOfASuccessorRemovalFollowsItsOperation(t *testing.T) {
	const owner = "successor-release/inc-7"
	for _, tc := range []struct {
		name     string
		outcome  string
		endedAgo time.Duration
		// uncordoned: the hold is released; reported: one notice and the
		// hold marked held.
		uncordoned, reported bool
	}{
		{name: "removal running"},
		{name: "took over", outcome: types.SuccessorReplaced, uncordoned: true},
		{name: "handed over", outcome: types.SuccessorHandedOver, uncordoned: true},
		{name: "settled", outcome: settledByOperator, uncordoned: true},
		{name: "removed just now", outcome: types.SuccessorReleased, endedAgo: time.Minute},
		{name: "removed, node still there", outcome: types.SuccessorReleased, endedAgo: 11 * time.Minute, reported: true},
		{name: "capacity denied, node still there", outcome: types.SuccessorCapacityDenied, endedAgo: 11 * time.Minute, reported: true},
		{name: "not created, node there", outcome: types.SuccessorNotCreated, endedAgo: 11 * time.Minute, reported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &unknownPlatform{unschedulable: map[string]bool{"n9": true}}
			c, st := stackTestController(t, p)
			notifier := &recordingNotifier{}
			c.notifier = notifier
			ctx := context.Background()
			inc := keptIncident(types.StateNeedsHuman, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9")
			if tc.outcome != "" {
				ended := time.Now().Add(-tc.endedAgo)
				inc.Successor.Outcome, inc.Successor.EndedAt = tc.outcome, &ended
			}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := p.CordonForOwner(ctx, "n9", owner, "kubeneuron: removing an unused replacement"); err != nil {
				t.Fatal(err)
			}

			for range 3 {
				c.reconcileCordonedNodes(ctx)
			}
			if got := slices.Contains(p.uncordoned, "n9"); got != tc.uncordoned {
				t.Fatalf("uncordoned = %v, holders = %v; want the node returned to service: %v", p.uncordoned, p.owners["n9"], tc.uncordoned)
			}
			if held := slices.Contains(p.heldOwners["n9"], owner); held != tc.reported || len(p.unknown["n9"]) != 0 {
				t.Fatalf("held = %v, unknown = %v; want the hold held only once it is reported, and never unknown", p.heldOwners["n9"], p.unknown["n9"])
			}
			want := 0
			if tc.reported {
				want = 1
			}
			if len(notifier.events) != want {
				t.Fatalf("notices = %+v; want %d", notifier.events, want)
			}
			if !tc.reported {
				return
			}
			ev := notifier.events[0]
			if ev.Kind != notify.EventNeedsHuman || ev.Incident == nil || ev.Incident.ID != "inc-7" {
				t.Fatalf("notice = %+v; want needs_human for inc-7", ev)
			}
			for _, part := range []string{
				"Node n9 is still registered, although the cloud accepted the removal of its machine from pool train at ",
				"The node was a replacement for node n1, and incident inc-7 did not need it in the end; KubeNeuron keeps it cordoned. ",
				"Check that the machine is gone from pool train: if it still runs, your cloud bills it, so remove it from the pool. ",
			} {
				if !strings.Contains(ev.Message, part) {
					t.Errorf("message %q does not contain %q", ev.Message, part)
				}
			}
			if !strings.HasSuffix(ev.Message, ". Then run kubectl delete node n9") || strings.Contains(ev.Message, "uncordon") {
				t.Errorf("message %q; want the command to delete the node last, and no uncordon of a node whose machine was removed", ev.Message)
			}
		})
	}
}

// An outcome the janitor does not know keeps the removal's hold, and says so
// once for the node and incident, not on every pass.
func TestAnUnknownRemovalOutcomeIsLoggedOnce(t *testing.T) {
	const owner = "successor-release/inc-7"
	p := &unknownPlatform{unschedulable: map[string]bool{"n9": true}}
	c, st := stackTestController(t, p)
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := context.Background()
	inc := keptIncident(types.StateNeedsHuman, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9")
	ended := time.Now().Add(-time.Hour)
	inc.Successor.Outcome, inc.Successor.EndedAt = "an-outcome-of-a-later-version", &ended
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "n9", owner, "kubeneuron: removing an unused replacement"); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if slices.Contains(p.uncordoned, "n9") || len(p.heldOwners["n9"]) != 0 {
		t.Fatalf("uncordoned = %v, held = %v; want the hold kept as it is", p.uncordoned, p.heldOwners["n9"])
	}
	const line = "keeping the cordon of a replacement whose operation ended in an unknown way"
	if got := strings.Count(logs.String(), line); got != 1 {
		t.Fatalf("logged %d times, want once:\n%s", got, logs.String())
	}
}

// A successor that stays in the pool loses only the removal's hold: a node
// another incident has cordoned since stays cordoned for that incident.
func TestTheRemovalHoldLeavesTheCordonOfAnotherIncident(t *testing.T) {
	p := &unknownPlatform{unschedulable: map[string]bool{"n9": true}}
	c, st := stackTestController(t, p)
	notifier := &recordingNotifier{}
	c.notifier = notifier
	ctx := context.Background()
	kept := keptIncident(types.StateNeedsHuman, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9")
	now := time.Now()
	kept.Successor.Outcome, kept.Successor.EndedAt = types.SuccessorHandedOver, &now
	other := &types.Incident{ID: "inc-8", Target: types.Target{Node: "n9"}, Class: types.ClassECCDBE, State: types.StateExecuting,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	for _, inc := range []*types.Incident{kept, other} {
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.CordonForOwner(ctx, "n9", successorReleaseOwner("inc-7"), "kubeneuron: removing an unused replacement"); err != nil {
		t.Fatal(err)
	}
	if err := p.CordonForOwner(ctx, "n9", other.ID, cordonReason(other)); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if !slices.Equal(p.owners["n9"], []string{"inc-8"}) || len(p.uncordoned) != 0 || len(notifier.events) != 0 {
		t.Fatalf("holders %v, uncordoned %v, notices %+v; want only the hold of inc-8 left, n9 cordoned and nothing said",
			p.owners["n9"], p.uncordoned, notifier.events)
	}
}

// The real case of a store with no record is unchanged for the removal's hold
// too: kept, marked, and one node_kept notice, which names the incident, not
// the hold (TestCordonOfAnIncidentTheStoreNeverKnewIsKeptAndReportedOnce for
// the cordon step's own hold). A pruned row of a hold already decided says
// nothing.
func TestTheRemovalCordonOfAnIncidentTheStoreNeverKnewIsReportedForThatIncident(t *testing.T) {
	p := &unknownPlatform{unschedulable: map[string]bool{"n9": true, "n8": true}}
	c, _ := stackTestController(t, p)
	notifier := &recordingNotifier{}
	c.notifier = notifier
	ctx := context.Background()
	for _, node := range []string{"n9", "n8"} {
		if err := p.CordonForOwner(ctx, node, successorReleaseOwner("inc-old"), "kubeneuron: removing an unused replacement"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.MarkCordonHeldIfOwner(ctx, "n8", successorReleaseOwner("inc-old")); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if !p.cordoned("n9") || !p.cordoned("n8") || len(p.uncordoned) != 0 {
		t.Fatalf("uncordoned = %v; a hold of an incident the store does not know went back into service", p.uncordoned)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("notices = %+v; want one, for the hold not decided before", notifier.events)
	}
	ev := notifier.events[0]
	if ev.Kind != notify.EventNodeKept || ev.Node != "n9" || ev.IncidentID != "inc-old" ||
		!strings.Contains(ev.Message, "Node n9 carries a KubeNeuron cordon for incident inc-old, but") {
		t.Fatalf("notice = %+v; want node_kept for n9 naming incident inc-old", ev)
	}
}

// The bare-metal Cordon's hold names no incident: the janitor neither
// releases it nor marks or reports it.
func TestAnUnownedCordonIsLeftAlone(t *testing.T) {
	p := &unknownPlatform{}
	c, _ := stackTestController(t, p)
	notifier := &recordingNotifier{}
	c.notifier = notifier
	ctx := context.Background()
	if err := p.CordonForOwner(ctx, "node-a", platform.UnownedCordonOwner, "kubeneuron: maintenance"); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if !p.cordoned("node-a") || len(p.heldOwners["node-a"]) != 0 || len(p.unknown["node-a"]) != 0 || len(notifier.events) != 0 {
		t.Fatalf("holders %v, held %v, unknown %v, notices %+v; want the unowned hold untouched and nothing said",
			p.owners["node-a"], p.heldOwners["node-a"], p.unknown["node-a"], notifier.events)
	}
}

// releasePlatform is successorPlatform as the cordon janitor sees it: the
// owners its cordons carry, and the holds the janitor marks held or unknown.
type releasePlatform struct {
	*successorPlatform
	held, unknown map[string][]string
}

var (
	_ platform.CordonJanitor       = (*releasePlatform)(nil)
	_ platform.UnknownCordonKeeper = (*releasePlatform)(nil)
)

func (p *releasePlatform) CordonedNodes(context.Context) ([]platform.CordonedNode, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []platform.CordonedNode
	for node, owners := range p.cordoned {
		if len(owners) > 0 {
			out = append(out, platform.CordonedNode{Name: node, Reason: "kubeneuron: removing an unused replacement",
				Owners: slices.Compact(slices.Sorted(slices.Values(owners))), HeldOwners: slices.Clone(p.held[node])})
		}
	}
	return out, nil
}

func (p *releasePlatform) UncordonIfReason(context.Context, string, string) (bool, error) {
	return false, nil
}

func (p *releasePlatform) MarkCordonHeldIfReason(context.Context, string, string) (bool, error) {
	return false, nil
}

func (p *releasePlatform) MarkCordonHeldIfOwner(_ context.Context, node, owner string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return mark(&p.held, p.cordoned[node], node, owner), nil
}

func (p *releasePlatform) MarkCordonUnknownIfOwner(_ context.Context, node, owner string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mark(&p.held, p.cordoned[node], node, owner)
	return mark(&p.unknown, p.cordoned[node], node, owner), nil
}

func (p *releasePlatform) ClearUnknownCordonsReleasedByHand(context.Context) ([]string, error) {
	return nil, nil
}

func (p *releasePlatform) ForgetUnknownCordon(_ context.Context, node, owner string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.unknown[node] = slices.DeleteFunc(p.unknown[node], func(o string) bool { return o == owner })
	return nil
}

// mark adds owner to (*marks)[node] if owners holds it, and reports whether
// it was not there before.
func mark(marks *map[string][]string, owners []string, node, owner string) bool {
	if !slices.Contains(owners, owner) || slices.Contains((*marks)[node], owner) {
		return false
	}
	if *marks == nil {
		*marks = map[string][]string{}
	}
	(*marks)[node] = append((*marks)[node], owner)
	return true
}

// removalCordoned is a rejected incident whose successor n9 was created and
// whose removal cordoned n9 and then failed, as when the cloud does not answer
// within the sweep's bound: the operation is open and n9 keeps the hold.
func removalCordoned(t *testing.T) (*Controller, *releasePlatform, *recordingNotifier) {
	t.Helper()
	ctx := context.Background()
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
	jp := &releasePlatform{successorPlatform: p}
	c.platform = jp
	p.created, p.releaseErr = time.Now(), errors.New("the delete was not answered in time")
	if err := st.CreateIncident(ctx, keptIncident(types.StateNeedsHuman, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9")); err != nil {
		t.Fatal(err)
	}
	c.sweepSuccessors(ctx)
	if got := mustIncident(t, st, "inc-7").Successor; !got.Open() || !slices.Contains(p.cordoned["n9"], successorReleaseOwner("inc-7")) {
		t.Fatalf("successor %+v, n9 holders %v; want the removal open with n9 cordoned", got, p.cordoned["n9"])
	}
	return c, jp, notifier
}

// janitorSaid is what the janitor sent about the removal's hold: node_kept
// notices and needs_human notices of inc-7.
func janitorSaid(r *recordingNotifier) []notify.NotifyEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []notify.NotifyEvent
	for _, ev := range r.events {
		if ev.Kind == notify.EventNodeKept || ev.Kind == notify.EventNeedsHuman {
			out = append(out, ev)
		}
	}
	return out
}

// Between the removal's cordon and the cloud's answer the janitor sends
// nothing and marks nothing, also once the removal has ended and the Node is
// on its way out with its machine. One still there ten minutes after the cloud
// accepted the removal is reported once, without an uncordon.
func TestAJanitorPassDuringASuccessorRemovalSaysNothing(t *testing.T) {
	ctx := context.Background()
	c, p, notifier := removalCordoned(t)
	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if said := janitorSaid(notifier); len(said) != 0 || len(p.held["n9"]) != 0 || !p.cordonedNode("n9") {
		t.Fatalf("notices %+v, held %v, holders %v; want nothing said or marked while the removal runs", said, p.held["n9"], p.cordoned["n9"])
	}

	p.mu.Lock()
	p.releaseErr = nil
	p.mu.Unlock()
	c.sweepSuccessors(ctx)
	st := c.store
	got, err := st.GetIncident(ctx, "inc-7")
	if err != nil {
		t.Fatal(err)
	}
	if got.Successor.Outcome != types.SuccessorReleased || len(p.released) != 1 {
		t.Fatalf("successor %+v, released %v; want the successor removed", got.Successor, p.released)
	}
	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if said := janitorSaid(notifier); len(said) != 0 || len(p.held["n9"]) != 0 || !p.cordonedNode("n9") {
		t.Fatalf("notices %+v, held %v, holders %v; want nothing said or marked while the Node leaves", said, p.held["n9"], p.cordoned["n9"])
	}

	ended := time.Now().Add(-releasedSuccessorNodeGrace - time.Second)
	got.Successor.EndedAt = &ended
	if err := st.UpdateIncident(ctx, got); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	said := janitorSaid(notifier)
	if len(said) != 1 || said[0].Kind != notify.EventNeedsHuman || !strings.Contains(said[0].Message, "Node n9 is still registered") ||
		!slices.Contains(p.held["n9"], successorReleaseOwner("inc-7")) || !p.cordonedNode("n9") {
		t.Fatalf("notices %+v, held %v, holders %v; want one notice and the hold kept and marked", said, p.held["n9"], p.cordoned["n9"])
	}
}

// A removal that cordoned the successor and failed, then found the old node
// gone, keeps the successor for an operator, who is told of it by the notice
// of a kept successor. The janitor gives the node back without a word of its
// own: a successor kept so that the pool is not a node short must not stay
// cordoned.
func TestAKeptSuccessorLeftCordonedByAFailedRemovalReturnsToService(t *testing.T) {
	ctx := context.Background()
	c, p, notifier := removalCordoned(t)
	p.removeOutside("n1", false)
	c.sweepSuccessors(ctx)
	c.sweepSuccessorNotices(ctx)
	got, err := c.store.GetIncident(ctx, "inc-7")
	if err != nil {
		t.Fatal(err)
	}
	if got.Successor.Outcome != types.SuccessorHandedOver {
		t.Fatalf("successor %+v; want it kept for an operator", got.Successor)
	}
	kept := successorKept(notifier, "inc-7")
	if len(kept) != 1 || !strings.Contains(kept[0].Message, "KubeNeuron added node n9 to pool train as a replacement for node n1. KubeNeuron kept it") {
		t.Fatalf("kept notices %+v; want one naming n9", kept)
	}

	for range 3 {
		c.reconcileCordonedNodes(ctx)
	}
	if said := janitorSaid(notifier); len(said) != 0 || p.cordonedNode("n9") {
		t.Fatalf("notices %+v, n9 holders %v; want n9 back in service and nothing more said", said, p.cordoned["n9"])
	}
}

// An operator may settle the open removal of a halted incident. The janitor
// then gives the successor's node back: nothing of KubeNeuron's is left on a
// node the operator decided about.
func TestSettlingAnOpenRemovalReturnsTheSuccessorToService(t *testing.T) {
	ctx := context.Background()
	c, p, notifier := removalCordoned(t)
	if _, _, err := c.ResolveSettledCloudOperation(ctx, "inc-7", "alice", "n9 stays in pool train", 0, "settle"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		c.sweepSuccessors(ctx)
		c.reconcileCordonedNodes(ctx)
	}
	got, err := c.store.GetIncident(ctx, "inc-7")
	if err != nil {
		t.Fatal(err)
	}
	if got.Successor.Outcome != settledByOperator || len(p.released) != 0 {
		t.Fatalf("successor %+v, released %v; want it settled and not removed", got.Successor, p.released)
	}
	if said := janitorSaid(notifier); len(said) != 0 || p.cordonedNode("n9") {
		t.Fatalf("notices %+v, n9 holders %v; want n9 back in service and nothing said", said, p.cordoned["n9"])
	}
}
