// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// unqualifiedPairs are the ways the automatic fixture's node n1 is not a
// qualified pair, each with what its reason says after the prefix.
var unqualifiedPairs = []struct {
	name     string
	profiles []string // the policy's qualifiedProfiles; nil keeps the fixture's
	none     bool     // the policy lists no profile
	change   func(rc *RuntimeConfig)
	want     string
}{
	{name: "no profile listed", none: true,
		want: "the policy lists no profile in spec.automatic.qualifiedProfiles; list a profile qualified for this class, or approve this step manually"},
	{name: "profile not listed", profiles: []string{"other-profile"},
		want: "node profile train-h100 is not listed in the policy's spec.automatic.qualifiedProfiles for fell-off-bus; add it there if you have qualified it, or approve this step manually"},
	{name: "no profile selects the node", change: func(rc *RuntimeConfig) {
		rc.AcceleratorProfiles[0].NodeSelector = map[string]string{"pool": "train", "profiled": "true"}
	}, want: "no AcceleratorRuntimeProfile selects this node's labels; create one whose nodeSelector matches the node and list it in the policy's spec.automatic.qualifiedProfiles (see docs/playbook-authoring.md), or approve this step manually"},
	{name: "two profiles select the node", change: func(rc *RuntimeConfig) {
		second := rc.AcceleratorProfiles[0]
		second.Name = "second"
		rc.AcceleratorProfiles = append(rc.AcceleratorProfiles, second)
	}, want: "more than one AcceleratorRuntimeProfile selects this node (train-h100 and second); leave exactly one, or approve this step manually"},
}

// qualifiedLadderEngine: an automatic policy over the given ladder, the
// first book its playbook, with the cloud API restart enabled.
func qualifiedLadderEngine(t *testing.T, settings *recoverymode.Settings, books ...*playbook.Playbook) *playbook.Engine {
	t.Helper()
	m := map[string]*playbook.Playbook{}
	for _, b := range books {
		m[b.Name] = b
	}
	engine, err := playbook.NewEngine(m, []playbook.Policy{{
		Name: autoPolicy, Class: types.ClassFellOffBus, Playbook: books[0].Name, Mode: recoverymode.Automatic,
		Automatic: settings, ReplacementStrategy: recoverymode.RemoveFirst, RecycleEnabled: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

// approvalNotes are the step and what the incident asked a person, from the
// row that opened each approval round.
func approvalNotes(t *testing.T, st *sqlite.Store, id string) (steps, notes []string) {
	t.Helper()
	for _, e := range trail(t, st, id) {
		if e.ToState == types.StateAwaitingApproval && e.FromState != types.StateAwaitingApproval {
			steps, notes = append(steps, e.Action), append(notes, e.Result)
		}
	}
	return steps, notes
}

// A ladder that only restarts the node through the cloud API takes it out
// of service as a replacement does: on a node whose pair is not qualified,
// each step that needs authorisation waits for a person, with the reason.
func TestAutomaticRecycleNeedsAQualifiedPair(t *testing.T) {
	for _, tc := range unqualifiedPairs {
		t.Run(tc.name, func(t *testing.T) {
			settings := autoSettings()
			if tc.none {
				settings.QualifiedProfiles = nil
			} else if tc.profiles != nil {
				settings.QualifiedProfiles = tc.profiles
			}
			c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 4)
			c.SetEngine(qualifiedLadderEngine(t, settings, cordonDrainThen("cloud-recycle", "platform.recycle_node", "")))
			if tc.change != nil {
				c.mutateRuntimeConfig(tc.change)
			}
			id := openOn(t, c, "n1")
			want := "automatic policy " + autoPolicy + " did not authorise this step: automatic recycle is not allowed on this node — " + tc.want
			inc := step(t, c, st, id, 50)
			steps, notes := approvalNotes(t, st, id)
			if inc.State != types.StateAwaitingApproval || len(notes) != 1 || steps[0] != "drain" || notes[0] != want {
				t.Fatalf("state=%s rounds=%v %q, want the drain parked with %q%s", inc.State, steps, notes, want, dump(trail(t, st, id)))
			}
			approveRigStep(t, context.Background(), c, id)
			inc = step(t, c, st, id, 200)
			steps, notes = approvalNotes(t, st, id)
			if inc.State != types.StateAwaitingApproval || inc.ApprovalEpoch != 2 || len(notes) != 2 || steps[1] != "recycle_node" || notes[1] != want {
				t.Fatalf("after approval: state=%s round=%d rounds=%v, want the recycle parked too%s", inc.State, inc.ApprovalEpoch, steps, dump(trail(t, st, id)))
			}
		})
	}
}

// On a qualified pair the recycle-only ladder runs as before: the policy
// authorises it and nobody is asked.
func TestAutomaticRecycleRunsOnAQualifiedPair(t *testing.T) {
	c, st, notifier := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	c.SetEngine(qualifiedLadderEngine(t, autoSettings(), cordonDrainThen("cloud-recycle", "platform.recycle_node", "")))
	id := openOn(t, c, "n1")
	inc := step(t, c, st, id, 200)
	if inc.State != types.StateResolved || len(notifier.approvals) != 0 {
		t.Fatalf("state=%s approvals=%v, want RESOLVED with nobody asked%s", inc.State, notifier.approvals, dump(trail(t, st, id)))
	}
	authorised := false
	for _, e := range trail(t, st, id) {
		if e.Actor == policyActor(autoPolicy) && e.Action == policyAuthorisedAction && strings.HasSuffix(e.Result, ": recycle_node") {
			authorised = true
		}
	}
	if !authorised {
		t.Fatalf("the recycle was not authorised by the policy%s", dump(trail(t, st, id)))
	}
}

// A ladder that may replace the node gives the reasons it gave before,
// to the byte, whether the replacement is its own step or the step it
// escalates to.
func TestAutomaticReplacementReasonsAreUnchanged(t *testing.T) {
	ladders := map[string][]*playbook.Playbook{
		"replace": {cordonDrainThen("cloud-replace", "platform.replace_node", "")},
		"recycle escalating to replace": {
			cordonDrainThen("cloud-recycle", "platform.recycle_node", "cloud-replace"),
			cordonDrainThen("cloud-replace", "platform.replace_node", ""),
		},
	}
	for name, books := range ladders {
		for _, tc := range unqualifiedPairs {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				settings := autoSettings()
				if tc.none {
					settings.QualifiedProfiles = nil
				} else if tc.profiles != nil {
					settings.QualifiedProfiles = tc.profiles
				}
				c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 4)
				c.SetEngine(qualifiedLadderEngine(t, settings, books...))
				if tc.change != nil {
					c.mutateRuntimeConfig(tc.change)
				}
				id := openOn(t, c, "n1")
				want := "automatic policy " + autoPolicy + " did not authorise this step: automatic replacement is not allowed on this node — " + tc.want
				inc := step(t, c, st, id, 50)
				if steps, notes := approvalNotes(t, st, id); inc.State != types.StateAwaitingApproval || len(notes) != 1 || steps[0] != "drain" || notes[0] != want {
					t.Fatalf("state=%s rounds=%v %q, want the drain parked with %q%s", inc.State, steps, notes, want, dump(trail(t, st, id)))
				}
			})
		}
	}
}

