// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// evidencePlatform answers the node evidence read on top of the automatic
// fixture's cloud platform.
type evidencePlatform struct {
	autoCloudPlatform
	nodes map[string]*evidence.Node
	err   error
	reads int
}

func (p *evidencePlatform) NodeEvidence(_ context.Context, node string) (*evidence.Node, error) {
	p.reads++
	if p.err != nil {
		return nil, p.err
	}
	return p.nodes[node], nil
}

func evidenceRows(t *testing.T, st *sqlite.Store, id string) []map[string]string {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]string
	for _, e := range trail {
		if e.Action == EvidenceAction {
			rows = append(rows, e.Params)
		}
	}
	return rows
}

func firstEvidence(t *testing.T, st *sqlite.Store, id string) types.IncidentEvidence {
	t.Helper()
	rows := evidenceRows(t, st, id)
	if len(rows) == 0 {
		t.Fatalf("no evidence row for %s", id)
	}
	var ev types.IncidentEvidence
	if err := json.Unmarshal([]byte(rows[0]["incident_evidence"]), &ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

func healthyEvidenceNode() *evidence.Node {
	return &evidence.Node{
		Capacity:    map[string]int64{"nvidia.com/gpu": 8},
		Allocatable: map[string]int64{"nvidia.com/gpu": 8},
		Pods:        []evidence.Pod{{Labels: map[string]string{"app": "nvidia-device-plugin-daemonset"}, Running: true, Ready: true}},
	}
}

func TestOpeningRecordsEvidence(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Approval, nil, 4)
	p := &evidencePlatform{nodes: map[string]*evidence.Node{"n1": healthyEvidenceNode()}}
	c.platform = p
	id := openOn(t, c, "n1")
	ev := firstEvidence(t, st, id)
	if ev.Location.Location != types.LocationThisNode || ev.Software.State != types.EvidenceOK || ev.Network.State != types.EvidenceUnknown {
		t.Fatalf("evidence %+v", ev)
	}
	if p.reads != 1 {
		t.Fatalf("node read %d times", p.reads)
	}
}

func TestUnreadableNodeEvidenceIsUnknown(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Approval, nil, 4)
	c.platform = &evidencePlatform{err: errors.New("forbidden")}
	ev := firstEvidence(t, st, openOn(t, c, "n1"))
	if ev.Software.State != types.EvidenceUnknown || ev.Network.State != types.EvidenceUnknown {
		t.Fatalf("an unread node must be unknown, never ok: %+v", ev)
	}
}

func TestSimultaneousFaultsAreGrouped(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Approval, nil, 4)
	c.platform = &evidencePlatform{nodes: map[string]*evidence.Node{"n1": healthyEvidenceNode(), "n2": healthyEvidenceNode()}}
	first := openOn(t, c, "n1")
	second := openOn(t, c, "n2")
	ev := firstEvidence(t, st, second)
	if ev.Location.Location != types.LocationShared || ev.Location.Group != first || len(ev.Location.Members) != 2 {
		t.Fatalf("second incident: %+v", ev.Location)
	}
	// The first incident is regrouped by a location-only row.
	rows := evidenceRows(t, st, first)
	if len(rows) != 2 || rows[1]["fault_location"] == "" || rows[1]["incident_evidence"] != "" {
		t.Fatalf("first incident rows %v", rows)
	}
	var loc types.LocationEvidence
	if err := json.Unmarshal([]byte(rows[1]["fault_location"]), &loc); err != nil || loc.Location != types.LocationShared || loc.Group != first {
		t.Fatalf("regrouped first: %+v %v", loc, err)
	}
}

