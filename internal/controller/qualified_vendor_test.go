// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// awsNodeProfile is a profile for vendor aws that selects the pool nodes by
// their labels alone, as a profile for an EKS node group does.
const awsNodeProfile = "trn-pool"

// awsPairFixture: an automatic policy over a cloud replacement ladder for the
// accelerator-fault class, remove-first, listing the given profiles, with one
// profile for vendor aws on the pool nodes.
func awsPairFixture(t *testing.T, qualified []string) (*Controller, *sqlite.Store, *recordingNotifier, func(node string) string) {
	t.Helper()
	settings := autoSettings()
	settings.QualifiedProfiles = qualified
	c, st, notifier := autoFixture(t, recoverymode.Automatic, settings, 4)
	book := cordonDrainThen("cloud-replace", "platform.replace_node", "")
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, []playbook.Policy{{
		Name: autoPolicy, Class: types.ClassAcceleratorFault, Playbook: book.Name, Mode: recoverymode.Automatic,
		Automatic: settings, ReplacementStrategy: recoverymode.RemoveFirst,
	}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	profile := testNVIDIAResetProfile()
	profile.Name, profile.Vendor = awsNodeProfile, types.AcceleratorVendorAWS
	profile.NodeSelector = map[string]string{"pool": "train"}
	profile.AllowedActions = nodeStepActions()
	if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{profile}); err != nil {
		t.Fatal(err)
	}
	// The node's health profile reports the fault: the signal names no
	// vendor, so the incident has none.
	open := func(node string) string {
		t.Helper()
		ctx := context.Background()
		sig := signal(types.ClassAcceleratorFault, node, "")
		sig.Source = types.SourceNodeHealth
		sig.Evidence = map[string]string{"condition": "NeuronHealthy"}
		sig.ObservedAt = time.Now()
		if err := c.ingest(ctx, sig); err != nil {
			t.Fatal(err)
		}
		incidents, err := st.ListIncidents(ctx, store.IncidentFilter{Node: node})
		if err != nil || len(incidents) != 1 {
			t.Fatalf("incidents on %s: %d, %v; want one", node, len(incidents), err)
		}
		inc := incidents[0]
		id := inc.ID
		if inc.Vendor != "" || inc.Class != types.ClassAcceleratorFault {
			t.Fatalf("incident vendor=%q class=%s, want no vendor and accelerator-fault", inc.Vendor, inc.Class)
		}
		return id
	}
	return c, st, notifier, open
}

// An incident that names no vendor, on a node one profile for vendor aws
// selects by its labels: when the policy lists that profile, the pair is
// qualified and the replacement runs with nobody asked.
func TestAutomaticReplacementQualifiesAnAWSProfileForAnIncidentWithoutVendor(t *testing.T) {
	c, st, notifier, open := awsPairFixture(t, []string{awsNodeProfile})
	id := open("n1")
	inc := step(t, c, st, id, 200)
	if inc.State != types.StateResolved || len(notifier.approvals) != 0 {
		t.Fatalf("state=%s approvals=%v, want RESOLVED with nobody asked%s", inc.State, notifier.approvals, dump(trail(t, st, id)))
	}
	authorised := map[string]bool{}
	for _, e := range trail(t, st, id) {
		if e.Actor == policyActor(autoPolicy) && e.Action == policyAuthorisedAction {
			authorised[e.Result[strings.LastIndex(e.Result, ": ")+2:]] = true
		}
	}
	if !authorised["replace_node"] {
		t.Fatalf("the replacement was not authorised by the policy: %v%s", authorised, dump(trail(t, st, id)))
	}
}

// The same incident, when the policy does not list the profile: the step
// waits for a person, with the reason naming the profile.
func TestAutomaticReplacementWaitsWhenTheAWSProfileIsNotListed(t *testing.T) {
	c, st, notifier, open := awsPairFixture(t, []string{"other-profile"})
	id := open("n1")
	inc := step(t, c, st, id, 50)
	want := "automatic policy " + autoPolicy + " did not authorise this step: automatic replacement is not allowed on this node — " +
		"node profile " + awsNodeProfile + " is not listed in the policy's spec.automatic.qualifiedProfiles for accelerator-fault; add it there if you have qualified it, or approve this step manually"
	var notes []string
	for _, e := range trail(t, st, id) {
		if e.ToState == types.StateAwaitingApproval && e.FromState != types.StateAwaitingApproval {
			notes = append(notes, e.Result)
		}
	}
	if inc.State != types.StateAwaitingApproval || len(notes) != 1 || notes[0] != want || len(notifier.approvals) == 0 {
		t.Fatalf("state=%s notes=%q approvals=%v, want the step waiting with %q%s", inc.State, notes, notifier.approvals, want, dump(trail(t, st, id)))
	}
}