// The cordon of a cloud interruption is no recovery: the cloud takes the
// node whatever the policy lists, so a policy with no qualified profile
// cordons it as before.
func TestInterruptionCordonNeedsNoQualifiedPair(t *testing.T) {
	settings := autoSettings()
	settings.QualifiedProfiles = nil
	c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Automatic, settings), liveLimits(), 1)
	plat.announce(spotNotice("n1", time.Time{}))
	c.pollInterruptions(context.Background())
	inc := settle(t, c, st, interruptionIncident(t, st, "n1").ID)
	if got := plat.cordoned(); len(got) != 1 || got[0] != "n1/"+inc.ID || inc.State == types.StateAwaitingApproval {
		t.Fatalf("state=%s cordons=%v, want n1 cordoned without approval%s", inc.State, got, dump(trail(t, st, inc.ID)))
	}
}

// The exception is the cordon of a cloud interruption only: the cordon of a
// repair ladder that asks for authorisation waits on an unqualified pair,
// before anything runs.
func TestRepairCordonNeedsAQualifiedPair(t *testing.T) {
	settings := autoSettings()
	settings.QualifiedProfiles = nil
	c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 4)
	book := cordonDrainThen("cloud-recycle", "platform.recycle_node", "")
	book.Steps[0].Approval = "required"
	c.SetEngine(qualifiedLadderEngine(t, settings, book))
	id := openOn(t, c, "n1")
	inc := step(t, c, st, id, 50)
	steps, notes := approvalNotes(t, st, id)
	want := "automatic policy " + autoPolicy + " did not authorise this step: automatic recycle is not allowed on this node — " + unqualifiedPairs[0].want
	if inc.State != types.StateAwaitingApproval || len(notes) != 1 || steps[0] != "cordon" || notes[0] != want {
		t.Fatalf("state=%s rounds=%v %q, want the cordon parked with %q%s", inc.State, steps, notes, want, dump(trail(t, st, id)))
	}
	for _, e := range trail(t, st, id) {
		if e.ToState == types.StateExecuting {
			t.Fatalf("a step ran before the approval%s", dump(trail(t, st, id)))
		}
	}
}