func TestAutomaticNeedsAQualifiedPair(t *testing.T) {
	for name, tc := range map[string]struct {
		profiles   []string
		unprofiled bool
		want       string
	}{
		"no qualified profile":    {nil, false, "lists no profile"},
		"overlapping profiles":    {[]string{autoProfile}, false, "leave exactly one"},
		"another profile":         {[]string{"other-profile"}, false, "is not listed"},
		"node matches no profile": {[]string{autoProfile}, true, "no AcceleratorRuntimeProfile selects"},
	} {
		t.Run(name, func(t *testing.T) {
			settings := autoSettings()
			settings.QualifiedProfiles = tc.profiles
			c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 4)
			if name == "overlapping profiles" {
				c.mutateRuntimeConfig(func(rc *RuntimeConfig) {
					second := rc.AcceleratorProfiles[0]
					second.Name = "second"
					rc.AcceleratorProfiles = append(rc.AcceleratorProfiles, second)
				})
			}
			if tc.unprofiled {
				// A pool node the profile does not select.
				profile := c.runtimeConfig(context.Background()).AcceleratorProfiles[0]
				profile.NodeSelector = map[string]string{"pool": "train", "profiled": "true"}
				c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.AcceleratorProfiles[0] = profile })
			}
			id := openOn(t, c, "n1")
			if inc := step(t, c, st, id, 50); inc.State != types.StateAwaitingApproval || !strings.Contains(parkReason(t, st, id), tc.want) {
				t.Fatalf("state=%s audit=%s, want a park naming %q", inc.State, parkReason(t, st, id), tc.want)
			}
			approveRigStep(t, context.Background(), c, id)
			if inc := step(t, c, st, id, 200); inc.State != types.StateAwaitingApproval || inc.ApprovalEpoch != 2 {
				t.Fatalf("after approval, want the next approval round; got %s round %d", inc.State, inc.ApprovalEpoch)
			}
		})
	}
}

// Evidence is shown and never authorises: a qualified pair runs the same with
// every evidence row unknown or missing, and an unqualified one parks the
// same with every row healthy.
func TestEvidenceNeverAuthorises(t *testing.T) {
	broken := &evidence.Node{Capacity: map[string]int64{"nvidia.com/gpu": 8, "vpc.amazonaws.com/efa": 4}, Allocatable: map[string]int64{"nvidia.com/gpu": 0}}
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	c.platform = &evidencePlatform{nodes: map[string]*evidence.Node{"n1": broken}}
	id := openOn(t, c, "n1")
	if ev := firstEvidence(t, st, id); ev.Network.State != types.EvidenceMissing || ev.Software.State != types.EvidenceDegraded {
		t.Fatalf("fixture evidence %+v", ev)
	}
	if inc := step(t, c, st, id, 200); inc.State != types.StateResolved {
		t.Fatalf("qualified pair with bad evidence: %s, want the ladder to run as before", inc.State)
	}

	settings := autoSettings()
	settings.QualifiedProfiles = nil
	c, st, _ = autoFixture(t, recoverymode.Automatic, settings, 4)
	c.platform = &evidencePlatform{nodes: map[string]*evidence.Node{"n1": healthyEvidenceNode()}}
	id = openOn(t, c, "n1")
	if inc := step(t, c, st, id, 50); inc.State != types.StateAwaitingApproval {
		t.Fatalf("unqualified pair with healthy evidence: %s, want a park", inc.State)
	}
}

// A storage timeout, a hung job, a pending pod or a missing network resource
// is not a class any policy can bind: no incident of it opens a ladder.
func TestNonHardwareCausesNeverStartTheLadder(t *testing.T) {
	c, _, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	engine := c.runtimeConfig(context.Background()).Engine
	for _, class := range []types.ProblemClass{"storage-timeout", "hung-job", "pending-pod", "network-resource-missing"} {
		if _, ok := engine.PolicyFor(class, ""); ok {
			t.Errorf("%s selected a policy", class)
		}
	}
}

