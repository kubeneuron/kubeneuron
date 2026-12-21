// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// requestNamespace scopes the request IDs this provider derives: a resent
// delete carries the same ID, so Compute Engine runs it once.
var requestNamespace = uuid.MustParse("7d0f6a3e-5b0c-4d43-9a43-2b6f5d1c9e10")

func requestID(parts ...string) string {
	key := ""
	for _, p := range parts {
		key += p + "\x00"
	}
	return uuid.NewSHA1(requestNamespace, []byte(key)).String()
}

// errFixedPoolRemoveFirst refuses Replace on a fixed-size pool: its size
// would have to be set back in a second call, and Replace records nothing of
// the first one. Such a pool is replaced through a plan the controller keeps
// (PlanRemoveFirst), or by adding first.
var errFixedPoolRemoveFirst = errors.New("a fixed-size GKE node pool is replaced remove-first only through a recorded plan")

var _ cloud.RemoveFirstChecker = (*Provider)(nil)

// The platform passes the controller's intents, Gone among them, to a
// provider with this method.
var _ interface {
	ReplaceWithIntents(context.Context, string, removefirst.Intents) (string, error)
} = (*Provider)(nil)

// CheckRemoveFirst refuses, before the node is cordoned, the pools no
// remove-first replacement can serve: Autopilot, and a fixed-size pool whose
// zones differ in size or are smaller than GKE's record. A fixed-size pool is
// served by PlanRemoveFirst, an autoscaled one by Replace. A node already gone
// is no refusal: Replace finds the replacement finished.
func (p *Provider) CheckRemoveFirst(ctx context.Context, instanceID string) error {
	t, c, err := p.resolve(ctx, instanceID)
	if errors.Is(err, errGone) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Autopilot {
		return &removefirst.PoolRestriction{Reason: "GKE Autopilot manages its nodes; KubeNeuron only observes them"}
	}
	if !t.pool.Autoscaling {
		return p.fixedPoolSize(ctx, t.pool)
	}
	return nil
}

// Replace deletes the node's instance from its node pool's managed instance
// group, on a pool under the cluster autoscaler only: the autoscaler decides
// whether another comes. The controller has already cordoned and drained the
// node: GKE does neither. A fixed-size pool is replaced only by adding first
// (ReplaceWithSuccessor) or through a plan (PlanRemoveFirst), and Replace
// refuses it before any change. An
// instance already gone is a finished replacement.
func (p *Provider) Replace(ctx context.Context, instanceID string) error {
	_, err := p.ReplaceNamedWithIntent(ctx, instanceID, nil)
	return err
}

// ReplaceNamedWithIntent is Replace that calls record with the node pool and
// the instance after its checks and immediately before the delete, so the
// controller keeps which machine it removes. Where Replace changes nothing,
// nothing is recorded. It names no successor: that is the autoscaler's.
func (p *Provider) ReplaceNamedWithIntent(ctx context.Context, instanceID string, record func(pool, machine, successor string) error) (string, error) {
	return p.ReplaceWithIntents(ctx, instanceID, removefirst.Intents{Delete: record})
}

// ReplaceWithIntents is ReplaceNamedWithIntent with the intents' Gone run
// where the instance is found already gone. A GKE pool is never grown here,
// so Grow does not run.
func (p *Provider) ReplaceWithIntents(ctx context.Context, instanceID string, intents removefirst.Intents) (string, error) {
	record := intents.Delete
	t, c, err := p.resolve(ctx, instanceID)
	if errors.Is(err, errGone) {
		if intents.Gone != nil {
			intents.Gone()
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if c.Autopilot {
		return "", fmt.Errorf("gcp: GKE Autopilot manages its nodes; KubeNeuron only observes them")
	}
	if !t.pool.Autoscaling {
		return "", fmt.Errorf("gcp: node pool %s: %w", t.pool.Name, errFixedPoolRemoveFirst)
	}
	ops, err := p.api.Operations(ctx)
	if err != nil {
		return "", &mutation.Failure{Reason: "gcp: listing GKE operations failed", Cause: err}
	}
	if op, ok := p.running(ops, t.pool.Name); ok {
		return "", fmt.Errorf("gcp: node pool %s has GKE operation %s running (%s); waiting", t.pool.Name, op.Name, op.Type)
	}
	// One its group already deletes, as the cluster autoscaler does with a
	// node it no longer needs, or changes otherwise, is not deleted again: a
	// delete refused then could not be told from one that runs. OpenRepair
	// holds the step for it before; this is the check at the delete. One its
	// group does not list, resolve has refused.
	if a := t.member.Action; a != "NONE" {
		return "", fmt.Errorf("gcp: node pool %s: its instance group is acting on instance %s (%s); waiting", t.pool.Name, t.name, a)
	}
	if record != nil {
		if err := record(t.pool.Name, t.name, ""); err != nil {
			return "", err
		}
	}
	if err := p.api.DeleteInstances(ctx, t.group, []string{t.name}, requestID("replace", t.id())); err != nil {
		// A refused delete of an instance that its group and Compute Engine
		// both no longer have is a finished replacement, as is one gone
		// before the checks. After any other error the delete may have been
		// accepted and still run: the record stays for the sweep.
		if errors.Is(err, removefirst.ErrRefused) {
			if state, _ := p.ObserveRemoveFirstDelete(ctx, instanceID, t.pool.Name, t.name); state == removefirst.Deleted {
				if intents.Gone != nil {
					intents.Gone()
				}
				return "", nil
			}
		}
		return "", &mutation.Failure{Reason: fmt.Sprintf("gcp: deleting instance %s from node pool %s failed", t.name, t.pool.Name), Cause: err}
	}
	return "", nil
}
