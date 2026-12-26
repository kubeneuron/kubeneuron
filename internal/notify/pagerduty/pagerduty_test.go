// SPDX-License-Identifier: Apache-2.0

package pagerduty

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func capture(t *testing.T) (*Notifier, *event, func()) {
	t.Helper()
	got := &event{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(got); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	n := New("rk-123")
	n.Endpoint = server.URL
	return n, got, server.Close
}

func TestLifecycleMapsToTriggerWithStableDedupKey(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	err := n.Notify(context.Background(), notify.NotifyEvent{
		Kind: notify.EventNeedsHuman, Message: "quarantined",
		Incident: &types.Incident{
			ID: "inc-1", Class: types.ClassECCDBE, State: types.StateNeedsHuman,
			Target: types.Target{Node: "n1", GPUUUID: "GPU-abc"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.RoutingKey != "rk-123" || got.EventAction != "trigger" || got.DedupKey != "inc-1" {
		t.Fatalf("event = %+v", got)
	}
	if got.Payload == nil || got.Payload.Severity != "critical" || got.Payload.Source != "n1" || got.Payload.Component != "GPU-abc" {
		t.Fatalf("payload = %+v", got.Payload)
	}
}

func TestResolvedResolvesTheSameAlert(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	err := n.Notify(context.Background(), notify.NotifyEvent{
		Kind:     notify.EventResolved,
		Incident: &types.Incident{ID: "inc-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.EventAction != "resolve" || got.DedupKey != "inc-1" || got.Payload != nil {
		t.Fatalf("event = %+v", got)
	}
}

func TestApprovalRequestPagesCritical(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	ac := notify.ApprovalContext{Deadline: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC), ImpactDigest: "sha256:abc", ImpactSummary: "one workload"}
	if err := n.RequestApprovalWithContext(context.Background(), &types.Incident{ID: "inc-2", ApprovalEpoch: 3}, "reboot", ac); err != nil {
		t.Fatal(err)
	}
	if got.EventAction != "trigger" || got.Payload == nil || got.Payload.Severity != "critical" {
		t.Fatalf("event = %+v", got)
	}
	body := fmt.Sprint(got.Payload.CustomDetails)
	for _, want := range []string{"kubeneuronctl approve inc-2 --round 3 --impact-digest sha256:abc", "kubeneuronctl reject inc-2 --round 3", "Step reboot does not run until someone approves it. Without a decision by 2026-11-24T12:00:00Z, the step will not run. Reject stops this repair; the incident then waits for the operator."} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in %q", want, body)
		}
	}
}

func TestApprovalRequestWithoutPreviewCarriesBothCommands(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	if err := n.RequestApprovalWithContext(context.Background(), &types.Incident{ID: "inc-2", ApprovalEpoch: 3}, "reboot", notify.ApprovalContext{}); err != nil {
		t.Fatal(err)
	}
	d := got.Payload.CustomDetails
	if d["approve"] != "kubeneuronctl approve inc-2 --round 3" || d["reject"] != "kubeneuronctl reject inc-2 --round 3" {
		t.Fatalf("approve = %q, reject = %q", d["approve"], d["reject"])
	}
	if _, ok := d["impact_digest"]; ok {
		t.Fatalf("impact_digest without a preview: %v", d)
	}
}

// The summary is cut at the Events v2 limit; the commands in custom details
// are not, however long the incident ID.
func TestApprovalCommandsSurviveTheSummaryLimit(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	id := "inc-" + strings.Repeat("x", 1100)
	ac := notify.ApprovalContext{ImpactDigest: "sha256:abc", ImpactSummary: "one workload"}
	if err := n.RequestApprovalWithContext(context.Background(), &types.Incident{ID: id, ApprovalEpoch: 3, Target: types.Target{Node: "nöde-1"}}, "reboot", ac); err != nil {
		t.Fatal(err)
	}
	if s := got.Payload.Summary; len(s) > 1024 || !utf8.ValidString(s) {
		t.Fatalf("summary is %d bytes, valid UTF-8 %v", len(s), utf8.ValidString(s))
	}
	d := got.Payload.CustomDetails
	if d["approve"] != "kubeneuronctl approve "+id+" --round 3 --impact-digest sha256:abc" || d["reject"] != "kubeneuronctl reject "+id+" --round 3" {
		t.Fatalf("commands cut: approve %d bytes, reject %d bytes", len(fmt.Sprint(d["approve"])), len(fmt.Sprint(d["reject"])))
	}
}

// A cut that would land inside a multi-byte character backs off to its
// start, and the cut summary ends in a mark that says it was cut.
func TestSummaryIsCutOnACharacterBoundary(t *testing.T) {
	n := New("rk")
	summary := strings.Repeat("a", 1020) + "—tail"
	p := n.eventPayload(&types.Incident{}, "info", summary)
	if p.Summary != strings.Repeat("a", 1020)+"…" || len(p.Summary) > 1024 {
		t.Fatalf("summary ends %q, %d bytes", p.Summary[len(p.Summary)-6:], len(p.Summary))
	}
	if short := n.eventPayload(&types.Incident{}, "info", strings.Repeat("a", 1024)).Summary; short != strings.Repeat("a", 1024) {
		t.Fatalf("a summary of exactly the limit was cut: %d bytes", len(short))
	}
}

// Every event that puts the message of a notice into its summary has it whole
// in custom details too: with a long node name the summary loses the command
// at the end of the message.
func TestTheWholeMessageRidesInCustomDetails(t *testing.T) {
	node := strings.Repeat("n", 253)
	command := "kubeneuronctl resolve ecc-dbe-" + node + "-0a1b2c3d"
	message := "The same problem (ecc-dbe) keeps coming back on " + node + ". " + strings.Repeat("Check the node. ", 30) + "Then run " + command
	inc := &types.Incident{ID: "ecc-dbe-" + node + "-0a1b2c3d", Class: types.ClassECCDBE, State: types.StateNeedsHuman, Target: types.Target{Node: node}}
	for kind := range eventSeverity {
		t.Run(string(kind), func(t *testing.T) {
			n, got, done := capture(t)
			defer done()
			ev := notify.NotifyEvent{Kind: kind, Message: message, Incident: inc, Node: node, IncidentID: inc.ID}
			if err := n.Notify(context.Background(), ev); err != nil {
				t.Fatal(err)
			}
			if got.Payload == nil {
				t.Fatalf("event = %+v", got)
			}
			if s := got.Payload.Summary; len(s) > 1024 || !strings.HasSuffix(s, "…") || strings.Contains(s, command) {
				t.Fatalf("the summary is not cut before the command: %d bytes, %q", len(s), s)
			}
			if d := got.Payload.CustomDetails["message"]; d != message {
				t.Fatalf("message in custom details = %v, want %q", d, message)
			}
		})
	}
}

// A kind without a severity of its own is sent the same way, and an event
// without a message has no empty field for it.
func TestAnUnknownKindCarriesItsMessageAndAnEmptyOneNoField(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	inc := &types.Incident{ID: "inc-1", Target: types.Target{Node: "n1"}}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: "later", Incident: inc, Message: "whole"}); err != nil {
		t.Fatal(err)
	}
	if got.Payload.CustomDetails["message"] != "whole" {
		t.Fatalf("custom details = %v", got.Payload.CustomDetails)
	}
	*got = event{}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: "later", Incident: inc}); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Payload.CustomDetails["message"]; ok {
		t.Fatalf("custom details = %v, want no message", got.Payload.CustomDetails)
	}
}

