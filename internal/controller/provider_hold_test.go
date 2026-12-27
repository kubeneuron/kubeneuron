// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var (
	holdPin         = cloud.NodeIdentity{Node: "node-a", NodeUID: "uid", ProviderID: "aws:///zone/i-1", InstanceID: "i-1", BootID: "boot"}
	unconfirmedHold = &cloud.RecoveryHold{Code: cloud.HoldUnconfirmed,
		Reason: "KubeNeuron could not confirm that EKS is not repairing the node's EKS node group: EKS, Auto Scaling or EC2 did not confirm the node's group and state.",
		Action: "KubeNeuron checks again in about a minute, or later when checks for other incidents come first."}
	readFailedHold = &cloud.RecoveryHold{Code: cloud.HoldReadFailed,
		Reason: "KubeNeuron could not read node group gpu-a: eks:DescribeNodegroup failed.",
		Action: "KubeNeuron tries again in about a minute, or later when checks for other incidents come first."}
	poolUpdateHold = &cloud.RecoveryHold{Code: cloud.HoldUpdateRunning,
		Reason: "An EKS update of node group gpu-a is unfinished.",
		Action: "KubeNeuron checks again in about a minute, or later when checks for other incidents come first."}
	poolChangedHold = &cloud.RecoveryHold{Code: cloud.HoldRecentChange,
		Reason: "Node group gpu-a changed less than 30 minutes ago.",
		Action: "KubeNeuron checks again at 2026-11-30T12:00:00Z."}
)

func holdingEligibility(p *changingEligibilityPlatform, hold *cloud.RecoveryHold) {
	p.verdict, p.err = cloud.RecoveryEligibility{Identity: holdPin, Mode: cloud.RepairUnknown, Reason: hold.Message()}, hold
}

func allowingEligibility(p *changingEligibilityPlatform) {
	p.verdict, p.err = cloud.RecoveryEligibility{Identity: holdPin, Mode: cloud.RepairOff, ReplaceAllowed: true}, nil
}

// recheck checks inc's hold as the controller does a minute after the last
// check.
func recheck(t *testing.T, c *Controller, inc *types.Incident, step *playbook.Step) bool {
	t.Helper()
	if entry := c.cloudAssessments[inc.ID]; entry != nil {
		entry.at = time.Now().Add(-time.Minute)
	}
	held, _, err := c.holdUnavailableCloudRecovery(context.Background(), inc, step)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

// providerRows is the provider hold part of an incident's audit.
func providerRows(t *testing.T, st interface {
	AuditTrail(context.Context, string) ([]*types.AuditEntry, error)
}, id string) []*types.AuditEntry {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var rows []*types.AuditEntry
	for _, e := range trail {
		if strings.HasPrefix(e.Action, "provider-recovery-") {
			rows = append(rows, e)
		}
	}
	return rows
}

func rowActions(rows []*types.AuditEntry) string {
	actions := make([]string, len(rows))
	for i, e := range rows {
		actions[i] = e.Action
	}
	return strings.Join(actions, ",")
}

func (r *recordingNotifier) counts() (events, approvals int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events), len(r.approvals)
}

func (r *recordingNotifier) event(i int) notify.NotifyEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.events[i]
}

// flakyHoldNotifier fails its first fail notifications, as a full queue does.
type flakyHoldNotifier struct {
	recordingNotifier
	fail int
}

func (n *flakyHoldNotifier) Notify(ctx context.Context, ev notify.NotifyEvent) error {
	n.mu.Lock()
	if n.fail > 0 {
		n.fail--
		n.mu.Unlock()
		return errors.New("notification queue full")
	}
	n.mu.Unlock()
	return n.recordingNotifier.Notify(ctx, ev)
}

// outOfServicePlatform records each call that takes its node out of service.
type outOfServicePlatform struct {
	*changingEligibilityPlatform
	mu    sync.Mutex
	calls []string
}

func (p *outOfServicePlatform) CordonForOwner(_ context.Context, node, _, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, "cordon "+node)
	return nil
}

func (p *outOfServicePlatform) Drain(_ context.Context, node string, _ platform.DrainOptions) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, "drain "+node)
	return nil
}

func (p *outOfServicePlatform) taken() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

