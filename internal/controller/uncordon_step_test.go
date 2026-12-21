// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// uncordonReleasePlatform answers ReleaseCordonOwners from its fields.
type uncordonReleasePlatform struct {
	basePlatform
	released  bool
	remaining int
	err       error
}

func (p *uncordonReleasePlatform) ReleaseCordonOwners(context.Context, string, []string) (bool, int, error) {
	return p.released, p.remaining, p.err
}

// refusedUncordon is a release the Kubernetes API answered and did not take.
func refusedUncordon(answer string) error {
	return fmt.Errorf("%w: %w", platform.ErrNodeChangeRefused, errors.New(answer))
}

// The uncordon step fails when the platform could not release the cordon, and
// says "nothing to release" only when the platform reports nothing of this
// incident's on the node. It says the node stays cordoned only when the API
// refused the write; a release without an answer may have landed.
func TestUncordonStepFailsWhenTheReleaseFails(t *testing.T) {
	refused := refusedUncordon("the cordon of node gpu-1 changed under every attempt to release it")
	for name, tc := range map[string]struct {
		platform   *uncordonReleasePlatform
		wantErr    error
		wantOutput string
	}{
		"refused write": {platform: &uncordonReleasePlatform{err: refused}, wantErr: errNodeStaysCordoned},
		"write timed out": {platform: &uncordonReleasePlatform{err: fmt.Errorf("patching gpu-1: %w", context.DeadlineExceeded)},
			wantErr: errUncordonUnfinished},
		"server error": {platform: &uncordonReleasePlatform{err: errors.New("the server is currently unable to handle the request")},
			wantErr: errUncordonUnfinished},
		"failed read": {platform: &uncordonReleasePlatform{err: errors.New("reading gpu-1 before releasing its cordon: etcd is not ready")},
			wantErr: errUncordonUnfinished},
		"released":     {platform: &uncordonReleasePlatform{released: true}, wantOutput: "uncordoned gpu-1"},
		"nothing held": {platform: &uncordonReleasePlatform{}, wantOutput: "no cordon of this incident's left to release on gpu-1"},
	} {
		t.Run(name, func(t *testing.T) {
			c := &Controller{platform: tc.platform, log: slog.New(slog.DiscardHandler)}
			inc := &types.Incident{ID: "inc-1"}
			res, err := c.uncordonForIncident(context.Background(), inc, "gpu-1", "kubeneuron: ecc-dbe (inc-1)", "uncordon")
			if tc.wantErr != nil {
				other := errNodeStaysCordoned
				if tc.wantErr == errNodeStaysCordoned {
					other = errUncordonUnfinished
				}
				if !errors.Is(err, tc.wantErr) || errors.Is(err, other) || res != nil {
					t.Fatalf("result=%v err=%v, want a failed step with %q", res, err, tc.wantErr)
				}
				if errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("err=%v carries the platform's error", err)
				}
				return
			}
			if err != nil || res == nil || !res.OK || res.Output != tc.wantOutput {
				t.Fatalf("result=%+v err=%v, want ok %q", res, err, tc.wantOutput)
			}
		})
	}
}

// ownerSetPlatform answers ReleaseCordonOwners as the Kubernetes platform
// does for a node that stays cordoned: it takes the given owners off the
// node's owner set and reports the owners left. Owners it was given that are
// not in the set change nothing, and the answer is the same.
type ownerSetPlatform struct {
	basePlatform
	owners []string
}

func (p *ownerSetPlatform) ReleaseCordonOwners(_ context.Context, _ string, owners []string) (bool, int, error) {
	p.owners = slices.DeleteFunc(p.owners, func(o string) bool { return slices.Contains(owners, o) })
	return len(p.owners) == 0, len(p.owners), nil
}

