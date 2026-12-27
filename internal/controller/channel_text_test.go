// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/notify/pagerduty"
	"github.com/kubeneuron/kubeneuron/internal/notify/slack"
	"github.com/kubeneuron/kubeneuron/internal/notify/webhook"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// poison marks text that came from a cloud or an agent. It, and every
// fragment of the samples below, must stay out of the channels and be found
// in the audit.
const poison = "POISON-c7e1"

// poisonedText is what clouds and agents put in their errors: a role ARN and
// an account, a full GCE path with its project, an Azure scale-set instance
// with its subscription, a GPU UUID and serial.
var poisonedText = map[string]string{
	"aws":   "operation on aws:///us-east-1a/i-0abc123def4567890 by arn:aws:iam::123456789012:role/kn failed " + poison,
	"gcp":   "googleapi: https://compute.googleapis.com/compute/v1/projects/proj-123/zones/us-central1-a/instances/gke-gpu-1 " + poison,
	"azure": "azure:///subscriptions/0000-1111/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/vmss/virtualMachines/3 " + poison,
	"agent": "nvidia-smi: GPU-6f1c2d3e-0000-1111-2222-333344445555 serial 1324021000123 " + poison,
}

var leaks = []string{poison, "://", "/subscriptions/", "projects/", "arn:", "i-0abc", "GPU-6f1c", "1324021000123"}

// payloadLeaks are the fragments of the samples that no field of the webhook
// payload may carry. Provider IDs of the incident and its successor are in
// it by contract, so "://" alone is not one.
var payloadLeaks = []string{poison, "/subscriptions/0000", "projects/proj-123", "arn:aws", "i-0abc", "GPU-6f1c", "1324021000123"}

// requireCleanChannels checks the notifications of incident id, and that only
// successful step output can retain the fixture text in the audit.
func requireCleanChannels(t *testing.T, notifier *recordingNotifier, st *sqlite.Store, id string, keepOutput bool) {
	t.Helper()
	notifier.mu.Lock()
	events := append([]notify.NotifyEvent(nil), notifier.events...)
	notifier.mu.Unlock()
	if len(events) == 0 {
		t.Fatalf("no notification was sent%s", dump(trail(t, st, id)))
	}
	for _, ev := range events {
		for _, leak := range leaks {
			if strings.Contains(ev.Message, leak) {
				t.Errorf("a notification carries %q: %q", leak, ev.Message)
			}
		}
		body, err := json.Marshal(webhook.Payload{Version: 1, Kind: string(ev.Kind), Message: ev.Message, Incident: ev.Incident})
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range payloadLeaks {
			if strings.Contains(string(body), leak) {
				t.Errorf("the webhook payload carries %q: %s", leak, body)
			}
		}
	}
	found := false
	for _, e := range trail(t, st, id) {
		if strings.Contains(e.Result, poison) || strings.Contains(fmt.Sprint(e.Params), poison) {
			found = true
		}
	}
	if found != keepOutput {
		t.Errorf("audit contains marker = %v, want %v%s", found, keepOutput, dump(trail(t, st, id)))
	}
}

// poisonedPlatform fails every cordon with text.
type poisonedPlatform struct {
	stackPlatform
	text string
}

func (p *poisonedPlatform) Cordon(context.Context, string, string) error { return errors.New(p.text) }
func (p *poisonedPlatform) CordonForOwner(context.Context, string, string, string) error {
	return errors.New(p.text)
}

// poisonedActuator fails every agent step with text, or with ok reports it
// as the step's output.
type poisonedActuator struct {
	text string
	ok   bool
}

func (poisonedActuator) Name() string { return "poisoned" }
func (poisonedActuator) Capabilities() []types.ActionType {
	return []types.ActionType{types.ActionGPUReset, types.ActionReboot, types.ActionCollectBundle}
}
func (poisonedActuator) Healthy(context.Context, types.Node) error { return nil }
func (a poisonedActuator) Execute(_ context.Context, node types.Node, act types.Action) (*types.ActionResult, error) {
	if a.ok {
		return &types.ActionResult{OK: true, Output: a.text}, nil
	}
	return asAgentRPC(node, act, &types.ActionResult{OK: false, Error: a.text})
}