// cordoned waits for the step started in the background to cordon the node.
func (p *outOfServicePlatform) cordoned(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(p.taken()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if taken := p.taken(); len(taken) == 0 || taken[0] != "cordon node-a" {
		t.Fatalf("calls=%v", taken)
	}
}

func TestProviderHoldFromAudit(t *testing.T) {
	unavailable := func(reason, code string) *types.AuditEntry {
		return &types.AuditEntry{Action: providerRecoveryUnavailable, Result: reason, Params: map[string]string{"code": code}}
	}
	available := &types.AuditEntry{Action: providerRecoveryAvailable}
	told := func(code string) *types.AuditEntry {
		return &types.AuditEntry{Action: providerRecoveryNotified, Params: map[string]string{"code": code}}
	}
	withdrawn := func(round, channel string) *types.AuditEntry {
		return &types.AuditEntry{Action: withdrawnAction, Result: "withdrawn " + round, Params: map[string]string{approvalRoundParam: round, "channel": channel}}
	}
	other := &types.AuditEntry{Action: "cordon"}
	for _, tc := range []struct {
		name      string
		trail     []*types.AuditEntry
		reason    string // "" when not held
		notified  []string
		round     int
		withdrawn string
	}{
		{name: "no rows"},
		{name: "other rows", trail: []*types.AuditEntry{other}},
		{name: "entered", trail: []*types.AuditEntry{other, unavailable("a", "x")}, reason: "a"},
		{name: "told", trail: []*types.AuditEntry{unavailable("a", "x"), told("x"), other}, reason: "a", notified: []string{"x"}},
		{name: "left", trail: []*types.AuditEntry{unavailable("a", "x"), told("x"), available}, notified: []string{"x"}},
		{name: "entered again for another code", trail: []*types.AuditEntry{unavailable("a", "x"), told("x"), available, unavailable("b", "y"), told("y")},
			reason: "b", notified: []string{"x", "y"}},
		{name: "round withdrawn, not told", trail: []*types.AuditEntry{unavailable("a", "x"), withdrawn("2", types.ApprovalChannelProviderUnavailable)},
			reason: "a", round: 2, withdrawn: "withdrawn 2"},
		{name: "round withdrawn and told", trail: []*types.AuditEntry{unavailable("a", "x"), withdrawn("2", types.ApprovalChannelProviderUnavailable), told("x")},
			reason: "a", notified: []string{"x"}, round: 2},
		{name: "an earlier round", trail: []*types.AuditEntry{unavailable("a", "x"), withdrawn("1", types.ApprovalChannelProviderUnavailable)}, reason: "a"},
		{name: "another channel's withdrawal", trail: []*types.AuditEntry{unavailable("a", "x"), withdrawn("2", types.ApprovalChannelResetUnavailable)}, reason: "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := providerHoldFromAudit(tc.trail, 2)
			var notified []string
			for _, code := range []string{"x", "y"} {
				if s.notified[code] {
					notified = append(notified, code)
				}
			}
			if s.held() != (tc.reason != "") || (s.held() && s.last.Result != tc.reason) || !reflect.DeepEqual(notified, tc.notified) ||
				s.round != tc.round || s.withdrawn != tc.withdrawn {
				t.Fatalf("hold=%+v last=%+v", s, s.last)
			}
		})
	}
}

