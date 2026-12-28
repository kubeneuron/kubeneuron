// SPDX-License-Identifier: Apache-2.0

// Package pagerduty delivers incident notifications through the PagerDuty
// Events API v2. Incidents map to PagerDuty alerts by a stable dedup key
// (the KubeNeuron incident ID): lifecycle updates re-trigger the same
// alert, needs-human raises severity to critical, and a resolved incident
// resolves the PagerDuty alert.
package pagerduty

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	// DefaultEndpoint is the public Events API v2 enqueue endpoint.
	DefaultEndpoint = "https://events.pagerduty.com/v2/enqueue"
	postTimeout     = 5 * time.Second
)

// Notifier posts Events API v2 events. RoutingKey identifies the PagerDuty
// service and is a credential: pass it via a file, never argv.
type Notifier struct {
	RoutingKey string
	// RoutingKeySource, when set, is read for each delivery instead of
	// RoutingKey, so a key changed in its Secret is used without a restart.
	RoutingKeySource func() string
	// Endpoint may be overridden for tests or PagerDuty EU; empty uses
	// DefaultEndpoint.
	Endpoint string
	// HTTPClient may be overridden in tests; nil uses a 5s-timeout client.
	HTTPClient *http.Client
}

var _ notify.Notifier = (*Notifier)(nil)

// New builds a PagerDuty notifier.
func New(routingKey string) *Notifier {
	return &Notifier{RoutingKey: routingKey}
}

type event struct {
	RoutingKey  string   `json:"routing_key"`
	EventAction string   `json:"event_action"`
	DedupKey    string   `json:"dedup_key"`
	Payload     *payload `json:"payload,omitempty"`
}

type payload struct {
	Summary       string         `json:"summary"`
	Source        string         `json:"source"`
	Severity      string         `json:"severity"`
	Component     string         `json:"component,omitempty"`
	CustomDetails map[string]any `json:"custom_details,omitempty"`
}

var eventSeverity = map[notify.EventKind]string{
	notify.EventOpened:              "warning",
	notify.EventActionTaken:         "info",
	notify.EventNeedsHuman:          "critical",
	notify.EventExpired:             "critical",
	notify.EventNodeKept:            "critical",
	notify.EventSuccessorKept:       "warning",
	notify.EventRemoveFirstHandover: "critical",
	notify.EventPoolSizeNotRecorded: "warning",
	notify.EventStoreOlder:          "critical",
	notify.EventStoreOther:          "critical",
	notify.EventConfigNotLoaded:     "warning",
}

