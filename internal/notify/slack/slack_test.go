// SPDX-License-Identifier: Apache-2.0

package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func capture(t *testing.T, status int) (*Notifier, *[]string) {
	t.Helper()
	var texts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("bad payload: %v", err)
		}
		texts = append(texts, payload.Text)
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return New(server.URL), &texts
}

func incident() *types.Incident {
	return &types.Incident{
		ID: "ecc-dbe-n1-abcd", Class: types.ClassECCDBE, State: types.StateExecuting,
		Target: types.Target{Node: "n1", GPUUUID: "GPU-1"}, DryRun: true, StepMode: types.StepDryRun,
	}
}

func TestNotifyPostsFormattedMessage(t *testing.T) {
	n, texts := capture(t, http.StatusOK)
	err := n.Notify(context.Background(), notify.NotifyEvent{
		Kind: notify.EventOpened, Incident: incident(), Message: "incident opened",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := (*texts)[0]
	for _, want := range []string{"ecc-dbe-n1-abcd", "n1", "ecc-dbe", "Step mode so far · dry run"} {
		if !strings.Contains(got, want) {
			t.Fatalf("message %q missing %q", got, want)
		}
	}
}

func TestRequestApprovalIncludesDecisionCommands(t *testing.T) {
	n, texts := capture(t, http.StatusOK)
	ac := notify.ApprovalContext{Deadline: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC), ImpactDigest: "sha256:abc", ImpactSummary: "one workload"}
	if err := n.RequestApprovalWithContext(context.Background(), &types.Incident{ID: "inc-2", ApprovalEpoch: 3, StepMode: types.StepDryRun, DryRun: true}, "reboot", ac); err != nil {
		t.Fatal(err)
	}
	body := (*texts)[0]
	if strings.Contains(body, "Step mode") || strings.Contains(body, "dry run") {
		t.Fatalf("approval describes a pending step using earlier results: %q", body)
	}
	for _, want := range []string{"kubeneuronctl approve inc-2 --round 3 --impact-digest sha256:abc", "kubeneuronctl reject inc-2 --round 3", "Step reboot does not run until someone approves it. Without a decision by 2026-11-24T12:00:00Z, the step will not run. Reject stops this repair; the incident then waits for the operator."} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in %q", want, body)
		}
	}
}

func TestWebhookErrorSurfaces(t *testing.T) {
	n, _ := capture(t, http.StatusForbidden)
	err := n.Notify(context.Background(), notify.NotifyEvent{
		Kind: notify.EventOpened, Incident: incident(),
	})
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v, want webhook status error", err)
	}
}

// A node_kept notice has no incident behind it, so the message names the node
// and nothing renders an empty class, state or incident command.
func TestNodeKeptNoticeShowsOnlyTheNodeAndMessage(t *testing.T) {
	n, texts := capture(t, http.StatusOK)
	err := n.Notify(context.Background(), notify.NotifyEvent{
		Kind: notify.EventNodeKept, Node: "n1", IncidentID: "inc-old", Message: "Node n1 carries a KubeNeuron cordon",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := ":no_entry: KubeNeuron: node `n1` needs an operator\nNode n1 carries a KubeNeuron cordon"
	if got := (*texts)[0]; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func TestStoreOlderNoticeIsTheMessage(t *testing.T) {
	n, texts := capture(t, http.StatusOK)
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventStoreOlder, Message: notify.StoreOlderMessage}); err != nil {
		t.Fatal(err)
	}
	if got, want := (*texts)[0], ":no_entry: "+notify.StoreOlderMessage; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func TestStoreOtherNoticeIsTheMessage(t *testing.T) {
	n, texts := capture(t, http.StatusOK)
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventStoreOther, Message: notify.StoreOtherMessage}); err != nil {
		t.Fatal(err)
	}
	if got, want := (*texts)[0], ":no_entry: "+notify.StoreOtherMessage; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func TestPoolSizeNotRecordedNoticeIsAWarning(t *testing.T) {
	n, texts := capture(t, http.StatusOK)
	const message = "Incident inc-1: the pool's size was not recorded with GKE"
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventPoolSizeNotRecorded, Incident: &types.Incident{ID: "inc-1"}, Message: message}); err != nil {
		t.Fatal(err)
	}
	if got := (*texts)[0]; !strings.HasPrefix(got, ":warning: ") || !strings.HasSuffix(got, "\n"+message+"\nStep mode so far · could not be read") {
		t.Fatalf("text = %q", got)
	}
}

func TestConfigNotLoadedNoticeIsTheMessage(t *testing.T) {
	n, texts := capture(t, http.StatusOK)
	message := fmt.Sprintf(notify.ConfigNotLoadedMessage, "2026-12-08T10:00:00Z")
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventConfigNotLoaded, Message: message}); err != nil {
		t.Fatal(err)
	}
	if got, want := (*texts)[0], ":warning: "+message; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func TestRemoveFirstHandoverNoticeShowsTheIncidentAndMessage(t *testing.T) {
	n, texts := capture(t, http.StatusOK)
	inc := &types.Incident{ID: "inc-1", Class: "gpu-lost", State: types.StateExpired, Target: types.Target{Node: "n1"}}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventRemoveFirstHandover, Incident: inc, Message: "Incident inc-1 ended as EXPIRED."}); err != nil {
		t.Fatal(err)
	}
	want := ":no_entry: KubeNeuron remove_first_handover: `inc-1`\n*node:* n1   *class:* gpu-lost   *state:* EXPIRED\nIncident inc-1 ended as EXPIRED.\nStep mode so far · could not be read"
	if got := (*texts)[0]; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