// The channels are told about an incident waiting for its provider once
// for each reason code over the incident's life: when it enters the hold,
// not on the check a minute later, and not when it enters the hold again for
// a code they were told about. A reason that ends without a person, such as
// an update of the pool, is told to no one. The notification gives the
// reason code and what to do, never the provider's text.
func TestProviderHoldTellsEachCodeOnce(t *testing.T) {
	p := &changingEligibilityPlatform{}
	c, st := stackTestController(t, p)
	notifier := &recordingNotifier{}
	c.notifier = notifier
	ctx := context.Background()
	inc := &types.Incident{ID: "waits", State: types.StateEvaluating, Target: types.Target{Node: "node-a"}, CloudIdentity: &holdPin}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	step := &playbook.Step{Action: "platform.replace_node"}
	check := func(want bool, events int) {
		t.Helper()
		if held := recheck(t, c, inc, step); held != want {
			t.Fatalf("held=%v", held)
		}
		if got, _ := notifier.counts(); got != events {
			t.Fatalf("notifications=%d, want %d", got, events)
		}
	}
	holdingEligibility(p, unconfirmedHold)
	check(true, 1)
	check(true, 1) // the second check sends nothing
	holdingEligibility(p, readFailedHold)
	check(true, 2)
	allowingEligibility(p)
	check(false, 2)
	holdingEligibility(p, unconfirmedHold)
	check(true, 2) // entered again, for a code the channels were told about
	holdingEligibility(p, poolUpdateHold)
	check(true, 2)
	p.verdict, p.err = cloud.RecoveryEligibility{Identity: holdPin, Mode: cloud.RepairOn, Reason: "EKS node auto repair is enabled for node group gpu-a."}, nil
	check(true, 3)
	check(true, 3)

	rows := providerRows(t, st, inc.ID)
	want := []string{
		providerRecoveryUnavailable + " " + cloud.HoldUnconfirmed, providerRecoveryNotified + " " + cloud.HoldUnconfirmed,
		providerRecoveryUnavailable + " " + cloud.HoldReadFailed, providerRecoveryNotified + " " + cloud.HoldReadFailed,
		providerRecoveryAvailable + " ",
		providerRecoveryUnavailable + " " + cloud.HoldUnconfirmed,
		providerRecoveryUnavailable + " " + cloud.HoldUpdateRunning,
		providerRecoveryUnavailable + " " + cloud.HoldNativeRepair, providerRecoveryNotified + " " + cloud.HoldNativeRepair,
	}
	var got []string
	for _, row := range rows {
		got = append(got, row.Action+" "+row.Params["code"])
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("audit:\n%q\nwant:\n%q", got, want)
	}
	if rows[0].Result != unconfirmedHold.Message() {
		t.Fatalf("reason=%q", rows[0].Result)
	}
	for i, want := range []struct {
		kind notify.EventKind
		text string
	}{
		{notify.EventNeedsHuman, "Incident waits on node node-a waits: the cloud provider cannot confirm the node's group (reason code repair-unconfirmed). " +
			"Recover the node yourself, or close the incident with kubeneuronctl resolve waits"},
		{notify.EventActionTaken, "Incident waits on node node-a waits: KubeNeuron could not read the node's group or its own permissions from the cloud provider (reason code read-failed). " +
			"KubeNeuron checks again in about a minute, or later when checks for other incidents come first. If this lasts, check the controller's access to the provider's API; to see what failed, run kubeneuronctl incidents show waits"},
		{notify.EventActionTaken, "Incident waits on node node-a waits: the node pool has the cloud provider's own repair on, and KubeNeuron leaves the node to it (reason code native-repair-on). " +
			"Nothing to do. To have only one of the two repair this pool, turn the other off (see docs/install.md)."},
	} {
		ev := notifier.event(i)
		if ev.Kind != want.kind || ev.Message != want.text || ev.Incident == nil || ev.Incident.ID != inc.ID {
			t.Fatalf("notification %d: %s %q\nwant: %s %q", i, ev.Kind, ev.Message, want.kind, want.text)
		}
		// The channels get the reason code, not the provider's text.
		for _, detail := range []string{"EKS", "gpu-a", "i-1", "DescribeNodegroup"} {
			if strings.Contains(ev.Message, detail) {
				t.Fatalf("notification %d carries %q: %q", i, detail, ev.Message)
			}
		}
	}
	if _, approvals := notifier.counts(); approvals != 0 {
		t.Fatalf("approval requests: %d", approvals)
	}
}

// The channels are told about a code once also across a restart or a change
// of leader: the controller that checks the hold next reads the incident's
// audit once, when it first sees the hold, not on every check.
func TestProviderHoldIsNotToldAgainAfterARestart(t *testing.T) {
	p := &changingEligibilityPlatform{}
	holdingEligibility(p, unconfirmedHold)
	c, st := stackTestController(t, p)
	notifier := &recordingNotifier{}
	c.notifier = notifier
	ctx := context.Background()
	inc := &types.Incident{ID: "restart", State: types.StateEvaluating, Target: types.Target{Node: "node-a"}, CloudIdentity: &holdPin}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	step := &playbook.Step{Action: "platform.replace_node"}
	if !recheck(t, c, inc, step) {
		t.Fatal("not held")
	}
	restarted := New(st, nil, nil, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 2}),
		nil, p, &hostActuator{output: "GPU 0 released"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	restarted.notifier = notifier
	counted := &countedCloudAuditStore{Store: st}
	restarted.store = counted
	for range 3 {
		if !recheck(t, restarted, inc, step) {
			t.Fatal("not held after the restart")
		}
	}
	if events, _ := notifier.counts(); events != 1 || counted.reads != 1 {
		t.Fatalf("notifications=%d audit reads=%d", events, counted.reads)
	}
	if got := rowActions(providerRows(t, st, inc.ID)); got != providerRecoveryUnavailable+","+providerRecoveryNotified {
		t.Fatalf("audit=%s", got)
	}
	// A code the channels were not told about is told, from what the
	// restarted controller read.
	holdingEligibility(p, readFailedHold)
	recheck(t, restarted, inc, step)
	if events, _ := notifier.counts(); events != 2 || counted.reads != 1 {
		t.Fatalf("notifications=%d audit reads=%d", events, counted.reads)
	}
}