// An uncordon step on a node other remediations still hold succeeds and says
// that the incident holds no cordon on the node, whether the incident was one
// of the node's owners or not: the platform gives the same answer for both,
// so the step and the log say only what is true in both.
func TestUncordonStepOnANodeOthersStillHold(t *testing.T) {
	const want = "this incident holds no cordon on gpu-1 now; 2 other remediation(s) still hold it, so it stays cordoned"
	for name, owners := range map[string][]string{
		"incident was an owner":     {"inc-a", "inc-1", "inc-b"},
		"incident was not an owner": {"inc-a", "inc-b"},
	} {
		t.Run(name, func(t *testing.T) {
			p := &ownerSetPlatform{owners: slices.Clone(owners)}
			var logs bytes.Buffer
			c := &Controller{platform: p, log: slog.New(slog.NewTextHandler(&logs, nil))}
			inc := &types.Incident{ID: "inc-1"}
			res, err := c.uncordonForIncident(context.Background(), inc, "gpu-1", "kubeneuron: ecc-dbe (inc-1)", "uncordon")
			if err != nil || res == nil || !res.OK || res.Output != want {
				t.Fatalf("result=%+v err=%v, want ok %q", res, err, want)
			}
			if !slices.Equal(p.owners, []string{"inc-a", "inc-b"}) {
				t.Fatalf("owners left %v, want [inc-a inc-b]", p.owners)
			}
			line := logs.String()
			if !strings.Contains(line, `msg="this incident holds no cordon on a node other remediations still hold"`) ||
				!strings.Contains(line, "remaining_holders=2") || strings.Contains(line, "released") {
				t.Fatalf("log line %q", line)
			}
		})
	}
}

// A refused release fails the step in KubeNeuron's words: the audit and the
// channels say the node stays cordoned, and what the API server answered —
// which can be an admission policy's own message — is in the controller log
// only.
func TestARefusedUncordonFailsTheStepInOurWords(t *testing.T) {
	const policyText = "ValidatingAdmissionPolicy 'keep-cordon-7' denied request: owner-team-x Bearer PRIVATE"
	uncordonStepFailsInOurWords(t, refusedUncordon(`nodes "n1" is invalid: `+policyText),
		"the node could not be uncordoned and stays cordoned",
		"node n1 could not be uncordoned and stays cordoned")
}

// A release whose write got no answer may have landed, so the step's failure
// does not say the node stays cordoned; the answer is in the log only.
func TestAnUnansweredUncordonFailsTheStepWithoutClaimingTheNodesState(t *testing.T) {
	uncordonStepFailsInOurWords(t, fmt.Errorf("patching n1: keep-cordon-7 proxy: token=PRIVATE %w", context.DeadlineExceeded),
		"the uncordon of the node was not confirmed; the node may still be cordoned",
		"the uncordon of node n1 was not confirmed; the node may still be cordoned")
}

// uncordonStepFailsInOurWords runs an uncordon step whose release fails with
// releaseErr, whose text holds keep-cordon-7, and checks the failed step's
// result and detail and that keep-cordon-7 reached the log and nothing else.
func uncordonStepFailsInOurWords(t *testing.T, releaseErr error, wantResult, wantDetail string) {
	t.Helper()
	ctx := context.Background()
	step := &playbook.Step{Name: "uncordon", Action: "platform.uncordon"}
	c, st, notifier := executionRig(t, []playbook.Step{*step})
	c.platform = &uncordonReleasePlatform{err: releaseErr}
	logs := &jsonLog{}
	c.log = logs.logger()
	inc := rigIncident()
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := c.transitionWithRepairStep(ctx, mustIncident(t, st, inc.ID), types.StateExecuting, "system",
		step.Name, auditStepStartResult(step.Action), nil, step.Action, false); err != nil {
		t.Fatal(err)
	}
	c.runStep(ctx, c.runtime.Load().Engine, mustIncident(t, st, inc.ID), step)

	entries := trail(t, st, inc.ID)
	want := types.FailedStepPrefix + wantResult
	failed := false
	for _, e := range entries {
		failed = failed || (e.Action == "uncordon" && e.Result == want &&
			e.Params[types.AuditDetailParam] == wantDetail)
		for k, v := range e.Params {
			if strings.Contains(v, "keep-cordon-7") || strings.Contains(e.Result, "keep-cordon-7") {
				t.Fatalf("the API server's answer reached the audit (%s, %s=%q): %s", e.Result, k, v, dump(entries))
			}
		}
	}
	if !failed {
		t.Fatalf("no failed uncordon step %q in %s", want, dump(entries))
	}
	if notifier.hasMessage("keep-cordon-7") {
		t.Fatal("the API server's answer reached a notification")
	}
	logs.requireStepCause(t, inc.ID, step.Name, "keep-cordon-7")
	if strings.Contains(logs.String(), "PRIVATE") || !strings.Contains(logs.String(), "[redacted]") {
		t.Fatalf("unfiltered release failure:\n%s", logs.String())
	}
}