// Notify implements notify.Notifier.
func (n *Notifier) Notify(ctx context.Context, ev notify.NotifyEvent) error {
	if ev.Kind == notify.EventStoreOlder {
		return n.post(ctx, event{
			EventAction: "trigger", DedupKey: "store-older",
			Payload: &payload{
				Summary: summaryText("", ev.Message), Source: "kubeneuron-controller", Severity: eventSeverity[ev.Kind],
				CustomDetails: withMessage(nil, ev.Message),
			},
		})
	}
	if ev.Kind == notify.EventStoreOther {
		return n.post(ctx, event{
			EventAction: "trigger", DedupKey: "store-other",
			Payload: &payload{
				Summary: summaryText("", ev.Message), Source: "kubeneuron-controller", Severity: eventSeverity[ev.Kind],
				CustomDetails: withMessage(nil, ev.Message),
			},
		})
	}
	if ev.Kind == notify.EventConfigNotLoaded {
		return n.post(ctx, event{
			EventAction: "trigger", DedupKey: "config-not-loaded",
			Payload: &payload{
				Summary: summaryText("", ev.Message), Source: "kubeneuron-controller", Severity: eventSeverity[ev.Kind],
				CustomDetails: withMessage(nil, ev.Message),
			},
		})
	}
	if ev.Kind == notify.EventNodeKept {
		return n.post(ctx, event{
			EventAction: "trigger", DedupKey: "node-kept/" + ev.Node + "/" + ev.IncidentID,
			Payload: &payload{
				Summary:       summaryText(fmt.Sprintf("KubeNeuron: node %s needs an operator", ev.Node), ": "+ev.Message, ev.Node),
				Source:        detail(ev.Node),
				Severity:      eventSeverity[ev.Kind],
				CustomDetails: withMessage(map[string]any{"incident_id": detail(ev.IncidentID)}, ev.Message),
			},
		})
	}
	if ev.Incident == nil {
		return fmt.Errorf("pagerduty: notify event %q carries no incident", ev.Kind)
	}
	if ev.Kind == notify.EventRemoveFirstHandover {
		// Its own alert, as below: the incident has ended.
		operation := ""
		if ev.Incident.RemoveFirst != nil {
			operation = ev.Incident.RemoveFirst.Operation
		}
		return n.post(ctx, event{
			RoutingKey: n.RoutingKey, EventAction: "trigger", DedupKey: "remove-first-handover/" + ev.Incident.ID + "/" + operation,
			Payload: &payload{
				Summary: summaryText(fmt.Sprintf("KubeNeuron: a node replacement of incident %s needs an operator", ev.Incident.ID), ": "+ev.Message, ev.Incident.ID),
				Source:  detail(ev.Incident.Target.Node), Severity: eventSeverity[ev.Kind],
				CustomDetails: withMessage(map[string]any{"incident_id": detail(ev.Incident.ID)}, ev.Message),
			},
		})
	}
	if ev.Kind == notify.EventSuccessorKept || ev.Kind == notify.EventPoolSizeNotRecorded {
		// Its own alert: the incident's may be resolved already, and a
		// trigger on its key would open it again.
		key, what := "successor-kept/", "a replacement machine"
		if ev.Kind == notify.EventPoolSizeNotRecorded {
			key, what = "pool-size-not-recorded/", "the node pool"
		}
		summary := summaryText(fmt.Sprintf("KubeNeuron: %s of incident %s needs an operator", what, ev.Incident.ID), ": "+ev.Message, ev.Incident.ID)
		operation := ""
		if ev.Incident.Successor != nil {
			operation = ev.Incident.Successor.Operation
		}
		return n.post(ctx, event{
			RoutingKey: n.RoutingKey, EventAction: "trigger", DedupKey: key + ev.Incident.ID + "/" + operation,
			Payload: &payload{
				Summary: summary, Source: detail(ev.Incident.Target.Node), Severity: eventSeverity[ev.Kind],
				CustomDetails: withMessage(map[string]any{"incident_id": detail(ev.Incident.ID)}, ev.Message),
			},
		})
	}
	if ev.Kind == notify.EventResolved {
		return n.post(ctx, event{
			EventAction: "resolve", DedupKey: ev.Incident.ID,
		})
	}
	heading := fmt.Sprintf("KubeNeuron %s: %s on %s", ev.Kind, ev.Incident.Class, ev.Incident.Target.Node)
	body := " (" + ev.Message + ")"
	severity := eventSeverity[ev.Kind]
	if severity == "" {
		// An unknown kind can itself be free text.
		severity = "info"
		heading, body = "", heading+body
	}
	p := n.eventPayload(ev.Incident, severity, summaryText(heading, body, string(ev.Incident.Class), ev.Incident.Target.Node))
	p.CustomDetails = withMessage(p.CustomDetails, ev.Message)
	return n.post(ctx, event{EventAction: "trigger", DedupKey: ev.Incident.ID, Payload: p})
}

// RequestApproval implements notify.Notifier. An approval request pages:
// automation is deliberately stopped until a human decides.
func (n *Notifier) RequestApproval(ctx context.Context, inc *types.Incident, stepName string) error {
	return n.RequestApprovalWithContext(ctx, inc, stepName, notify.ApprovalContext{})
}

var _ notify.ContextualNotifier = (*Notifier)(nil)

// RequestApprovalWithContext implements notify.ContextualNotifier: the impact
// summary and digest ride in custom details, where the 1024-byte summary
// limit does not cut them.
func (n *Notifier) RequestApprovalWithContext(ctx context.Context, inc *types.Incident, stepName string, ac notify.ApprovalContext) error {
	if inc == nil {
		return fmt.Errorf("pagerduty: approval request for step %q carries no incident", stepName)
	}
	approve, reject := notify.ApprovalCommands(inc.ID, inc.ApprovalEpoch, ac.ImpactDigest)
	p := n.eventPayload(inc, "critical",
		summaryText("KubeNeuron approval required", fmt.Sprintf(": step %s on %s — %s", stepName, inc.Target.Node, approve)))
	p.CustomDetails["approve"] = detail(approve)
	p.CustomDetails["reject"] = detail(reject)
	p.CustomDetails["guidance"] = detail(ac.Guidance(stepName))
	if ac.ImpactSummary != "" {
		// Lines by design: one line per fact of the preview.
		p.CustomDetails["impact"] = notify.PlainText(ac.ImpactSummary, true)
		p.CustomDetails["impact_digest"] = detail(ac.ImpactDigest)
	}
	return n.post(ctx, event{EventAction: "trigger", DedupKey: inc.ID, Payload: p})
}