// A notification the channels did not take is stored, so it counts as told
// and the checks do not send it again: the sweep sends it again until the
// channels take it, and not after.
func TestProviderHoldNotificationSentAgainUntilTaken(t *testing.T) {
	p := &changingEligibilityPlatform{}
	c, st := stackTestController(t, p)
	notifier := &flakyHoldNotifier{fail: 1}
	c.notifier = notifier
	ctx := context.Background()
	inc := &types.Incident{ID: "retry", State: types.StateEvaluating, Target: types.Target{Node: "node-a"}, CloudIdentity: &holdPin}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	step := &playbook.Step{Action: "platform.replace_node"}
	holdingEligibility(p, unconfirmedHold)
	want := providerRecoveryUnavailable + "," + providerRecoveryNotified
	for i := range 3 {
		if !recheck(t, c, inc, step) {
			t.Fatalf("check %d: not held", i)
		}
		if got := rowActions(providerRows(t, st, inc.ID)); got != want {
			t.Fatalf("check %d: audit=%s", i, got)
		}
	}
	if events, _ := notifier.counts(); events != 0 {
		t.Fatalf("notifications before the sweep=%d, want 0", events)
	}
	for range 2 {
		makeDue(c)
		c.sweepPendingNotices(ctx)
	}
	if events, _ := notifier.counts(); events != 1 {
		t.Fatalf("notifications=%d, want 1", events)
	}
	if waiting, err := st.ListPendingNotices(ctx); err != nil || len(waiting) != 0 {
		t.Fatalf("waiting after the channels took it = %d, %v", len(waiting), err)
	}
}

// A simulated incident (DryRun) waits for its provider as a live one does,
// with the same audit row and status line, but the channels are not told:
// nobody is paged for a step that would not have run.
func TestASimulatedIncidentWaitsWithoutTellingTheChannels(t *testing.T) {
	p := &changingEligibilityPlatform{}
	c, st := stackTestController(t, p)
	notifier := &recordingNotifier{}
	c.notifier = notifier
	ctx := context.Background()
	inc := &types.Incident{ID: "simulated", State: types.StateEvaluating, Target: types.Target{Node: "node-a"}, CloudIdentity: &holdPin, DryRun: true}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	step := &playbook.Step{Action: "platform.replace_node"}
	holdingEligibility(p, unconfirmedHold)
	for range 2 {
		if !recheck(t, c, inc, step) {
			t.Fatal("not held")
		}
	}
	if events, _ := notifier.counts(); events != 0 {
		t.Fatalf("notifications=%d", events)
	}
	if got := rowActions(providerRows(t, st, inc.ID)); got != providerRecoveryUnavailable {
		t.Fatalf("audit=%s", got)
	}
	if lines := c.ProviderHolds(ctx); len(lines) != 1 || !reflect.DeepEqual(lines[0].Incidents, []string{inc.ID}) ||
		!reflect.DeepEqual(lines[0].Codes, []string{cloud.HoldUnconfirmed}) {
		t.Fatalf("lines=%+v", lines)
	}
}