// Every path that tells the channels why the ladder moved on or holds is fed
// an error that a cloud or an agent could write. Neither a notification nor
// the failed step may carry that text. TestChannelTextIsOurOwn keeps
// a new path from building its text from an error.
func TestChannelsGetNoErrorText(t *testing.T) {
	for provider, text := range poisonedText {
		t.Run(provider+"/failed steps up the ladder", func(t *testing.T) {
			c, st, notifier := walkFixture(t, false)
			c.actuator = &actuator.Chain{Actuators: []actuator.Actuator{poisonedActuator{text: text}}}
			c.platform = &poisonedPlatform{text: text}
			id := openIncidentFor(t, c, types.ClassECCDBE)
			drive(t, c, st, id, types.StateNeedsHuman)
			if !notifier.hasMessage("escalated to playbook") || !notifier.hasMessage(detailsHint(id)) {
				t.Fatalf("no escalation that points to the details: %+v", notifier.events)
			}
			requireCleanChannels(t, notifier, st, id, false)
		})
		t.Run(provider+"/a step that succeeded", func(t *testing.T) {
			c, st, notifier := walkFixture(t, false)
			engine, err := playbook.NewEngine(map[string]*playbook.Playbook{
				"collect": {Name: "collect", Target: "node", Steps: []playbook.Step{{Name: "collect", Action: "agent.collect_bundle"}}},
			}, []playbook.Policy{{Class: types.ClassECCDBE, Playbook: "collect"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.InstallRuntimeConfig(RuntimeConfig{Engine: engine}); err != nil {
				t.Fatal(err)
			}
			c.actuator = &actuator.Chain{Actuators: []actuator.Actuator{poisonedActuator{text: text, ok: true}}}
			id := openIncidentFor(t, c, types.ClassECCDBE)
			drive(t, c, st, id, types.StateVerifying)
			if !notifier.hasMessage("step collect done. " + detailsHint(id)) {
				t.Fatalf("no notification of the step: %+v", notifier.events)
			}
			requireCleanChannels(t, notifier, st, id, true)
		})
		t.Run(provider+"/recycle refused by the cloud", func(t *testing.T) {
			_, st, notifier, id := recycleRefusalFixture(t, fmt.Errorf("%w: %s", cloud.ErrRecycleNotViable, text))
			if !notifier.hasMessage("the cloud cannot restart this machine in place") || !notifier.hasMessage("on machine i-old") {
				t.Fatalf("the escalation does not say why: %+v%s", notifier.events, dump(trail(t, st, id)))
			}
			if strings.Contains(dump(trail(t, st, id)), poison) {
				t.Fatalf("provider diagnostic in recycle refusal audit")
			}
			requireCleanChannels(t, notifier, st, id, false)
		})
		t.Run(provider+"/add-first pool unavailable", func(t *testing.T) {
			p := newSuccessorPlatform()
			p.unavailable = fmt.Errorf("%w: %s", cloud.ErrAddFirstUnavailable, text)
			c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
			id := openOn(t, c, "n1")
			step(t, c, st, id, 20)
			if strings.Contains(dump(trail(t, st, id)), poison) {
				t.Fatal("provider diagnostic in add-first pool audit")
			}
			requireCleanChannels(t, notifier, st, id, false)
		})
		t.Run(provider+"/successor needs an operator", func(t *testing.T) {
			p := newSuccessorPlatform()
			p.ambiguous = true
			c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
			p.ambiguousErr = fmt.Errorf("%s: %w", text, cloud.ErrNeedsOperator)
			id := openOn(t, c, "n1")
			inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State == types.StateNeedsHuman })
			// The handover and the audit both report the classified reason.
			if want := "the replacement was handed to an operator: " + errorKind(cloud.ErrNeedsOperator) + cloudLogHint; inc.Successor == nil || inc.Successor.Reason != want {
				t.Fatalf("successor = %+v, want the reason %q", inc.Successor, want)
			}
			if !auditHas(trail(t, st, id), "successor-"+types.SuccessorHandedOver, errorKind(cloud.ErrNeedsOperator)) || strings.Contains(dump(trail(t, st, id)), poison) {
				t.Fatalf("unexpected handover audit%s", dump(trail(t, st, id)))
			}
			requireCleanIncidentResponse(t, c, id, inc.Successor.Reason, poison, true)
			requireCleanChannels(t, notifier, st, id, false)
		})
		t.Run(provider+"/no capacity for a successor", func(t *testing.T) {
			p := newSuccessorPlatform()
			p.capacity = fmt.Errorf("%s: %w", text, cloud.ErrReplacementCapacity)
			c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
			id := openOn(t, c, "n1")
			waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() })
			// The capacity reason is named before the audit: the cloud's
			// words do not reach it either.
			requireCleanChannels(t, notifier, st, id, false)
		})
	}
}