// Automatic replacement needs the fault located on this node: a shared or
// unknown location waits for a person, whatever the pair.
func TestAutomaticReplacementNeedsTheFaultOnThisNode(t *testing.T) {
	for _, loc := range []types.FaultLocation{types.LocationShared, types.LocationUnknown} {
		t.Run(string(loc), func(t *testing.T) {
			c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
			id := openOn(t, c, "n1")
			inc, err := st.GetIncident(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(types.LocationEvidence{Location: loc, Rule: "test rule"})
			c.appendEvidenceRow(context.Background(), inc, map[string]string{"fault_location": string(data)})
			if inc := step(t, c, st, id, 50); inc.State != types.StateAwaitingApproval || !strings.Contains(parkReason(t, st, id), "the fault location is "+string(loc)) {
				t.Fatalf("state=%s audit=%s, want a park naming the location", inc.State, parkReason(t, st, id))
			}
		})
	}
}

// An automatic add-first policy that parks on an unqualified pair or on a
// fault not located on this node asks the pool for nothing: no billed
// successor exists before a person decides.
func TestParkedAutomaticAddFirstRequestsNoSuccessor(t *testing.T) {
	for name, park := range map[string]func(t *testing.T, c *Controller, st *sqlite.Store, id string){
		"unqualified pair": nil,
		"shared fault": func(t *testing.T, c *Controller, st *sqlite.Store, id string) {
			inc, err := st.GetIncident(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(types.LocationEvidence{Location: types.LocationShared, Rule: "test rule"})
			c.appendEvidenceRow(context.Background(), inc, map[string]string{"fault_location": string(data)})
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			registerSuccessorAgent(t, st, 8)
			if park == nil {
				// A pool node the qualified profile does not select.
				profile := c.runtimeConfig(context.Background()).AcceleratorProfiles[0]
				profile.NodeSelector = map[string]string{"pool": "train", "profiled": "true"}
				c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.AcceleratorProfiles[0] = profile })
			}
			id := openOn(t, c, "n1")
			if park != nil {
				park(t, c, st, id)
			}
			inc := step(t, c, st, id, 50)
			if inc.State != types.StateAwaitingApproval {
				t.Fatalf("state=%s audit=%s, want a park", inc.State, parkReason(t, st, id))
			}
			// Let the reconciler run on while the incident waits.
			step(t, c, st, id, 20)
			requests, _, replaced, plain, drained := p.counts()
			if requests != 0 || replaced != 0 || plain != 0 || drained != 0 {
				t.Fatalf("requests=%d replaced=%d plain=%d drained=%d before a person decided", requests, replaced, plain, drained)
			}
			if s := mustIncident(t, st, id).Successor; s != nil && s.Phase != cloud.SuccessorPlanned {
				t.Fatalf("successor %+v, want at most a plan that changes nothing", s)
			}
		})
	}
}

func manualSignal(class types.ProblemClass, node string) types.Signal {
	sig := signal(class, node, "GPU-"+node)
	sig.Source = types.SourceManual
	sig.Evidence = map[string]string{"actor": "alice", "trigger": "manual"}
	return sig
}

// The person who triggers an incident by hand opens it; a detector's
// incident is opened by the system.
func TestManualSignalIsOpenedByItsSender(t *testing.T) {
	ctx := context.Background()
	// A detector's evidence may carry an "actor" of its own, such as an alert
	// label: only a manual signal's names who opened the incident.
	labelled := signal(types.ClassFellOffBus, "n1", "GPU-n1")
	labelled.Evidence = map[string]string{"actor": "mallory"}
	for name, sig := range map[string]types.Signal{
		"manual":                 manualSignal(types.ClassFellOffBus, "n1"),
		"detector":               signal(types.ClassFellOffBus, "n1", "GPU-n1"),
		"detector with an actor": labelled,
	} {
		t.Run(name, func(t *testing.T) {
			c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
			if err := c.ingest(ctx, sig); err != nil {
				t.Fatal(err)
			}
			opened, err := st.AuditEntries(ctx, incidentOn(t, st, "n1"), "open")
			if err != nil || len(opened) != 1 {
				t.Fatalf("open rows = %v (err %v)", opened, err)
			}
			want := map[string]string{"manual": "alice", "detector": "system", "detector with an actor": "system"}[name]
			if opened[0].Actor != want {
				t.Fatalf("opened by %q, want %q", opened[0].Actor, want)
			}
		})
	}
}

