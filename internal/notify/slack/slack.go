// SPDX-License-Identifier: Apache-2.0

// Package slack notifies a Slack channel through an incoming webhook.
// Messages are plain Block Kit sections; interactive Approve/Reject buttons
// (which need a Slack app, a signing secret, and the interaction receiver)
// remain future work — approval requests link to the kubeneuronctl command
// instead.
package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const postTimeout = 5 * time.Second

// Notifier posts to Slack via an incoming webhook URL. The URL embeds the
// destination channel and is a credential: pass it via a file, never argv.
type Notifier struct {
	WebhookURL string
	// WebhookURLSource, when set, is read for each delivery instead of
	// WebhookURL, so a URL changed in its Secret is used without a restart.
	WebhookURLSource func() string
	// HTTPClient may be overridden in tests; nil uses a 5s-timeout client.
	HTTPClient *http.Client
}

var _ notify.Notifier = (*Notifier)(nil)

// New builds a Slack notifier.
func New(webhookURL string) *Notifier {
	return &Notifier{WebhookURL: webhookURL}
}

var eventEmoji = map[notify.EventKind]string{
	notify.EventOpened:              ":rotating_light:",
	notify.EventActionTaken:         ":gear:",
	notify.EventResolved:            ":white_check_mark:",
	notify.EventNeedsHuman:          ":no_entry:",
	notify.EventExpired:             ":hourglass:",
	notify.EventNodeKept:            ":no_entry:",
	notify.EventSuccessorKept:       ":no_entry:",
	notify.EventRemoveFirstHandover: ":no_entry:",
	notify.EventPoolSizeNotRecorded: ":warning:",
	notify.EventStoreOlder:          ":no_entry:",
	notify.EventStoreOther:          ":no_entry:",
	notify.EventConfigNotLoaded:     ":warning:",
}

// Notify implements notify.Notifier.
func (n *Notifier) Notify(ctx context.Context, ev notify.NotifyEvent) error {
	if ev.Kind == notify.EventStoreOlder || ev.Kind == notify.EventStoreOther || ev.Kind == notify.EventConfigNotLoaded {
		return n.post(ctx, eventEmoji[ev.Kind]+" "+text(ev.Message))
	}
	if ev.Kind == notify.EventNodeKept {
		return n.post(ctx, fmt.Sprintf("%s KubeNeuron: node `%s` needs an operator\n%s", eventEmoji[ev.Kind], code(ev.Node), text(ev.Message)))
	}
	if ev.Incident == nil {
		return fmt.Errorf("slack: notify event %q carries no incident", ev.Kind)
	}
	emoji := eventEmoji[ev.Kind]
	header := fmt.Sprintf("%s KubeNeuron %s: `%s`", emoji, ev.Kind, code(ev.Incident.ID))
	body := fmt.Sprintf("*node:* %s   *class:* %s   *state:* %s\n%s",
		field(ev.Incident.Target.Node), field(string(ev.Incident.Class)), field(string(ev.Incident.State)), text(ev.Message))
	mode := ev.Incident.StepMode
	if mode == "" {
		// A failed history read leaves the machine field out of a notice.
		mode = types.StepUnreadable
	}
	body += "\nStep mode so far · " + field(mode.Label())
	return n.post(ctx, header+"\n"+body)
}

// RequestApproval implements notify.Notifier.
func (n *Notifier) RequestApproval(ctx context.Context, inc *types.Incident, stepName string) error {
	return n.RequestApprovalWithContext(ctx, inc, stepName, notify.ApprovalContext{})
}

var _ notify.ContextualNotifier = (*Notifier)(nil)

// RequestApprovalWithContext implements notify.ContextualNotifier: the impact
// summary goes between the headline and the commands.
func (n *Notifier) RequestApprovalWithContext(ctx context.Context, inc *types.Incident, stepName string, ac notify.ApprovalContext) error {
	if inc == nil {
		return fmt.Errorf("slack: approval request for step %q carries no incident", stepName)
	}
	approve, reject := notify.ApprovalCommands(inc.ID, inc.ApprovalEpoch, ac.ImpactDigest)
	msg := fmt.Sprintf(":raised_hand: KubeNeuron approval required: `%s` (round %d)\n*node:* %s   *class:* %s   *step:* %s",
		code(inc.ID), inc.ApprovalEpoch, field(inc.Target.Node), field(string(inc.Class)), field(stepName))
	if ac.ImpactSummary != "" {
		msg += "\n" + text(ac.ImpactSummary)
	}
	msg += "\n" + field(ac.Guidance(stepName)) + "\nDecide with:\n```" + code(approve) + "\n" + code(reject) + "```"
	return n.post(ctx, msg)
}

// Slack reads a message as mrkdwn: '&', '<' and '>' start an entity, a
// mention (<!channel>, <@U…>) or a link (<url|label>), and a backtick ends a
// code span. Every value a message interpolates goes through one of the
// three functions below, so that it shows as written and can do none of
// these. Slack documents the three escapes; it has none for a backtick, so a
// backtick inside a code span is shown as a modifier grave accent (ˋ).

// text escapes a value of several lines.
func text(s string) string { return escape(notify.PlainText(s, true)) }

// field escapes a value of one line.
func field(s string) string { return escape(notify.PlainText(s, false)) }

// code escapes a value shown between backticks.
func code(s string) string {
	return strings.ReplaceAll(escape(notify.PlainText(s, true)), "`", "\u02cb")
}

var mrkdwnEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func escape(s string) string { return mrkdwnEscaper.Replace(s) }

// post delivers text. Its error never carries the webhook URL: the URL is
// the credential (notify.RedactError).
func (n *Notifier) post(ctx context.Context, text string) error {
	url := n.WebhookURL
	if n.WebhookURLSource != nil {
		url = n.WebhookURLSource()
	}
	return notify.RedactError(n.send(ctx, url, text), url)
}

func (n *Notifier) send(ctx context.Context, url, text string) error {
	payload, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, postTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := n.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: postTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("slack: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// The body and the reason phrase are Slack's text; the retry and
	// dead-letter log lines carry the status code only.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("slack: webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}