// summaryLimit is the Events v2 limit of a summary, in bytes.
const summaryLimit = 1024

// cutMark ends a message cut in custom details.
const cutMark = "…"

// messageLimit bounds the message in custom details, in bytes. Encoding can
// make six bytes of one, so such a message still fits an event of 512 KB. Text
// from a playbook, such as a note, can be longer.
const messageLimit = 64 << 10

const detailsPointer = "This summary is shortened. Read the details of this event before you act."

// Older incidents can have free text even in a class, node name or ID.
var headingField = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// summaryText keeps the generated heading separate from the notice or
// approval request. Even the first sentence of a stored notice can give
// instructions. Keep them together with their conditions in custom details
// when the whole summary does not fit.
func summaryText(heading, body string, fields ...string) string {
	full := detail(heading + body)
	if len(full) > summaryLimit {
		for _, field := range fields {
			if !headingField.MatchString(field) {
				heading = ""
				break
			}
		}
	}
	return notify.Summary(full, heading, detailsPointer, summaryLimit)
}

// cutText is s within limit bytes: a longer one is cut on a character
// boundary and ends in cutMark.
func cutText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit - len(cutMark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + cutMark
}

// withMessage keeps the notice in custom details even when the summary omits it.
func withMessage(details map[string]any, message string) map[string]any {
	if message == "" {
		return details
	}
	if details == nil {
		details = map[string]any{}
	}
	details["message"] = cutText(detail(message), messageLimit)
	return details
}

// detail is a value of custom details or of a payload field: one line of
// plain text.
func detail(s string) string { return notify.PlainText(s, false) }

func (n *Notifier) eventPayload(inc *types.Incident, severity, summary string) *payload {
	p := &payload{
		Summary:  summary,
		Source:   detail(inc.Target.Node),
		Severity: severity,
		Component: func() string {
			if inc.Target.GPUUUID != "" {
				return detail(inc.Target.GPUUUID)
			}
			// A card knocked off the bus has no UUID to report, but it does
			// have a slot. "gpu" tells the person woken up nothing; the bus
			// address tells them which card to look at.
			if inc.Target.PCIAddr != "" {
				return "pci:" + detail(inc.Target.PCIAddr)
			}
			return "gpu"
		}(),
		CustomDetails: map[string]any{
			"incident_id": detail(inc.ID),
			"class":       detail(string(inc.Class)),
			"state":       detail(string(inc.State)),
			"playbook":    detail(inc.Playbook),
			"dry_run":     inc.DryRun,
		},
	}
	if inc.StepMode != "" {
		p.CustomDetails["step_mode"] = detail(string(inc.StepMode))
	}
	return p
}

// post delivers ev. Its error never carries the routing key or the path
// and query of a custom endpoint (notify.RedactError).
func (n *Notifier) post(ctx context.Context, ev event) error {
	ev.RoutingKey = n.RoutingKey
	if n.RoutingKeySource != nil {
		ev.RoutingKey = n.RoutingKeySource()
	}
	ev.DedupKey = dedupKey(ev.DedupKey)
	return notify.RedactError(n.send(ctx, ev), n.Endpoint, ev.RoutingKey)
}

// maxDedupKey is the longest dedup key the Events API v2 takes.
const maxDedupKey = 255

// dedupKey returns key as PagerDuty takes it: as it is, or its digest when it
// is longer, as a key that names a node can be. One key always gives the same
// digest, so the resolve of an incident on a node with a long name still
// finds its alert.
func dedupKey(key string) string {
	if len(key) <= maxDedupKey {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (n *Notifier) send(ctx context.Context, ev event) error {
	body, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("pagerduty: encode event: %w", err)
	}
	endpoint := n.Endpoint
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("pagerduty: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := n.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: postTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("pagerduty: post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusAccepted && (resp.StatusCode < 200 || resp.StatusCode > 299) {
		// The reason phrase is the server's text; the log carries the code.
		return fmt.Errorf("pagerduty: events API returned HTTP %d", resp.StatusCode)
	}
	return nil
}