func admissionFixture(t *testing.T, approval string) (*Controller, *outOfServicePlatform, *recordingNotifier, *types.Incident, func(int), func() *types.Incident) {
	t.Helper()
	p := &outOfServicePlatform{changingEligibilityPlatform: &changingEligibilityPlatform{}}
	holdingEligibility(p.changingEligibilityPlatform, unconfirmedHold)
	c, st := stackTestController(t, p)
	notifier := &recordingNotifier{}
	c.notifier = notifier
	ctx := context.Background()
	cordon := playbook.Step{Name: "cordon", Action: "platform.cordon", Approval: approval}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{
		"drain": {Name: "drain", Steps: []playbook.Step{cordon, {Name: "drain", Action: "platform.drain"}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	inc := &types.Incident{ID: "admission", Playbook: "drain", State: types.StateEvaluating, Target: types.Target{Node: "node-a"}, CloudIdentity: &holdPin}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	current := func() *types.Incident {
		t.Helper()
		got, err := st.GetIncident(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// walk runs the incident's step as the reconcile loop does, a minute
	// apart.
	walk := func(times int) {
		t.Helper()
		for range times {
			if entry := c.cloudAssessments[inc.ID]; entry != nil {
				entry.at = time.Now().Add(-time.Minute)
			}
			if err := c.authorizeAndStartStep(ctx, current(), &cordon); err != nil {
				t.Fatal(err)
			}
		}
	}
	return c, p, notifier, inc, walk, current
}

// On a node the provider cannot confirm, a ladder without a cloud step waits
// before its cordon as a ladder with one does: no approval is asked for a
// step that would not run after it, the incident gives the reason once, and
// the channels are told once. Once the provider confirms the node, the step
// goes on: the approval is asked, or the cordon runs.
func TestApprovalIsNotRequestedForACordonTheProviderHolds(t *testing.T) {
	for _, approval := range []string{"required", ""} {
		t.Run("approval="+approval, func(t *testing.T) {
			c, p, notifier, inc, walk, current := admissionFixture(t, approval)
			walk(3)
			time.Sleep(100 * time.Millisecond) // a started step would run in the background
			if taken := p.taken(); len(taken) != 0 {
				t.Fatalf("node taken out of service: %v", taken)
			}
			if got := current(); got.State != types.StateEvaluating || got.StepIndex != 0 || got.ApprovalEpoch != 0 {
				t.Fatalf("incident moved: state=%s step=%d round=%d", got.State, got.StepIndex, got.ApprovalEpoch)
			}
			if events, approvals := notifier.counts(); events != 1 || approvals != 0 {
				t.Fatalf("notifications=%d approval requests=%d", events, approvals)
			}
			rows := providerRows(t, c.store, inc.ID)
			if rowActions(rows) != providerRecoveryUnavailable+","+providerRecoveryNotified ||
				rows[0].Result != unconfirmedHold.Message() || rows[0].Params["code"] != cloud.HoldUnconfirmed {
				t.Fatalf("audit=%s first=%+v", rowActions(rows), rows[0])
			}
			trail, err := c.store.AuditTrail(context.Background(), inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if recovery := types.RecoveryAvailabilityFromAudit(trail); recovery == nil || recovery.Source != "provider" || recovery.Status != "unavailable" || recovery.Reason != unconfirmedHold.Message() {
				t.Fatalf("incidents show reads %+v", recovery)
			}

			allowingEligibility(p.changingEligibilityPlatform)
			walk(1)
			if approval != "" {
				if got, _ := notifier.counts(); current().State != types.StateAwaitingApproval || got != 1 {
					t.Fatalf("after the provider confirmed: state=%s notifications=%d", current().State, got)
				}
				if _, approvals := notifier.counts(); approvals != 1 {
					t.Fatalf("approval requests=%d, want 1", approvals)
				}
			} else {
				p.cordoned(t)
			}
			if got := rowActions(providerRows(t, c.store, inc.ID)); got != providerRecoveryUnavailable+","+providerRecoveryNotified+","+providerRecoveryAvailable {
				t.Fatalf("audit=%s", got)
			}
		})
	}
}

// The cordon of a ladder without a cloud step on a node not matched to its
// cloud instance does not wait for the provider, as before: the provider is
// not asked.
func TestTheCordonOfAnUnmatchedNodeDoesNotWaitForTheProvider(t *testing.T) {
	c, p, _, inc, _, current := admissionFixture(t, "required")
	unmatched := current()
	unmatched.CloudIdentity = nil
	if held, _, err := c.holdUnavailableCloudRecovery(context.Background(), unmatched, &playbook.Step{Name: "cordon", Action: "platform.cordon"}); held || err != nil || p.changingEligibilityPlatform.calls != 0 {
		t.Fatalf("held=%v err=%v provider calls=%d", held, err, p.changingEligibilityPlatform.calls)
	}
	if rows := providerRows(t, c.store, inc.ID); len(rows) != 0 {
		t.Fatalf("audit=%s", rowActions(rows))
	}
}

// An incident that already waits for approval of such a step, as one asked
// before an upgrade, has its round withdrawn with the reason when the
// provider holds the step for a person: a person's later approve is not
// recorded and says why. Once the provider confirms the node, a new round
// is asked.
func TestAnOpenRoundIsWithdrawnWhileTheProviderHoldsItsStep(t *testing.T) {
	ctx := context.Background()
	c, p, notifier, inc, walk, current := admissionFixture(t, "required")
	allowingEligibility(p.changingEligibilityPlatform)
	walk(1)
	if got := current(); got.State != types.StateAwaitingApproval || got.ApprovalEpoch != 1 {
		t.Fatalf("not parked: state=%s round=%d", got.State, got.ApprovalEpoch)
	}
	holdingEligibility(p.changingEligibilityPlatform, unconfirmedHold)
	walk(3)
	got := current()
	if got.State != types.StateAwaitingApproval || got.ApprovalEpoch != 1 {
		t.Fatalf("incident moved: state=%s round=%d", got.State, got.ApprovalEpoch)
	}
	decision, err := c.store.FirstApprovalDecision(ctx, inc.ID, 1)
	if err != nil || decision.Decision != types.ApprovalWithdrawn || decision.Channel != types.ApprovalChannelProviderUnavailable || decision.Actor != "system" {
		t.Fatalf("decision=%+v err=%v", decision, err)
	}
	if _, _, err := c.PendingApproval(ctx, got, decision.Decision); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the withdrawn round still asks: %v", err)
	}
	if events, approvals := notifier.counts(); events != 1 || approvals != 1 {
		t.Fatalf("notifications=%d approval requests=%d", events, approvals)
	}
	want := "Incident admission on node node-a waits: the cloud provider cannot confirm the node's group (reason code repair-unconfirmed). " +
		"The approval request for step cordon is withdrawn: the step cannot run while the incident waits. " +
		"You do not need to answer it; when the step can run, a new request follows if it still needs approval. " +
		"Recover the node yourself, or close the incident with kubeneuronctl resolve admission"
	if ev := notifier.event(0); ev.Kind != notify.EventNeedsHuman || ev.Message != want {
		t.Fatalf("notification: %s %q\nwant %q", ev.Kind, ev.Message, want)
	}
	withdrawals := 0
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range trail {
		if e.Action == withdrawnAction {
			withdrawals++
			if e.Params[approvalRoundParam] != "1" || e.Params["channel"] != types.ApprovalChannelProviderUnavailable || !strings.HasPrefix(e.Result, "The approval request for step cordon is withdrawn") {
				t.Fatalf("withdrawal row %+v", e)
			}
		}
	}
	if withdrawals != 1 {
		t.Fatalf("withdrawal rows=%d", withdrawals)
	}
	var decided approval.AlreadyDecided
	if err := c.DecideApproval(ctx, inc.ID, "operator", "cli", types.ApprovalApproved, 1, "", ""); !errors.As(err, &decided) ||
		!strings.Contains(err.Error(), "the step cannot run while the incident waits for its cloud provider") {
		t.Fatalf("approve after the withdrawal: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if taken := p.taken(); len(taken) != 0 {
		t.Fatalf("node taken out of service: %v", taken)
	}

	allowingEligibility(p.changingEligibilityPlatform)
	walk(1)
	if got := current(); got.State != types.StateAwaitingApproval || got.ApprovalEpoch != 2 {
		t.Fatalf("no new round: state=%s round=%d", got.State, got.ApprovalEpoch)
	}
	if events, approvals := notifier.counts(); events != 1 || approvals != 2 {
		t.Fatalf("notifications=%d approval requests=%d", events, approvals)
	}
	if taken := p.taken(); len(taken) != 0 {
		t.Fatalf("node taken out of service: %v", taken)
	}

	// The same reason again withdraws the new round. The person asked is
	// told, and nobody is paged for the reason a second time.
	holdingEligibility(p.changingEligibilityPlatform, unconfirmedHold)
	walk(3)
	if decision, err := c.store.FirstApprovalDecision(ctx, inc.ID, 2); err != nil || decision.Channel != types.ApprovalChannelProviderUnavailable {
		t.Fatalf("round 2: decision=%+v err=%v", decision, err)
	}
	if events, approvals := notifier.counts(); events != 2 || approvals != 2 {
		t.Fatalf("notifications=%d approval requests=%d", events, approvals)
	}
	if ev := notifier.event(1); ev.Kind != notify.EventActionTaken || !strings.Contains(ev.Message, "The approval request for step cordon is withdrawn") ||
		!strings.Contains(ev.Message, "(reason code repair-unconfirmed)") || !strings.HasSuffix(ev.Message, "kubeneuronctl resolve admission") {
		t.Fatalf("second notification: %s %q", ev.Kind, ev.Message)
	}
	if taken := p.taken(); len(taken) != 0 {
		t.Fatalf("node taken out of service: %v", taken)
	}
}

// A round a person decided before the provider held its step keeps the
// person's decision: the step runs on it once the provider confirms the
// node.
func TestAPersonsDecisionBeforeTheHoldStands(t *testing.T) {
	ctx := context.Background()
	c, p, notifier, inc, walk, current := admissionFixture(t, "required")
	allowingEligibility(p.changingEligibilityPlatform)
	walk(1)
	if err := c.DecideApproval(ctx, inc.ID, "operator", "cli", types.ApprovalApproved, current().ApprovalEpoch, "", ""); err != nil {
		t.Fatal(err)
	}
	holdingEligibility(p.changingEligibilityPlatform, unconfirmedHold)
	walk(2)
	decision, err := c.store.FirstApprovalDecision(ctx, inc.ID, 1)
	if err != nil || decision.Decision != types.ApprovalApproved || decision.Actor != "operator" {
		t.Fatalf("decision=%+v err=%v", decision, err)
	}
	if events, _ := notifier.counts(); events != 1 || strings.Contains(notifier.event(0).Message, "withdrawn") {
		t.Fatalf("notifications=%d first=%q", events, notifier.event(0).Message)
	}
	time.Sleep(100 * time.Millisecond)
	if taken := p.taken(); len(taken) != 0 {
		t.Fatalf("node taken out of service: %v", taken)
	}
	allowingEligibility(p.changingEligibilityPlatform)
	walk(1)
	p.cordoned(t)
}

// A read that failed can clear on the next one: the channels get a
// heads-up, and the round stays open.
func TestAFailedReadKeepsTheRound(t *testing.T) {
	ctx := context.Background()
	c, p, notifier, inc, walk, current := admissionFixture(t, "required")
	allowingEligibility(p.changingEligibilityPlatform)
	walk(1)
	holdingEligibility(p.changingEligibilityPlatform, readFailedHold)
	walk(2)
	if _, err := c.store.FirstApprovalDecision(ctx, inc.ID, 1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("round decided: %v", err)
	}
	if _, _, err := c.PendingApproval(ctx, current(), ""); err != nil {
		t.Fatalf("round no longer asks: %v", err)
	}
	if events, _ := notifier.counts(); events != 1 || notifier.event(0).Kind != notify.EventActionTaken || strings.Contains(notifier.event(0).Message, "withdrawn") {
		t.Fatalf("notifications=%d first=%+v", events, notifier.event(0))
	}
}

// A step the provider refuses at admission, after the assessment let it
// through, waits with the same audit row and notification, and the hold
// ends when the provider lets the step start.
func TestAdmissionRecordsAHoldTheAssessmentDidNotSee(t *testing.T) {
	ctx := context.Background()
	c, p, notifier, inc, _, current := admissionFixture(t, "")
	cordon := &playbook.Step{Name: "cordon", Action: "platform.cordon"}
	for range 2 {
		if err := c.startStep(ctx, current(), cordon, "system"); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if taken := p.taken(); len(taken) != 0 {
		t.Fatalf("node taken out of service: %v", taken)
	}
	if got := current(); got.State != types.StateEvaluating {
		t.Fatalf("state=%s", got.State)
	}
	if got := rowActions(providerRows(t, c.store, inc.ID)); got != providerRecoveryUnavailable+","+providerRecoveryNotified {
		t.Fatalf("audit=%s", got)
	}
	if events, _ := notifier.counts(); events != 1 {
		t.Fatalf("notifications=%d", events)
	}
	allowingEligibility(p.changingEligibilityPlatform)
	if err := c.startStep(ctx, current(), cordon, "system"); err != nil {
		t.Fatal(err)
	}
	p.cordoned(t)
	if got := rowActions(providerRows(t, c.store, inc.ID)); got != providerRecoveryUnavailable+","+providerRecoveryNotified+","+providerRecoveryAvailable {
		t.Fatalf("audit=%s", got)
	}
}

// kubeneuronctl status and the panel count what waits now, from the
// controller's own checks: one line for each code, one for the pool's codes,
// one for the reasons without a code. An incident that left the hold, moved
// on, or was not checked for two minutes is not counted.
func TestProviderHoldsCountsWhatWaitsNow(t *testing.T) {
	p := &changingEligibilityPlatform{}
	c, st := stackTestController(t, p)
	ctx := context.Background()
	step := &playbook.Step{Action: "platform.replace_node"}
	hold := func(id string, set func()) *types.Incident {
		t.Helper()
		inc := &types.Incident{ID: id, Class: types.ProblemClass(id), State: types.StateEvaluating, Target: types.Target{Node: "node-a"}, CloudIdentity: &holdPin}
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		set()
		if !recheck(t, c, inc, step) {
			t.Fatalf("%s not held", id)
		}
		return inc
	}
	unconfirmed := func() { holdingEligibility(p, unconfirmedHold) }
	hold("u2", unconfirmed)
	hold("u1", unconfirmed)
	hold("r1", func() { holdingEligibility(p, readFailedHold) })
	hold("p1", func() { holdingEligibility(p, poolUpdateHold) })
	hold("p2", func() { holdingEligibility(p, poolChangedHold) })
	hold("n1", func() {
		p.verdict, p.err = cloud.RecoveryEligibility{Identity: holdPin, Mode: cloud.RepairOn, Reason: "EKS node auto repair is enabled for node group gpu-a."}, nil
	})
	hold("o1", func() {
		p.verdict, p.err = cloud.RecoveryEligibility{Identity: holdPin, Mode: cloud.RepairUnknown, Reason: "provider has no native-repair contract"}, nil
	})
	left := hold("left", unconfirmed)
	allowingEligibility(p)
	if recheck(t, c, left, step) {
		t.Fatal("still held")
	}
	resolved := hold("resolved", unconfirmed)
	if err := c.ResolveIncident(ctx, resolved.ID, "operator", "recovered by hand"); err != nil {
		t.Fatal(err)
	}
	hold("stale", unconfirmed)
	c.providerHolds["stale"].at = time.Now().Add(-providerHoldFresh - time.Second)

	got := c.ProviderHolds(ctx)
	want := []types.ProviderHoldLine{
		{Codes: []string{cloud.HoldUnconfirmed}, Incidents: []string{"u1", "u2"},
			Line: "2 incidents wait: the cloud provider cannot confirm the node's group (reason code repair-unconfirmed). Incidents: u1, u2. Recover the node yourself, or close the incident with kubeneuronctl resolve <incident>"},
		{Codes: []string{cloud.HoldReadFailed}, Incidents: []string{"r1"},
			Line: "1 incident waits: KubeNeuron could not read the node's group or its own permissions from the cloud provider (reason code read-failed). Incident: r1. KubeNeuron checks again in about a minute, or later when checks for other incidents come first. If this lasts, check the controller's access to the provider's API; to see what failed, run kubeneuronctl incidents show r1"},
		{Codes: []string{cloud.HoldNativeRepair}, Incidents: []string{"n1"},
			Line: "1 incident waits: the node pool has the cloud provider's own repair on, and KubeNeuron leaves the node to it (reason code native-repair-on). Incident: n1. Nothing to do. To have only one of the two repair this pool, turn the other off (see docs/install.md)."},
		{Codes: []string{cloud.HoldRecentChange, cloud.HoldUpdateRunning}, Incidents: []string{"p1", "p2"},
			Line: "2 incidents wait: the node pool is being updated or has just changed (reason codes pool-changed-recently, pool-update-running). Incidents: p1, p2. KubeNeuron checks again in about a minute, or later when checks for other incidents come first."},
		{Incidents: []string{"o1"},
			Line: "1 incident waits: the cloud provider did not confirm that KubeNeuron may take the node out of service. Incident: o1. KubeNeuron checks again in about a minute, or later when checks for other incidents come first. To see the reason, run kubeneuronctl incidents show o1"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lines:\n%+v\nwant:\n%+v", got, want)
	}
}

// A status line names at most five incidents.
func TestProviderHoldLineNamesFiveIncidents(t *testing.T) {
	ids := []string{"a", "b", "c", "d", "e", "f", "g"}
	got := providerHoldLine(holdUnmatched, ids, []string{holdUnmatched}, "docs/cloud-aws.md")
	want := "7 incidents wait: KubeNeuron could not match the node to a cloud instance (reason code instance-unmatched). " +
		"Incidents: a, b, c, d, e and 2 more. To see why, run kubeneuronctl incidents show <incident>; " +
		"then, so that the next fault opens a new incident, close this one with kubeneuronctl resolve <incident>"
	if got != want {
		t.Fatalf("line:\n%q\nwant:\n%q", got, want)
	}
}

// Each code a person has to act on has its own text and is told; the codes
// that end without a person are not.
func TestProviderHoldCodes(t *testing.T) {
	notified := map[string]bool{}
	for code, text := range providerHoldTexts {
		if text.wait == "" {
			t.Fatalf("%q has no text", code)
		}
		if text.kind != "" {
			notified[code] = true
		}
	}
	want := map[string]bool{
		cloud.HoldUnconfirmed: true, cloud.HoldPermissionMissing: true, cloud.HoldAPIDisabled: true, cloud.HoldReadFailed: true,
		holdNoProvider: true, holdUnmatched: true, cloud.HoldNativeRepair: true,
	}
	if !reflect.DeepEqual(notified, want) {
		t.Fatalf("told codes %v", notified)
	}
	for _, code := range []string{cloud.HoldRecentChange, cloud.HoldUpdateRunning, cloud.HoldActivityRunning, cloud.HoldChangedDuringRun} {
		if providerHoldKind(code) != holdPoolBusy {
			t.Fatalf("%s is not a pool code", code)
		}
	}
	if providerHoldKind("future-code") != "" {
		t.Fatal("an unknown code has a text")
	}
}

func TestAProviderRefusalSaysWhereTheProviderMessageIs(t *testing.T) {
	diagnostic := errors.New("provider diagnostic text")
	var err error = &providerRefusal{reason: "permission check failed", code: cloud.HoldPermissionMissing, cause: diagnostic}
	if got, want := err.Error(), "cloud recovery unavailable: permission check failed"+cloudLogHint; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
	if !errors.Is(err, errCloudRecoveryUnavailable) || !errors.Is(err, diagnostic) {
		t.Fatal("the refusal no longer unwraps to its classification and the provider's error")
	}
	err = &providerRefusal{reason: "the node pool is being updated", code: cloud.HoldUpdateRunning}
	if got, want := err.Error(), "cloud recovery unavailable: the node pool is being updated"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
}