// A manual signal names the class but does not locate a fault on the node:
// an Automatic policy waits for approval, also when a detector reports the
// fault later. A detector-opened incident that a manual signal joins keeps
// its location and runs as before.
func TestManualSignalDoesNotLocateTheFault(t *testing.T) {
	ctx := context.Background()
	t.Run("manual", func(t *testing.T) {
		c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
		if err := c.ingest(ctx, manualSignal(types.ClassFellOffBus, "n1")); err != nil {
			t.Fatal(err)
		}
		id := incidentOn(t, st, "n1")
		if loc := firstEvidence(t, st, id).Location; loc.Location != types.LocationUnknown || loc.Rule != manualRule {
			t.Fatalf("location=%+v, want unknown by the manual rule", loc)
		}
		if inc := step(t, c, st, id, 50); inc.State != types.StateAwaitingApproval || !strings.Contains(parkReason(t, st, id), "the fault location is unknown (rule: "+manualRule+")") {
			t.Fatalf("state=%s audit=%s, want a park naming the manual rule", inc.State, parkReason(t, st, id))
		}
	})
	t.Run("manual then detector", func(t *testing.T) {
		c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
		if err := c.ingest(ctx, manualSignal(types.ClassFellOffBus, "n1")); err != nil {
			t.Fatal(err)
		}
		id := incidentOn(t, st, "n1")
		if err := c.ingest(ctx, signal(types.ClassFellOffBus, "n1", "GPU-n1")); err != nil {
			t.Fatal(err)
		}
		if again := incidentOn(t, st, "n1"); again != id {
			t.Fatalf("the detector signal opened %s, want it to join %s", again, id)
		}
		if inc := step(t, c, st, id, 50); inc.State != types.StateAwaitingApproval || !strings.Contains(parkReason(t, st, id), "the fault location is unknown") {
			t.Fatalf("state=%s audit=%s, want a park naming the location", inc.State, parkReason(t, st, id))
		}
	})
	t.Run("detector then manual", func(t *testing.T) {
		c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
		id := openOn(t, c, "n1")
		if err := c.ingest(ctx, manualSignal(types.ClassFellOffBus, "n1")); err != nil {
			t.Fatal(err)
		}
		if loc := firstEvidence(t, st, id).Location; loc.Location != types.LocationThisNode {
			t.Fatalf("location=%+v, want this-node", loc)
		}
		if inc := step(t, c, st, id, 50); inc.State != types.StateResolved {
			t.Fatalf("state=%s audit=%s, want RESOLVED", inc.State, parkReason(t, st, id))
		}
	})
}

func incidentOn(t *testing.T, st *sqlite.Store, node string) string {
	t.Helper()
	incidents, err := st.ListIncidents(context.Background(), store.IncidentFilter{Node: node})
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents on %s: %d, %v; want one", node, len(incidents), err)
	}
	return incidents[0].ID
}

const manualRule = "a manual signal names the class but does not locate a fault on the node"

// Each incident that joins a fault location adds a row to every other one of
// it. A decision reads the last such row, not all of them, and finds the same
// location in it as in the whole trail.
func TestDecisionsReadOneRegroupingRow(t *testing.T) {
	const nodes = 6
	c, st, _ := autoFixture(t, recoverymode.Approval, nil, nodes)
	ctx := context.Background()
	var ids []string
	for i := 1; i <= nodes; i++ {
		ids = append(ids, openOn(t, c, fmt.Sprintf("n%d", i)))
	}
	regroupings := func(trail []*types.AuditEntry) (n int) {
		for _, e := range trail {
			if e.Params["fault_location"] != "" {
				n++
			}
		}
		return n
	}
	for i, id := range ids {
		whole, err := st.AuditTrail(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		read, err := c.decisionTrail(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		later := nodes - 1 - i
		if got := regroupings(whole); got != later {
			t.Fatalf("incident %d: %d regrouping rows in the whole trail, want %d", i, got, later)
		}
		if got := regroupings(read); got != min(later, 1) || len(whole)-len(read) != later-got {
			t.Fatalf("incident %d: %d regrouping rows and %d of %d rows read", i, got, len(read), len(whole))
		}
		want, got := evidence.Latest(whole), evidence.Latest(read)
		if want == nil || len(want.Location.Members) != nodes || !reflect.DeepEqual(got, want) {
			t.Fatalf("incident %d: evidence %+v, want %+v", i, got, want)
		}
	}

	// The last row does not decode: the one before it counts.
	if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: ids[0], Time: time.Now(), FromState: types.StateOpen, ToState: types.StateOpen,
		Actor: "system", Action: EvidenceAction, Params: map[string]string{"fault_location": "{"}}); err != nil {
		t.Fatal(err)
	}
	read, err := c.decisionTrail(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := evidence.Latest(read); got == nil || len(got.Location.Members) != nodes {
		t.Fatalf("after a row that does not decode: evidence %+v", got)
	}
}
