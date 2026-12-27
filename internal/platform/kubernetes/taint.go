// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// DegradedTaintKey marks a node with an open KubeNeuron incident. The key is
// namespaced to this product, which is also how ownership is established: the
// janitor removes only this key, so a taint somebody else placed for their own
// reasons is never touched.
const DegradedTaintKey = "kubeneuron.io/degraded"

// taintPatchAttempts bounds the read-modify-write retry below. Node taints are
// an atomic list in the API, so writing one means writing all of them; the
// retry exists for the case where somebody else (a node autoscaler, a device
// plugin) wrote the same list between our read and our write.
const taintPatchAttempts = 4

var _ platform.NodeTainter = (*Platform)(nil)

// ApplyDegradedTaint puts the degraded mark on the node, leaving every other
// taint exactly as it was.
//
// The write is a JSON Patch whose first operation TESTS the resourceVersion we
// read. Taints carry no patch-merge strategy — they are an atomic list — so any
// write replaces the whole list, and a plain read-modify-write would silently
// erase a taint another controller added a millisecond earlier. The test turns
// that race into a rejected patch and a retry. It also keeps this on the
// `patch` verb: the controller has never held `update` on nodes and does not
// need it to gain a scheduling hint.
func (p *Platform) ApplyDegradedTaint(ctx context.Context, node, value, effect string) error {
	desired := corev1.Taint{Key: DegradedTaintKey, Value: value, Effect: corev1.TaintEffect(effect)}
	return p.rewriteTaints(ctx, node, nil, func(current []corev1.Taint) ([]corev1.Taint, bool) {
		out := make([]corev1.Taint, 0, len(current)+1)
		for _, taint := range current {
			if taint.Key == DegradedTaintKey {
				if taint.Value == desired.Value && taint.Effect == desired.Effect {
					return nil, false // already exactly right: write nothing
				}
				continue // ours, but stale (effect changed in config): replace it
			}
			out = append(out, taint)
		}
		return append(out, desired), true
	})
}

// RemoveDegradedTaint clears the mark, and is a no-op on a node that never
// carried one — the janitor calls it against whatever the cluster reports, so
// it must be safe to call about a node somebody already cleaned up.
//
// The owner and unknown records go in the same write: left behind, a stale
// owner would join the next incident's record and, once retention pruned it,
// keep that incident's taint for a human.
func (p *Platform) RemoveDegradedTaint(ctx context.Context, node string) error {
	return p.rewriteTaints(ctx, node, degradedRecordRemoveOps, func(current []corev1.Taint) ([]corev1.Taint, bool) {
		out := make([]corev1.Taint, 0, len(current))
		for _, taint := range current {
			if taint.Key == DegradedTaintKey {
				continue
			}
			out = append(out, taint)
		}
		if len(out) == len(current) {
			return nil, false
		}
		return out, true
	})
}

// rewriteTaints reads the node, lets mutate compute the desired taint list, and
// writes it back under an optimistic-concurrency test. mutate returning false
// means the node is already as it should be and nothing is written at all —
// which is what makes both callers cheap enough for a janitor to run on every
// reconcile tick.
//
// extra, when set, adds annotation ops to the same write.
func (p *Platform) rewriteTaints(ctx context.Context, node string, extra func(*corev1.Node) []map[string]any, mutate func([]corev1.Taint) ([]corev1.Taint, bool)) error {
	var lastErr error
	for range taintPatchAttempts {
		// Deliberately the live object, not the informer cache: the cache's
		// resourceVersion may be stale, and a stale version here does not
		// produce a wrong write (the test rejects it) but does produce a
		// guaranteed retry.
		current, err := p.client.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
		if err != nil {
			return err
		}
		desired, changed := mutate(current.Spec.Taints)
		if !changed {
			return nil
		}
		// "add" on an existing object member replaces it (RFC 6902), so this
		// works whether or not the node already declares any taints.
		ops := []map[string]any{
			{"op": "test", "path": "/metadata/resourceVersion", "value": current.ResourceVersion},
			{"op": "add", "path": "/spec/taints", "value": desired},
		}
		if extra != nil {
			ops = append(ops, extra(current)...)
		}
		patch, err := json.Marshal(ops)
		if err != nil {
			return err
		}
		_, err = p.client.CoreV1().Nodes().Patch(ctx, node, k8stypes.JSONPatchType, patch, metav1.PatchOptions{})
		if err == nil {
			return nil
		}
		if apierrors.IsForbidden(err) {
			return nodeChangeRefused{err}
		}
		// A failed test op comes back 422 (Invalid); a genuine write conflict
		// comes back 409. Both mean "somebody else moved the taints" — re-read
		// and recompute rather than forcing our list over theirs.
		if !apierrors.IsInvalid(err) && !apierrors.IsConflict(err) {
			return err
		}
		lastErr = err
	}
	// An admission policy that refuses the write answers 422 as well, so this
	// is a refusal as often as a node that kept moving.
	return nodeChangeRefused{fmt.Errorf("taints on node %s changed under every attempt to rewrite them: %w", node, lastErr)}
}

