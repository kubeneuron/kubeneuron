// SPDX-License-Identifier: Apache-2.0

// Package webhook posts incident notifications as JSON to any HTTP
// endpoint — the integration point for chat systems, ticketing, or custom
// automation that KubeNeuron does not know about. The payload is versioned
// and additive; consumers must ignore unknown fields.
package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const postTimeout = 5 * time.Second

// Payload is the versioned wire format of one notification.
type Payload struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	// Step is set on approval requests: the playbook step awaiting a human.
	Step     string          `json:"step,omitempty"`
	Message  string          `json:"message,omitempty"`
	Incident *types.Incident `json:"incident,omitempty"`
	// Node and IncidentID are set on a node_kept notice, which carries no
	// incident: the controller's store has no record of it. Additive.
	Node       string `json:"node,omitempty"`
	IncidentID string `json:"incident_id,omitempty"`
	// Impact is set on approval requests when an impact preview was computed:
	// its short summary and the digest to bind the
	// decision to. Additive; absent when there is none.
	Impact *ImpactContext `json:"impact,omitempty"`
}

// ImpactContext is the impact preview summary carried on an approval request.
type ImpactContext struct {
	Summary string `json:"summary"`
	Digest  string `json:"digest"`
}

// Notifier posts each notification to URL. Token, when set, is sent as an
// Authorization bearer credential — pass both via files, never argv.
type Notifier struct {
	URL   string
	Token string
	// URLSource and TokenSource, when set, are read for each delivery
	// instead of URL and Token, so a key changed in the Secret is used
	// without a restart.
	URLSource, TokenSource func() string
	// HTTPClient may be overridden in tests; nil uses a 5s-timeout client.
	HTTPClient *http.Client
}

var _ notify.Notifier = (*Notifier)(nil)

// New builds a webhook notifier.
func New(url, token string) *Notifier {
	return &Notifier{URL: url, Token: token}
}

// Notify implements notify.Notifier.
func (n *Notifier) Notify(ctx context.Context, ev notify.NotifyEvent) error {
	if ev.Kind == notify.EventStoreOlder || ev.Kind == notify.EventStoreOther || ev.Kind == notify.EventConfigNotLoaded {
		return n.post(ctx, Payload{Version: 1, Kind: string(ev.Kind), Message: ev.Message})
	}
	if ev.Kind == notify.EventNodeKept {
		return n.post(ctx, Payload{
			Version: 1, Kind: string(ev.Kind), Message: ev.Message, Node: ev.Node, IncidentID: ev.IncidentID,
		})
	}
	if ev.Incident == nil {
		return fmt.Errorf("webhook: notify event %q carries no incident", ev.Kind)
	}
	return n.post(ctx, Payload{
		Version: 1, Kind: string(ev.Kind), Message: ev.Message, Incident: ev.Incident,
	})
}

// RequestApproval implements notify.Notifier.
func (n *Notifier) RequestApproval(ctx context.Context, inc *types.Incident, stepName string) error {
	return n.RequestApprovalWithContext(ctx, inc, stepName, notify.ApprovalContext{})
}

var _ notify.ContextualNotifier = (*Notifier)(nil)

// RequestApprovalWithContext implements notify.ContextualNotifier.
func (n *Notifier) RequestApprovalWithContext(ctx context.Context, inc *types.Incident, stepName string, ac notify.ApprovalContext) error {
	if inc == nil {
		return fmt.Errorf("webhook: approval request for step %q carries no incident", stepName)
	}
	approve, reject := notify.ApprovalCommands(inc.ID, inc.ApprovalEpoch, ac.ImpactDigest)
	payload := Payload{
		Version: 1, Kind: "approval_required", Step: stepName,
		Message:  "approve with: " + approve + "\nreject with: " + reject + "\n" + ac.Guidance(stepName),
		Incident: inc,
	}
	if ac.ImpactSummary != "" {
		payload.Impact = &ImpactContext{Summary: ac.ImpactSummary, Digest: ac.ImpactDigest}
	}
	return n.post(ctx, payload)
}

// post delivers payload. Its error never carries the endpoint URL or the
// token: either may be the credential (notify.RedactError).
func (n *Notifier) post(ctx context.Context, payload Payload) error {
	url, token := n.URL, n.Token
	if n.URLSource != nil {
		url = n.URLSource()
	}
	if n.TokenSource != nil {
		token = n.TokenSource()
	}
	return notify.RedactError(n.send(ctx, url, token, payload), url, token)
}

// Delivery errors preserve cancellation and timeout checks without exposing
// a client error or a receiver-supplied reason phrase.
type deliveryError struct {
	stage string
	cause error
}

func (e deliveryError) Error() string        { return "webhook: " + e.stage }
func (e deliveryError) Is(target error) bool { return errors.Is(e.cause, target) }

func (n *Notifier) send(ctx context.Context, url, token string, payload Payload) error {
	// A delivery, including a retried approval for an older incident, carries
	// the same recovery reasons as an ordinary incident read.
	payload.Incident = types.WithholdRecordDetails(payload.Incident)
	body, err := json.Marshal(payload)
	if err != nil {
		return deliveryError{"could not encode notification", err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return deliveryError{"could not build request", err}
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := n.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: postTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return deliveryError{"request failed", err}
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhook: endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}