// WebhookURLSource is read for each delivery, and the URL it gives is the one
// kept out of a delivery error.
func TestWebhookURLSourceIsReadForEachDelivery(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
	}))
	defer server.Close()
	url := server.URL + "/services/a"
	n := New("unused")
	n.WebhookURLSource = func() string { return url }
	inc := &types.Incident{ID: "inc-1"}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventOpened, Incident: inc}); err != nil {
		t.Fatal(err)
	}
	url = server.URL + "/services/b"
	if err := n.RequestApproval(context.Background(), inc, "cordon"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(paths, " ") != "/services/a /services/b" {
		t.Fatalf("paths = %v, want /services/a then /services/b", paths)
	}

	url = "http://127.0.0.1:1/services/rotated-secret"
	err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventOpened, Incident: inc})
	if err == nil || strings.Contains(err.Error(), "rotated-secret") {
		t.Fatalf("error = %v; want a delivery error without the URL path", err)
	}
}

// hostile is what an operator, an agent or a resource may put in a value:
// mentions, a link, an entity, a backtick, quotes and control characters.
const hostile = "<!channel> <@U123> <https://evil.example|click> &amp; `x` \"q\" 'q'\nline2\x1b[31m\u202e"

// No value a message interpolates can mention, link, end a code span or add
// a line, and the reader still sees what was written.
func TestInterpolatedValuesShowAsWritten(t *testing.T) {
	n, texts := capture(t, http.StatusOK)
	inc := &types.Incident{
		ID: "inc`1", Class: types.ProblemClass("<!here>"), State: types.StateExecuting,
		Target: types.Target{Node: "n1\n*node:* other"}, ApprovalEpoch: 2,
	}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventResolved, Incident: inc, Message: "resolved: " + hostile}); err != nil {
		t.Fatal(err)
	}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventNodeKept, Node: "n`1", Message: hostile}); err != nil {
		t.Fatal(err)
	}
	if err := n.Notify(context.Background(), notify.NotifyEvent{Kind: notify.EventStoreOlder, Message: hostile}); err != nil {
		t.Fatal(err)
	}
	ac := notify.ApprovalContext{ImpactDigest: "sha256:abc", ImpactSummary: "drains " + hostile}
	if err := n.RequestApprovalWithContext(context.Background(), inc, "reboot <@U1>", ac); err != nil {
		t.Fatal(err)
	}
	for i, got := range *texts {
		if strings.ContainsAny(got, "<>\x1b\u202e") || strings.Contains(got, "\n*node:* other") {
			t.Errorf("message %d carries a raw bracket, a control character or a forged line: %q", i, got)
		}
	}
	want := []string{
		":white_check_mark: KubeNeuron resolved: `incˋ1`\n*node:* n1 *node:* other   *class:* &lt;!here&gt;   *state:* EXECUTING\n" +
			"resolved: &lt;!channel&gt; &lt;@U123&gt; &lt;https://evil.example|click&gt; &amp;amp; `x` \"q\" 'q'\nline2 [31m \nStep mode so far · could not be read",
		":no_entry: KubeNeuron: node `nˋ1` needs an operator\n" +
			"&lt;!channel&gt; &lt;@U123&gt; &lt;https://evil.example|click&gt; &amp;amp; `x` \"q\" 'q'\nline2 [31m ",
		":no_entry: &lt;!channel&gt; &lt;@U123&gt; &lt;https://evil.example|click&gt; &amp;amp; `x` \"q\" 'q'\nline2 [31m ",
		":raised_hand: KubeNeuron approval required: `incˋ1` (round 2)\n*node:* n1 *node:* other   *class:* &lt;!here&gt;   *step:* reboot &lt;@U1&gt;\n" +
			"drains &lt;!channel&gt; &lt;@U123&gt; &lt;https://evil.example|click&gt; &amp;amp; `x` \"q\" 'q'\nline2 [31m \n" +
			"Step reboot &lt;@U1&gt; does not run until someone approves it. Reject stops this repair; the incident then waits for the operator.\n" +
			"Decide with:\n```kubeneuronctl approve $'inc\\x601' --round 2 --impact-digest sha256:abc\nkubeneuronctl reject $'inc\\x601' --round 2```",
	}
	if len(*texts) != len(want) {
		t.Fatalf("%d messages, want %d", len(*texts), len(want))
	}
	for i := range want {
		if (*texts)[i] != want[i] {
			t.Errorf("message %d\n got %q\nwant %q", i, (*texts)[i], want[i])
		}
	}
}

func TestStepModeInNotice(t *testing.T) {
	n, texts := capture(t, http.StatusOK)
	for mode, want := range map[types.StepMode]string{
		types.StepDryRun: "dry run", types.StepLive: "live", types.StepMixed: "partly dry run",
		types.StepNotRecorded: "not recorded", types.StepUnreadable: "could not be read", "": "could not be read", "future": "future",
		"future\n<mode>": "future &lt;mode&gt;",
	} {
		inc := incident()
		inc.StepMode = mode
		if err := n.Notify(t.Context(), notify.NotifyEvent{Kind: notify.EventNeedsHuman, Incident: inc}); err != nil {
			t.Fatal(err)
		}
		got := (*texts)[len(*texts)-1]
		if strings.Contains(got, "no real action") || !strings.HasSuffix(got, "Step mode so far · "+want) {
			t.Errorf("mode %q: %q", mode, got)
		}
	}
}