// recycleRefusalFixture escalates a recycle that the cloud refuses to the
// next rung, so the channels get the escalation.
func recycleRefusalFixture(t *testing.T, checkErr error) (*Controller, *sqlite.Store, *recordingNotifier, string) {
	t.Helper()
	books := map[string]*playbook.Playbook{
		"recycle": {Name: "recycle", Target: "node", OnFailure: playbook.OnFailure{EscalateTo: "tell"},
			Steps: []playbook.Step{{Name: "recycle", Action: "platform.recycle_node", Approval: "required"}}},
		"tell": {Name: "tell", Target: "node",
			Steps: []playbook.Step{{Name: "tell", Action: "notify", Params: map[string]string{"note": "a person looks at it"}}}},
	}
	engine, err := playbook.NewEngine(books, []playbook.Policy{
		{Class: types.ClassFellOffBus, Playbook: "recycle", RecycleEnabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p := &recyclePlatform{configured: true, checkErr: checkErr}
	notifier := &recordingNotifier{}
	c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, p, nil, notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	logs := &jsonLog{}
	c.log = logs.logger()
	ctx := context.Background()
	inc := &types.Incident{
		ID: "inc-recycle", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin(),
		Class: types.ClassFellOffBus, State: types.StateEvaluating,
		Playbook: "recycle", OpenedAt: time.Now(), UpdatedAt: time.Now(), StateChangedAt: time.Now(),
	}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := c.advanceEvaluating(ctx, inc); err != nil {
		t.Fatal(err)
	}
	logs.requireStepCause(t, inc.ID, "recycle", stepLogError(checkErr))
	return c, st, notifier, inc.ID
}

func TestErrorFailureNamesTheKind(t *testing.T) {
	inc := &types.Incident{ID: "inc-1", CloudIdentity: recycleTestPin()}
	err := fmt.Errorf("%s: %w", poisonedText["aws"], cloud.ErrReplacementCapacity)
	f := errorFailure("step replace failed", err, cloudMachine(inc, "platform.replace_node"))
	want := "step replace failed on machine i-old: the cloud did not give a machine for the replacement (capacity or quota), and nothing was deleted. Details: kubeneuronctl incidents show inc-1 --details"
	if got := f.withDetails(inc.ID); got != want {
		t.Fatalf("said = %q, want %q", got, want)
	}
	if strings.Contains(f.auditDetail, poison) || !strings.Contains(f.auditDetail, errorKind(cloud.ErrReplacementCapacity)) {
		t.Fatalf("expected a classified audit detail, got %q", f.auditDetail)
	}
	if got := errorFailure("step drain failed", errors.New(poison), cloudMachine(inc, "platform.drain")).withDetails("inc-1"); got != "step drain failed. Details: kubeneuronctl incidents show inc-1 --details" {
		t.Fatalf("an error of no known kind on a step that is not a cloud machine's: %q", got)
	}
	if got := ownFailure("verification failed").withDetails("inc-1"); got != "verification failed" {
		t.Fatalf("our own text needs no details: %q", got)
	}
}

// TestChannelTextIsOurOwn reads the package: what the channels and handovers
// get is never built from an error or a step's output in place. A failure literal outside
// channel_text.go, or an error's text in a notification message, in the text
// of ownFailure or errorFailure, in a hold notification or in a handover's
// What or Check, fails here.
func TestChannelTextIsOurOwn(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		requireClean := func(what string, expr ast.Expr) {
			checked++
			if why := errorText(expr); why != "" {
				t.Errorf("%s: %s is built from %s", fset.Position(expr.Pos()), what, why)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CompositeLit:
				switch typeName(n.Type) {
				case "failure":
					if len(n.Elts) > 0 && path != "channel_text.go" {
						t.Errorf("%s: a failure literal; use ownFailure or errorFailure", fset.Position(n.Pos()))
					}
				case "NotifyEvent":
					for _, kv := range keyed(n, "Message") {
						requireClean("a notification message", kv)
					}
				case "handover":
					for _, kv := range keyed(n, "What", "Check") {
						requireClean("a handover", kv)
					}
				}
			case *ast.CallExpr:
				switch typeName(n.Fun) {
				case "ownFailure", "errorFailure", "holdNotificationMessage":
					if len(n.Args) > 0 {
						requireClean(typeName(n.Fun)+"'s text", n.Args[0])
					}
				case "notifyAddFirstHold":
					if len(n.Args) == 5 {
						requireClean("a hold notification", n.Args[4])
					}
				}
			}
			return true
		})
	}
	if checked < 20 {
		t.Fatalf("checked only %d texts; the test no longer finds them", checked)
	}
}

func typeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

func keyed(lit *ast.CompositeLit, keys ...string) []ast.Expr {
	var out []ast.Expr
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		for _, key := range keys {
			if typeName(kv.Key) == key {
				out = append(out, kv.Value)
			}
		}
	}
	return out
}