// DegradedTaintedNodes lists the nodes currently carrying the degraded mark.
//
// Served from the informer cache when it has synced, like CordonedNodes and for
// the same reason: this runs on every janitor pass, and the staleness is
// harmless — a taint the cache misses this pass it sees the next, and both the
// apply and the remove paths re-read live before writing.
func (p *Platform) DegradedTaintedNodes(ctx context.Context) ([]string, error) {
	nodes, err := p.listNodesForJanitor(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, node := range nodes {
		if hasDegradedTaint(node.Spec.Taints) {
			out = append(out, node.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

func hasDegradedTaint(taints []corev1.Taint) bool {
	for _, taint := range taints {
		if taint.Key == DegradedTaintKey {
			return true
		}
	}
	return false
}

// degradedOwnersAnnotation records which incidents put the degraded taint on
// the node, as a JSON array of incident IDs. See platform.DegradedTaintOwnership.
const degradedOwnersAnnotation = "kubeneuron.io/degraded-owners"

// degradedUnknownAnnotation records that the janitor kept the degraded taint
// because the controller's store has no record of the incident behind it. It
// stops every later pass from removing the taint or notifying again.
const degradedUnknownAnnotation = "kubeneuron.io/degraded-unknown"

var _ platform.DegradedTaintOwnership = (*Platform)(nil)

// UpdateDegradedTaintOwners implements platform.DegradedTaintOwnership.
func (p *Platform) UpdateDegradedTaintOwners(ctx context.Context, node string, add, drop []string) error {
	_, err := p.changeNode(ctx, node, "recording the owners of its degraded taint", func(current *corev1.Node) (bool, error) {
		if !hasDegradedTaint(current.Spec.Taints) {
			return false, nil
		}
		raw, present := current.Annotations[degradedOwnersAnnotation]
		owners, err := decodeCordonOwners(raw)
		if err != nil {
			return false, fmt.Errorf("reading the degraded-taint owners of %s: %w", node, err)
		}
		updated := slices.DeleteFunc(slices.Clone(owners), func(o string) bool { return slices.Contains(drop, o) })
		for _, owner := range add {
			if !slices.Contains(updated, owner) {
				updated = append(updated, owner)
			}
		}
		if present && slices.Equal(updated, owners) {
			return false, nil
		}
		ops := ownerSetGuardFor(current, degradedOwnersAnnotation, raw, present)
		ops = append(ops, setAnnotationOp(degradedOwnersAnnotation, encodeCordonOwners(updated)))
		return true, p.jsonPatchNode(ctx, node, ops)
	})
	return err
}

// SnapshotDegradedOwners returns the owners seen in the pass's node listing.
// Missing or malformed records require the normal per-node reconciliation path.
func (p *Platform) SnapshotDegradedOwners(ctx context.Context) map[string][]string {
	nodes, _ := ctx.Value(janitorSnapshotKey{}).([]*corev1.Node)
	out := make(map[string][]string)
	for _, node := range nodes {
		if !hasDegradedTaint(node.Spec.Taints) {
			continue
		}
		owners, err := decodeCordonOwners(node.Annotations[degradedOwnersAnnotation])
		if err == nil {
			sort.Strings(owners)
			out[node.Name] = owners
		}
	}
	return out
}

// DegradedTaintOwners implements platform.DegradedTaintOwnership.
//
// The cache is enough for every caller: a stale read can only miss a record
// written a moment ago, and each write re-reads the node live.
func (p *Platform) DegradedTaintOwners(ctx context.Context, node string) ([]string, bool, bool, error) {
	current, err := p.cachedNode(ctx, node)
	if err != nil {
		return nil, false, false, err
	}
	raw, recorded := current.Annotations[degradedOwnersAnnotation]
	owners, err := decodeCordonOwners(raw)
	if err != nil {
		return nil, false, false, fmt.Errorf("reading the degraded-taint owners of %s: %w", node, err)
	}
	_, unknown := current.Annotations[degradedUnknownAnnotation]
	return owners, recorded, unknown, nil
}

// MarkDegradedTaintUnknown implements platform.DegradedTaintOwnership.
func (p *Platform) MarkDegradedTaintUnknown(ctx context.Context, node string) (bool, error) {
	return p.changeNode(ctx, node, "keeping its degraded taint", func(current *corev1.Node) (bool, error) {
		if !hasDegradedTaint(current.Spec.Taints) {
			return false, nil
		}
		if _, kept := current.Annotations[degradedUnknownAnnotation]; kept {
			return false, nil
		}
		ops := ownerSetGuardFor(current, degradedUnknownAnnotation, "", false)
		ops = append(ops, setAnnotationOp(degradedUnknownAnnotation, "true"))
		return true, p.jsonPatchNode(ctx, node, ops)
	})
}

// ForgetDegradedTaintUnknown implements platform.DegradedTaintOwnership.
func (p *Platform) ForgetDegradedTaintUnknown(ctx context.Context, node string) error {
	_, err := p.changeNode(ctx, node, "forgetting its kept degraded taint", func(current *corev1.Node) (bool, error) {
		value, present := current.Annotations[degradedUnknownAnnotation]
		if !present {
			return false, nil
		}
		return true, p.jsonPatchNode(ctx, node, []map[string]any{
			annotationTestOp(degradedUnknownAnnotation, value, true),
			{"op": "remove", "path": "/metadata/annotations/" + escapeJSONPointer(degradedUnknownAnnotation)},
		})
	})
	return err
}

// SnapshotStaleDegradedRecords lists the nodes eligible for record cleanup
// in this pass, including any the sweep did not reach before a write failed.
// It reports false if the janitor did not pin a node list.
func (p *Platform) SnapshotStaleDegradedRecords(ctx context.Context) ([]string, bool) {
	nodes, ok := ctx.Value(janitorSnapshotKey{}).([]*corev1.Node)
	if !ok {
		return nil, false
	}
	var stale []string
	for _, node := range nodes {
		if staleDegradedRecords(node) {
			stale = append(stale, node.Name)
		}
	}
	return stale, true
}

// ClearDegradedTaintRecords implements platform.DegradedTaintOwnership.
func (p *Platform) ClearDegradedTaintRecords(ctx context.Context) ([]string, error) {
	nodes, err := p.listNodesForJanitor(ctx)
	if err != nil {
		return nil, err
	}
	// A node whose write the API does not take keeps its records, and the
	// others are still cleared: the refusals come back together, each one
	// naming its node.
	var cleared []string
	var refused []error
	for _, cached := range nodes {
		if !staleDegradedRecords(cached) {
			continue
		}
		name := cached.Name
		try, outcome := platform.NodeTurn(ctx, name)
		if !try {
			continue
		}
		done, err := p.changeNode(ctx, name, "clearing the records of its degraded taint", func(current *corev1.Node) (bool, error) {
			if !staleDegradedRecords(current) {
				return false, nil
			}
			// The taint list is pinned with the records: a taint applied
			// since this read fails the patch, and the next attempt sees it.
			ops := []map[string]any{{"op": "test", "path": "/spec/taints", "value": current.Spec.Taints}}
			if len(current.Spec.Taints) == 0 {
				ops = nil
			}
			ops = append(ops, degradedRecordRemoveOps(current)...)
			return true, p.jsonPatchNode(ctx, name, ops)
		})
		outcome(err)
		if errors.Is(err, platform.ErrNodeChangeRefused) {
			refused = append(refused, platform.NodeChangeRefused{Node: name, Err: err})
			continue
		}
		if err != nil {
			return cleared, errors.Join(append(refused, err)...)
		}
		if done {
			cleared = append(cleared, name)
		}
	}
	return cleared, errors.Join(refused...)
}

// staleDegradedRecords reports a node that carries the degraded-taint records
// but not the taint.
func staleDegradedRecords(node *corev1.Node) bool {
	if hasDegradedTaint(node.Spec.Taints) {
		return false
	}
	_, owners := node.Annotations[degradedOwnersAnnotation]
	_, unknown := node.Annotations[degradedUnknownAnnotation]
	return owners || unknown
}

// degradedRecordRemoveOps removes the owner and unknown records the node
// carries, each pinned to the value read.
func degradedRecordRemoveOps(node *corev1.Node) []map[string]any {
	var ops []map[string]any
	for _, ann := range []string{degradedOwnersAnnotation, degradedUnknownAnnotation} {
		if value, present := node.Annotations[ann]; present {
			ops = append(ops, annotationTestOp(ann, value, true), map[string]any{
				"op": "remove", "path": "/metadata/annotations/" + escapeJSONPointer(ann),
			})
		}
	}
	return ops
}

// ownerSetGuardFor is ownerSetGuard for any annotation: it creates the
// annotation map when the node has none, and otherwise pins the value read.
func ownerSetGuardFor(current *corev1.Node, key, raw string, present bool) []map[string]any {
	if len(current.Annotations) == 0 {
		return []map[string]any{
			{"op": "test", "path": "/metadata/annotations", "value": nil},
			{"op": "add", "path": "/metadata/annotations", "value": map[string]string{}},
		}
	}
	return []map[string]any{annotationTestOp(key, raw, present)}
}

// cachedNode reads a node from the informer cache once synced, and live
// otherwise.
func (p *Platform) cachedNode(ctx context.Context, node string) (*corev1.Node, error) {
	if lp := p.nodeLister.Load(); lp != nil {
		if cached, err := (*lp).Get(node); err == nil {
			return cached, nil
		}
	}
	return p.client.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
}
