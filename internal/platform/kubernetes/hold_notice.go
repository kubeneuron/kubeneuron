// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
)

const (
	cordonPendingAnnotation   = "kubeneuron.io/cordon-unknown-pending"
	degradedPendingAnnotation = "kubeneuron.io/degraded-unknown-pending"
)

var degradedAnnotations = []string{degradedOwnersAnnotation, degradedUnknownAnnotation, degradedPendingAnnotation}

// A cordon can have several independent holds. Never replace another
// owner's pending notice with a stale copy from before its acceptance.
func pendingCordons(n *corev1.Node) (map[string]string, error) {
	var tokens map[string]string
	if raw, ok := n.Annotations[cordonPendingAnnotation]; ok {
		if err := json.Unmarshal([]byte(raw), &tokens); err != nil || tokens == nil {
			return nil, fmt.Errorf("invalid pending cordon notices on %s", n.Name)
		}
	}
	return tokens, nil
}

func pendingCordonOps(n *corev1.Node, tokens map[string]string) []map[string]any {
	raw, ok := n.Annotations[cordonPendingAnnotation]
	ops := []map[string]any{annotationTestOp(cordonPendingAnnotation, raw, ok)}
	if len(tokens) == 0 {
		return append(ops, map[string]any{"op": "remove", "path": "/metadata/annotations/" + escapeJSONPointer(cordonPendingAnnotation)})
	}
	data, _ := json.Marshal(tokens)
	return append(ops, setAnnotationOp(cordonPendingAnnotation, string(data)))
}

// A legacy owner may include free text. Keep it out of notice errors.
func cordonNoticeOwners(n *corev1.Node) ([]string, error) {
	owners, err := decodeCordonOwners(n.Annotations[cordonUnknownOwnersAnnotation])
	if err != nil {
		return nil, fmt.Errorf("invalid unknown cordon owners on %s", n.Name)
	}
	return owners, nil
}

// CordonNotice implements platform.UnknownCordonKeeper. Re-read the live
// hold before each queued send and before acknowledging that generation.
func (p *Platform) CordonNotice(ctx context.Context, node, owner, token string, accepted bool) (bool, error) {
	return p.changeNode(ctx, node, "checking its kept cordon notice", func(n *corev1.Node) (bool, error) {
		if !n.Spec.Unschedulable || token == "" {
			return false, nil
		}
		raw := n.Annotations[cordonUnknownOwnersAnnotation]
		held, err := cordonNoticeOwners(n)
		if err != nil || !slices.Contains(held, owner) {
			return false, err
		}
		pending, err := pendingCordons(n)
		if err != nil || pending[owner] != token {
			return false, err
		}
		if !accepted {
			return true, nil
		}
		delete(pending, owner)
		ops := []map[string]any{annotationTestOp(cordonUnknownOwnersAnnotation, raw, true)}
		return true, p.jsonPatchNode(ctx, node, append(ops, pendingCordonOps(n, pending)...))
	})
}

// TaintNotice implements platform.DegradedTaintOwnership.
func (p *Platform) TaintNotice(ctx context.Context, node, token string, accepted bool) (bool, error) {
	return p.changeNode(ctx, node, "checking its kept taint notice", func(n *corev1.Node) (bool, error) {
		value, kept := n.Annotations[degradedUnknownAnnotation]
		if !kept || !hasDegradedTaint(n.Spec.Taints) || token == "" || n.Annotations[degradedPendingAnnotation] != token {
			return false, nil
		}
		if !accepted {
			return true, nil
		}
		return true, p.jsonPatchNode(ctx, node, []map[string]any{
			annotationTestOp(degradedUnknownAnnotation, value, true),
			annotationTestOp(degradedPendingAnnotation, token, true),
			{"op": "remove", "path": "/metadata/annotations/" + escapeJSONPointer(degradedPendingAnnotation)},
		})
	})
}