// suppliedLadders are the ladders the project ships, by where they are
// written: the file playbooks, the policy packs, the packs deploy/install.sh
// writes, the sample and the approval example. A ladder escalates within the
// place it is written.
func suppliedLadders(t *testing.T) map[string]map[string]*playbook.Playbook {
	t.Helper()
	sources := map[string]map[string]*playbook.Playbook{}
	for _, dir := range []string{"configs/playbooks", "configs/cloud-playbooks"} {
		books, err := playbook.LoadDir("../../" + dir)
		if err != nil {
			t.Fatal(err)
		}
		sources[dir] = books
	}
	for _, file := range []string{
		"config/policies/playbooks.yaml",
		"config/cloud-policies/playbooks.yaml",
		"config/samples/kubeneuron_v1alpha1_gpuplaybook.yaml",
		"examples/approval/try-approval.yaml",
	} {
		raw, err := os.ReadFile("../../" + file)
		if err != nil {
			t.Fatal(err)
		}
		sources[file] = gpuPlaybooks(t, file, string(raw))
	}
	// install.sh writes each pack from a heredoc, under the installation's
	// name, kubeneuron by default.
	raw, err := os.ReadFile("../../deploy/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(string(raw), "$NAME", "kubeneuron")
	read := 0
	for i, heredoc := range regexp.MustCompile(`(?ms)^\s*cat\b[^\n]*<<EOF\n(.*?)^EOF$`).FindAllStringSubmatch(script, -1) {
		if books := gpuPlaybooks(t, "deploy/install.sh", heredoc[1]); len(books) > 0 {
			sources[fmt.Sprintf("deploy/install.sh heredoc %d", i+1)] = books
			read += len(books)
		}
	}
	if want := len(gpuPlaybookKind.FindAllString(script, -1)); read != want || want == 0 {
		t.Fatalf("read %d GPUPlaybooks from deploy/install.sh, which writes %d", read, want)
	}
	for where, books := range sources {
		if len(books) == 0 {
			t.Fatalf("%s: no playbook read", where)
		}
	}
	return sources
}

var gpuPlaybookKind = regexp.MustCompile(`(?m)^kind: GPUPlaybook$`)

// gpuPlaybooks reads the GPUPlaybooks in text as far as the gate reads them:
// each step's action and approval, and the escalation, mapped as the operator
// compiles them for the controller.
func gpuPlaybooks(t *testing.T, file, text string) map[string]*playbook.Playbook {
	t.Helper()
	books := map[string]*playbook.Playbook{}
	for _, doc := range regexp.MustCompile(`(?m)^---\s*$`).Split(text, -1) {
		if !gpuPlaybookKind.MatchString(doc) {
			continue
		}
		var in kubeneuronv1alpha1.GPUPlaybook
		if err := yaml.UnmarshalStrict([]byte(doc), &in); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		book := &playbook.Playbook{Name: in.Name, Target: "gpu"}
		if in.Spec.Target == kubeneuronv1alpha1.PlaybookTargetNode {
			book.Target = "node"
		}
		for _, s := range in.Spec.Steps {
			def, ok := action.ByPlaybookAction(s.Action)
			if !ok {
				t.Fatalf("%s: playbook %s, step %s: unknown action %s", file, in.Name, s.Name, s.Action)
			}
			approval := "none"
			if s.Approval == kubeneuronv1alpha1.ApprovalRequired {
				approval = "required"
			}
			book.Steps = append(book.Steps, playbook.Step{Name: s.Name, Action: def.Wire, Approval: approval})
		}
		if in.Spec.OnFailure != nil {
			book.OnFailure.EscalateTo = in.Spec.OnFailure.PlaybookRef
		}
		books[book.Name] = book
	}
	return books
}

// Which ladders the gate holds on a node whose pair is not qualified, before
// this change and now: every ladder the project ships, and two that only
// restart the node through the cloud API. Before, the gate held a ladder only
// when its chain replaced the node; now it holds every ladder that takes the
// node out of service, except the cordon of a cloud interruption. No shipped
// ladder changes, as cloud-recycle escalates to cloud-replace; the
// recycle-only ladders do. A ladder behaves the same wherever it is written.
func TestQualifiedPairGateOverTheSuppliedLadders(t *testing.T) {
	sources := suppliedLadders(t)
	asks := cordonDrainThen("recycle-only-cordon-asks", "platform.recycle_node", "")
	asks.Steps[0].Approval = "required"
	sources["this test"] = map[string]*playbook.Playbook{
		"recycle-only": cordonDrainThen("recycle-only", "platform.recycle_node", ""),
		asks.Name:      asks,
	}

	const held, free, rejected = "held", "not held", "no Automatic policy can use it"
	ladders := map[string]struct{ before, now string }{
		"cloud-replace":                 {held, held},
		"cloud-recycle":                 {held, held},
		"cloud-interruption":            {free, free},
		"observe-suspect":               {free, free},
		"drain-and-reset":               {rejected, rejected},
		"driver-reinstall":              {rejected, rejected},
		"fell-off-bus":                  {rejected, rejected},
		"gpu-reset":                     {rejected, rejected},
		"reboot":                        {rejected, rejected},
		"reset-when-idle":               {rejected, rejected},
		"rma":                           {rejected, rejected},
		"workload-restart":              {rejected, rejected},
		"kubeneuron-cloud-replace":      {held, held},
		"kubeneuron-cloud-recycle":      {held, held},
		"kubeneuron-cloud-interruption": {free, free},
		"kubeneuron-cloud-observe":      {free, free},
		"kubeneuron-observe":            {free, free},
		"kubeneuron-drain-and-reset":    {rejected, rejected},
		"kubeneuron-gpu-reset":          {rejected, rejected},
		"kubeneuron-reboot":             {rejected, rejected},
		"kubeneuron-reset-when-idle":    {rejected, rejected},
		"kubeneuron-rma":                {rejected, rejected},
		"kubeneuron-workload-restart":   {rejected, rejected},
		"observe-gpu":                   {free, free},
		"try-approval":                  {free, free},
		"recycle-only":                  {free, held},
		"recycle-only-cordon-asks":      {free, held},
	}
	ctx := context.Background()
	shipped := map[string]bool{}
	for _, where := range slices.Sorted(maps.Keys(sources)) {
		books := sources[where]
		for _, name := range slices.Sorted(maps.Keys(books)) {
			want, ok := ladders[name]
			if !ok {
				t.Errorf("%s: ladder %s is not in the table", where, name)
				continue
			}
			shipped[name] = true
			t.Run(where+" "+name, func(t *testing.T) {
				settings := autoSettings()
				settings.QualifiedProfiles = nil
				c, _, _ := autoFixture(t, recoverymode.Automatic, settings, 4)
				// The interruption ladders serve the cloud-interruption class.
				class := types.ClassFellOffBus
				if strings.HasSuffix(name, "cloud-interruption") {
					class = types.ClassCloudInterruption
				}
				engine, err := playbook.NewEngine(books, []playbook.Policy{{
					Name: autoPolicy, Class: class, Playbook: name, Mode: recoverymode.Automatic,
					Automatic: settings, ReplacementStrategy: recoverymode.RemoveFirst, RecycleEnabled: true,
				}})
				if err != nil {
					if want.now != rejected || !strings.Contains(err.Error(), "cannot use node-level action") {
						t.Fatalf("an Automatic policy cannot use %s: %v", name, err)
					}
					return
				}
				if want.now == rejected {
					t.Fatalf("an Automatic policy can use %s, want it refused", name)
				}
				c.SetEngine(engine)
				pol, ok := engine.PolicyFor(class, "")
				if !ok {
					t.Fatal("no policy for the class")
				}
				now, replaces := free, false
				walked := map[string]bool{}
				for at := name; at != "" && !walked[at]; {
					walked[at] = true
					book, ok := engine.Playbook(at)
					if !ok {
						t.Fatalf("%s escalates to %s, which is not written beside it", name, at)
					}
					inc := &types.Incident{ID: "inc-" + name, Class: class, Playbook: at, Target: types.Target{Node: "n1"}}
					replaces = replaces || c.cloudRecoveryPath(ctx, at).replace
					for i := range book.Steps {
						step := &book.Steps[i]
						if !c.stepNeedsApproval(ctx, inc, step) {
							continue
						}
						if verdict, reason := c.authorizeByPolicy(ctx, inc, step, pol, &readinessCheck{}); verdict == policyPark && strings.Contains(reason, " is not allowed on this node — ") {
							now = held
						}
					}
					at = book.OnFailure.EscalateTo
				}
				// The gate this release replaces held only a ladder whose chain
				// replaced the node.
				before := free
				if now == held && replaces {
					before = held
				}
				if now != want.now || before != want.before {
					t.Fatalf("before %s, now %s; want before %s, now %s", before, now, want.before, want.now)
				}
			})
		}
	}
	for name := range ladders {
		if !shipped[name] {
			t.Errorf("the table lists %s, which nothing here writes", name)
		}
	}
}