// errorText says how expr reads an error's text, or "".
func errorText(expr ast.Expr) string {
	why := ""
	ast.Inspect(expr, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if name := typeName(n.Fun); name == "Error" || name == "addFirstReason" {
				why = name + "()"
			}
		case *ast.SelectorExpr:
			switch n.Sel.Name {
			case "auditDetail":
				why = "a failure's audit detail"
			case "Output", "Error":
				why = "a step's " + n.Sel.Name
			}
		case *ast.BinaryExpr:
			if n.Op == token.NEQ || n.Op == token.EQL {
				return false // a comparison reads no text into the result
			}
		case *ast.Ident:
			if n.Name == "output" || n.Name == "cause" || n.Name == "err" || strings.HasSuffix(n.Name, "Err") || strings.HasSuffix(n.Name, "err") {
				why = n.Name
			}
		}
		return why == ""
	})
	return why
}

// The reason a not-started remove-first record kept before its error moved
// to the detail starts so; the reader of old records goes by it.
func TestRemoveFirstUnavailableNotedMatchesTheError(t *testing.T) {
	if want := cloud.ErrRemoveFirstUnavailable.Error() + ": "; types.RemoveFirstUnavailableNoted != want {
		t.Fatalf("RemoveFirstUnavailableNoted = %q, want %q", types.RemoveFirstUnavailableNoted, want)
	}
}

// Both restore paths keep the cause in the controller log; all three outgoing
// bodies must still identify the node, the condition and where to investigate.
func TestStuckRestoreChannelText(t *testing.T) {
	for _, origin := range []string{"agent", "kubernetes"} {
		t.Run(origin, func(t *testing.T) {
			p := &stackPlatform{quiescedNodes: []string{"node-a"}}
			act := &hostActuator{}
			if origin == "agent" {
				act.err = errors.New(poison)
			} else {
				p.restoreErr = errors.New(poison)
			}
			c, _ := stackTestControllerWithActuator(t, p, act)
			var log bytes.Buffer
			c.log = slog.New(slog.NewTextHandler(&log, nil))
			seen := make(chan string, 6)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				for _, want := range []string{"node-a", "Monitoring stays DOWN", "controller log"} {
					if !bytes.Contains(body, []byte(want)) {
						t.Errorf("%s omitted %q: %s", r.URL.Path, want, body)
					}
				}
				if bytes.Contains(body, []byte(poison)) {
					t.Errorf("%s received the underlying cause: %s", r.URL.Path, body)
				}
				seen <- r.URL.Path
			}))
			defer server.Close()
			c.notifier = notify.Multi{
				slack.New(server.URL + "/slack"),
				&pagerduty.Notifier{RoutingKey: "test", Endpoint: server.URL + "/pagerduty"},
				webhook.New(server.URL+"/webhook", ""),
			}
			c.restoreAbandonedAcceleratorStacks(t.Context())
			c.restoreAbandonedAcceleratorStacks(t.Context())
			close(seen)
			counts := map[string]int{}
			for path := range seen {
				counts[path]++
			}
			for _, path := range []string{"/slack", "/pagerduty", "/webhook"} {
				if counts[path] != 1 {
					t.Errorf("%s got %d alerts, want one", path, counts[path])
				}
			}
			if !strings.Contains(log.String(), poison) {
				t.Errorf("controller log lost the %s cause: %s", origin, log.String())
			}
		})
	}
}