// A note in a playbook can be as long as its ConfigMap lets it. The event
// stays under 512 KB even when each byte of the message takes six encoded.
func TestALongMessageKeepsTheEventUnderItsLimit(t *testing.T) {
	var size int
	var got event
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read: %v", err)
		}
		size = len(body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	n := New("rk-123")
	n.Endpoint = server.URL
	inc := &types.Incident{ID: "inc-1", Target: types.Target{Node: "n1"}}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventActionTaken, Incident: inc, Message: strings.Repeat("<", 1<<20)}); err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("<", 65533) + "…"; got.Payload.CustomDetails["message"] != want {
		t.Fatalf("message is %d bytes, want %d ending in the cut mark", len(fmt.Sprint(got.Payload.CustomDetails["message"])), len(want))
	}
	if size >= 512_000 {
		t.Fatalf("the event is %d bytes, want less than 512,000", size)
	}
	t.Logf("the event is %d bytes", size)
}

func TestRejectionSurfacesAsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"status":"invalid event"}`, http.StatusBadRequest)
	}))
	defer server.Close()
	n := New("rk-123")
	n.Endpoint = server.URL
	if err := n.Notify(context.Background(), notify.NotifyEvent{
		Kind: notify.EventOpened, Incident: &types.Incident{ID: "inc-1"},
	}); err == nil {
		t.Fatal("400 must surface as an error so the retry/dead-letter path engages")
	}
}

// A node_kept notice pages with the node as its source and no incident fields
// it does not have.
func TestNodeKeptNoticePagesWithoutAnIncident(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	err := n.Notify(context.Background(), notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: "n1", IncidentID: "inc-old", Message: "Node n1 carries a KubeNeuron cordon",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.EventAction != "trigger" || got.DedupKey != "node-kept/n1/inc-old" || got.Payload == nil {
		t.Fatalf("event = %+v", got)
	}
	p := got.Payload
	if p.Summary != "KubeNeuron: node n1 needs an operator: Node n1 carries a KubeNeuron cordon" ||
		p.Source != "n1" || p.Severity != "critical" || p.Component != "" {
		t.Fatalf("payload = %+v", p)
	}
	if len(p.CustomDetails) != 2 || p.CustomDetails["incident_id"] != "inc-old" || p.CustomDetails["message"] != "Node n1 carries a KubeNeuron cordon" {
		t.Fatalf("custom details = %v, want only the incident ID and the message", p.CustomDetails)
	}
}

// A dedup key longer than PagerDuty takes is sent as its digest. One key
// always gives the same digest, so the resolve of an incident on a node with a
// long name still resolves its alert, and two keys give two digests.
func TestALongDedupKeyIsSentAsItsDigest(t *testing.T) {
	send := func(ev notify.NotifyEvent) string {
		n, got, done := capture(t)
		defer done()
		if err := n.Notify(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		return got.DedupKey
	}
	digest := func(key string) string {
		sum := sha256.Sum256([]byte(key))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	for _, node := range []string{strings.Repeat("n", 120), strings.Repeat("n", 253)} {
		id := "ecc-dbe-" + node + "-0123abcd"
		wantID := id
		if len(id) > maxDedupKey {
			wantID = digest(id)
		}
		trigger := send(notify.NotifyEvent{Kind: notify.EventNeedsHuman, Incident: &types.Incident{ID: id, Target: types.Target{Node: node}}})
		resolve := send(notify.NotifyEvent{Kind: notify.EventResolved, Incident: &types.Incident{ID: id}})
		kept := send(notify.NotifyEvent{Kind: notify.EventNodeKept, Node: node, IncidentID: id})
		keptOther := send(notify.NotifyEvent{Kind: notify.EventNodeKept, Node: node, IncidentID: id + "1"})
		if trigger != wantID || resolve != wantID || kept != digest("node-kept/"+node+"/"+id) || keptOther == kept {
			t.Fatalf("node of %d characters: trigger %q, resolve %q, node kept %q and %q", len(node), trigger, resolve, kept, keptOther)
		}
		successor := send(notify.NotifyEvent{Kind: notify.EventSuccessorKept, Incident: &types.Incident{ID: id, Target: types.Target{Node: node},
			Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: id + "-a0"}}}})
		if successor != digest("successor-kept/"+id+"/"+id+"-a0") {
			t.Fatalf("node of %d characters: successor kept %q", len(node), successor)
		}
	}
}

// The keys that name a replacement's operation reach PagerDuty's limit with a
// node name of 80 characters, for the longest built-in fault class.
func TestAnOperationKeyIsADigestFromANodeNameOf80Characters(t *testing.T) {
	for _, length := range []int{79, 80} {
		node := strings.Repeat("n", length)
		id := string(types.ClassAcceleratorUnallocatable) + "-" + node + "-0123abcd"
		op := id + "-a0"
		for _, tc := range []struct {
			kind   notify.EventKind
			prefix string
			inc    types.Incident
		}{
			{notify.EventPoolSizeNotRecorded, "pool-size-not-recorded/",
				types.Incident{Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: op}}}},
			{notify.EventRemoveFirstHandover, "remove-first-handover/",
				types.Incident{RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: op}}}},
		} {
			tc.inc.ID, tc.inc.Target = id, types.Target{Node: node}
			n, got, done := capture(t)
			err := n.Notify(context.Background(), notify.NotifyEvent{Kind: tc.kind, Incident: &tc.inc})
			done()
			if err != nil {
				t.Fatal(err)
			}
			want := tc.prefix + id + "/" + op
			if length == 80 {
				sum := sha256.Sum256([]byte(want))
				want = "sha256:" + hex.EncodeToString(sum[:])
			}
			if got.DedupKey != want {
				t.Errorf("%s, node of %d characters: key %q, want %q", tc.kind, length, got.DedupKey, want)
			}
		}
	}
}

func TestStoreOlderNoticePages(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventStoreOlder, Message: notify.StoreOlderMessage}); err != nil {
		t.Fatal(err)
	}
	if got.EventAction != "trigger" || got.DedupKey != "store-older" || got.Payload == nil {
		t.Fatalf("event = %+v", got)
	}
	if p := got.Payload; p.Summary != notify.StoreOlderMessage || p.Source != "kubeneuron-controller" || p.Severity != "critical" || len(p.CustomDetails) != 1 || p.CustomDetails["message"] != notify.StoreOlderMessage {
		t.Fatalf("payload = %+v", p)
	}
}

func TestStoreOtherNoticePages(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventStoreOther, Message: notify.StoreOtherMessage}); err != nil {
		t.Fatal(err)
	}
	if got.EventAction != "trigger" || got.DedupKey != "store-other" || got.Payload == nil {
		t.Fatalf("event = %+v", got)
	}
	if p := got.Payload; p.Summary != notify.StoreOtherMessage || p.Source != "kubeneuron-controller" || p.Severity != "critical" || len(p.CustomDetails) != 1 || p.CustomDetails["message"] != notify.StoreOtherMessage {
		t.Fatalf("payload = %+v", p)
	}
}

// A failure to load the configuration files is a warning a person closes:
// nothing resolves it when the files load.
func TestConfigNotLoadedNoticeIsAWarning(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	message := fmt.Sprintf(notify.ConfigNotLoadedMessage, "2026-12-08T10:00:00Z")
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventConfigNotLoaded, Message: message}); err != nil {
		t.Fatal(err)
	}
	if got.EventAction != "trigger" || got.DedupKey != "config-not-loaded" || got.Payload == nil {
		t.Fatalf("event = %+v", got)
	}
	if p := got.Payload; p.Summary != message || p.Source != "kubeneuron-controller" || p.Severity != "warning" || len(p.CustomDetails) != 1 || p.CustomDetails["message"] != message {
		t.Fatalf("payload = %+v", p)
	}
}

// A hand-over of a replacement whose incident has ended is its own critical
// alert: the incident's may be resolved already.
func TestRemoveFirstHandoverNoticeIsItsOwnAlert(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	inc := &types.Incident{ID: "inc-1", Target: types.Target{Node: "n1"}, State: types.StateExpired,
		RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "inc-1-a0"}}}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventRemoveFirstHandover, Incident: inc, Message: "Check it"}); err != nil {
		t.Fatal(err)
	}
	if got.EventAction != "trigger" || got.DedupKey != "remove-first-handover/inc-1/inc-1-a0" || got.Payload == nil {
		t.Fatalf("event = %+v", got)
	}
	p := got.Payload
	if p.Summary != "KubeNeuron: a node replacement of incident inc-1 needs an operator: Check it" || p.Source != "n1" || p.Severity != "critical" {
		t.Fatalf("payload = %+v", p)
	}
}

// A kept successor is its own alert, at warning: the incident's alert may be
// resolved already, and a trigger on its key would open it again.
func TestSuccessorKeptNoticeIsItsOwnWarning(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	inc := &types.Incident{ID: "inc-1", Target: types.Target{Node: "n1"}, State: types.StateResolved,
		Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "inc-1-a0"}}}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventSuccessorKept, Incident: inc, Message: "KubeNeuron kept it"}); err != nil {
		t.Fatal(err)
	}
	if got.EventAction != "trigger" || got.DedupKey != "successor-kept/inc-1/inc-1-a0" || got.Payload == nil {
		t.Fatalf("event = %+v", got)
	}
	p := got.Payload
	if p.Summary != "KubeNeuron: a replacement machine of incident inc-1 needs an operator: KubeNeuron kept it" || p.Source != "n1" || p.Severity != "warning" {
		t.Fatalf("payload = %+v", p)
	}
}

// A pool size the cloud did not record is its own warning too, apart from the
// alert of a kept successor of the same operation.
func TestPoolSizeNotRecordedIsItsOwnWarning(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	inc := &types.Incident{ID: "inc-1", Target: types.Target{Node: "n1"}, State: types.StateResolved,
		Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "inc-1-a0"}}}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventPoolSizeNotRecorded, Incident: inc, Message: "run the command"}); err != nil {
		t.Fatal(err)
	}
	if got.EventAction != "trigger" || got.DedupKey != "pool-size-not-recorded/inc-1/inc-1-a0" || got.Payload == nil {
		t.Fatalf("event = %+v", got)
	}
	p := got.Payload
	if p.Summary != "KubeNeuron: the node pool of incident inc-1 needs an operator: run the command" || p.Source != "n1" || p.Severity != "warning" {
		t.Fatalf("payload = %+v", p)
	}
}

// A withdrawn approval request is announced on the alert the request opened:
// the same dedup key, so PagerDuty adds it to that alert instead of paging
// again. The alert stays open until the incident resolves, as after an
// approval by a person.
func TestWithdrawalNoticeJoinsTheRequestAlert(t *testing.T) {
	var got []event
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			t.Errorf("decode: %v", err)
		}
		got = append(got, ev)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	n := New("rk-123")
	n.Endpoint = server.URL
	inc := &types.Incident{ID: "inc-2", ApprovalEpoch: 1, Target: types.Target{Node: "n1"}}
	if err := n.RequestApproval(context.Background(), inc, "replace"); err != nil {
		t.Fatal(err)
	}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventActionTaken, Incident: inc,
		Message: "The approval request for step replace of incident inc-2 is withdrawn"}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].DedupKey != "inc-2" || got[1].DedupKey != "inc-2" || got[1].EventAction != "trigger" ||
		got[1].Payload == nil || !strings.Contains(got[1].Payload.Summary, "is withdrawn") {
		t.Fatalf("events = %+v", got)
	}
}

// RoutingKeySource is read for each event of every kind, and the key it gives
// is the one kept out of a delivery error.
func TestRoutingKeySourceIsReadForEachEvent(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	key := "rk-first"
	n.RoutingKeySource = func() string { return key }
	inc := &types.Incident{ID: "inc-1", State: types.StateOpen}
	ctx := context.Background()
	for i, ev := range []notify.NotifyEvent{
		{Kind: notify.EventOpened, Incident: inc},
		{Kind: notify.EventResolved, Incident: inc},
		{Kind: notify.EventStoreOlder, Message: "older"},
		{Kind: notify.EventNodeKept, Node: "n1"},
		{}, // the approval request
	} {
		key = fmt.Sprintf("rk-%d", i)
		var err error
		if ev.Kind == "" {
			err = n.RequestApproval(ctx, inc, "cordon")
		} else {
			err = n.Notify(ctx, ev)
		}
		if err != nil {
			t.Fatal(err)
		}
		if got.RoutingKey != key {
			t.Fatalf("%q: routing key = %q, want the source's %q", ev.Kind, got.RoutingKey, key)
		}
	}

	n.Endpoint = "http://127.0.0.1:1/unreachable"
	key = "rk-rotated-secret"
	err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventOpened, Incident: inc})
	if err == nil || strings.Contains(err.Error(), key) {
		t.Fatalf("error = %v; want a delivery error without the routing key", err)
	}
}

// Summaries and details are one line of plain text whatever a value holds:
// no line a reader would take for another field, no terminal escape, no
// reordered text. An impact summary keeps its lines; the commands are quoted
// for the shell they are pasted into.
func TestValuesArePlainText(t *testing.T) {
	n, got, done := capture(t)
	defer done()
	hostile := "a\nsummary: fake\x1b[2J\u202eb\tc"
	inc := &types.Incident{
		ID: "inc 1;x", Class: types.ProblemClass(hostile), State: types.StateExecuting, Playbook: hostile,
		Target: types.Target{Node: hostile, GPUUUID: hostile}, ApprovalEpoch: 1,
	}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventNeedsHuman, Incident: inc, Message: hostile}); err != nil {
		t.Fatal(err)
	}
	flat := "a summary: fake [2J b c"
	if want := "KubeNeuron needs_human: " + flat + " on " + flat + " (" + flat + ")"; got.Payload.Summary != want {
		t.Fatalf("summary = %q, want %q", got.Payload.Summary, want)
	}
	if got.Payload.Source != flat || got.Payload.Component != flat || got.Payload.CustomDetails["class"] != flat || got.Payload.CustomDetails["playbook"] != flat || got.Payload.CustomDetails["message"] != flat {
		t.Fatalf("payload = %+v", got.Payload)
	}

	ac := notify.ApprovalContext{ImpactDigest: "sha256:abc", ImpactSummary: "drains 2 pods\nkeeps\x07 1"}
	if err := n.RequestApprovalWithContext(context.Background(), inc, "reboot\nnow", ac); err != nil {
		t.Fatal(err)
	}
	d := got.Payload.CustomDetails
	if d["impact"] != "drains 2 pods\nkeeps  1" {
		t.Fatalf("impact = %q", d["impact"])
	}
	if d["approve"] != "kubeneuronctl approve 'inc 1;x' --round 1 --impact-digest sha256:abc" || d["reject"] != "kubeneuronctl reject 'inc 1;x' --round 1" {
		t.Fatalf("commands = %q, %q", d["approve"], d["reject"])
	}
	if g := fmt.Sprint(d["guidance"]); strings.ContainsAny(g, "\n") || !strings.HasPrefix(g, "Step reboot now does not run") {
		t.Fatalf("guidance = %q", g)
	}
	if !strings.HasPrefix(got.Payload.Summary, "KubeNeuron approval required: step reboot now on "+flat) {
		t.Fatalf("summary = %q", got.Payload.Summary)
	}
}
