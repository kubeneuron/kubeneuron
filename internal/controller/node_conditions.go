// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"maps"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type nodeConditionReader interface {
	NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error)
}

type nodeAuditKey struct{ node string }

// withDecisionNodeContext collects the audit observation before a final
// live check. Scope the result to this decision, never to the running step.
func (c *Controller) withDecisionNodeContext(ctx context.Context, node string) context.Context {
	key := nodeAuditKey{node}
	if ctx.Value(key) != nil {
		return ctx
	}
	return context.WithValue(ctx, key, c.decisionNodeContext(ctx, node, nil))
}

// decisionNodeContext attaches observations to the audit only. Bound the
// lookup outside the store transaction so a slow API cannot hold its locks.
//
// params can be those of a playbook step, which can have the names of the
// observations. The row gets the controller's observation or none.
func (c *Controller) decisionNodeContext(ctx context.Context, node string, params map[string]string) map[string]string {
	_, read := params["node_conditions"]
	_, failed := params["node_conditions_unavailable"]
	if read || failed {
		params = maps.Clone(params)
		delete(params, "node_conditions")
		delete(params, "node_conditions_unavailable")
	}
	if saved, ok := ctx.Value(nodeAuditKey{node}).(map[string]string); ok {
		if saved == nil {
			return params
		}
		result := maps.Clone(saved)
		maps.Copy(result, params)
		return result
	}
	reader, ok := c.platform.(nodeConditionReader)
	if !ok || node == "" {
		return params
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result := maps.Clone(params)
	if result == nil {
		result = make(map[string]string)
	}
	snapshot, err := reader.NodeConditions(ctx, node)
	if err == nil && snapshot != nil {
		if data, err := json.Marshal(snapshot); err == nil {
			result["node_conditions"] = string(data)
			return result
		}
	}
	if apierrors.IsNotFound(err) {
		result["node_conditions_unavailable"] = "NodeNotFound"
	} else {
		result["node_conditions_unavailable"] = "NodeReadFailed"
	}
	return result
}