// A controller may send an event or retry an approval after loading an incident
// written by an older release. Its durable reasons remain available for triage.
func TestWebhookWithholdsLegacyReasonsOnEventAndApprovalRedelivery(t *testing.T) {
	_, st, initial := redeliveryFixture(t, &channel{name: "notifier", down: true})
	ctx := t.Context()
	inc := mustIncident(t, st, initial.ID)
	inc.Successor = &types.SuccessorRecord{Node: "spare", Reason: types.SuccessorRetryReasonPrefix + poison}
	inc.RemoveFirst = &types.RemoveFirstRecord{MachineName: "worker", Reason: types.RemoveFirstUnavailableNoted + poison}
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	stored := mustIncident(t, st, inc.ID)
	payloads := make(chan webhook.Payload, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if bytes.Contains(body, []byte(poison)) {
			t.Errorf("webhook received a stored dependency reason: %s", body)
		}
		var payload webhook.Payload
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Error(err)
		}
		payloads <- payload
	}))
	defer server.Close()
	hook := webhook.New(server.URL, "")
	if err := hook.Notify(ctx, notify.NotifyEvent{Kind: notify.EventNeedsHuman, Incident: stored}); err != nil {
		t.Fatal(err)
	}
	restarted := redeliveryController(st, redeliveryEngine(t), hook)
	restarted.redeliverApprovalRequest(ctx, stored, time.Now().Add(time.Hour))
	if len(payloads) != 2 {
		t.Fatalf("received %d webhook bodies, want the event and the approval retry", len(payloads))
	}
	for _, kind := range []string{string(notify.EventNeedsHuman), "approval_required"} {
		payload := <-payloads
		got := payload.Incident
		if payload.Kind != kind || got == nil || got.ID != inc.ID || got.Successor == nil || got.RemoveFirst == nil {
			t.Fatalf("incomplete %s payload: %+v", kind, payload)
		}
		if got.Successor.Node != "spare" || got.RemoveFirst.MachineName != "worker" ||
			got.Successor.Reason != types.AuditDetailsWithheld || got.RemoveFirst.Reason != types.AuditDetailsWithheld {
			t.Errorf("wrong records in %s: %+v %+v", kind, got.Successor, got.RemoveFirst)
		}
		if kind == "approval_required" && (payload.Step != "reboot" || got.ApprovalEpoch != 1) {
			t.Errorf("lost approval step or round: %+v", payload)
		}
	}
	for _, original := range []*types.Incident{stored, mustIncident(t, st, inc.ID)} {
		if original.Successor.Reason != inc.Successor.Reason || original.RemoveFirst.Reason != inc.RemoveFirst.Reason {
			t.Error("sending a webhook changed the original incident reasons")
		}
	}
}

func TestHandoverKeepsFailureCausePrivate(t *testing.T) {
	inc := &types.Incident{ID: "inc-1", Target: types.Target{Node: "node-a"}}
	step := &playbook.Step{Name: "reset", Action: "agent.gpu_reset"}
	err := fmt.Errorf("%s: %w", poison, context.DeadlineExceeded)
	for _, h := range []handover{
		outcomeUnknownHandover(inc, step, err, ""),
		outcomeNotRecordedHandover(inc, step, auditStepOutcomeResult(step.Action, false, true), err),
		outcomeNotRecordedHandover(inc, step, auditStepOutcomeResult(step.Action, true, true), err),
		outcomeNotRecordedHandover(inc, step, auditStepOutcomeResult(step.Action, false, false), err),
	} {
		if cause := h.auditParams["cause"]; strings.Contains(cause, poison) || !strings.Contains(cause, "the step did not finish in time") {
			t.Errorf("unclassified or missing cause: %q", cause)
		}
		before := h.message()
		h.auditParams["cause"] = poison
		if strings.Contains(before, poison) || h.message() != before {
			t.Errorf("cause leaked into handover: %s", h.message())
		}
	}
}
