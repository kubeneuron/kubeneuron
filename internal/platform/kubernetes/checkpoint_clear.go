// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// stampListPage is the page size of the cluster-wide read behind
// ListCheckpointRequests. No server-side selector matches an annotation, so
// the filter is here, and only what it keeps is held from one page to the next.
const stampListPage = 500

// ListCheckpointRequests implements platform.WorkloadCheckpointer.
func (p *Platform) ListCheckpointRequests(ctx context.Context) ([]platform.StampedWorkload, error) {
	var stamped []platform.StampedWorkload
	opts := metav1.ListOptions{Limit: stampListPage}
	for {
		list, err := p.client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("checkpoint: listing the pods that carry a request: %w", err)
		}
		for i := range list.Items {
			pod := &list.Items[i]
			if incident := stampedIncident(pod); incident != "" {
				stamped = append(stamped, platform.StampedWorkload{
					Namespace: pod.Namespace, Name: pod.Name, UID: string(pod.UID), IncidentID: incident,
				})
			}
		}
		if opts.Continue = list.Continue; opts.Continue == "" {
			return stamped, nil
		}
	}
}

// ClearCheckpointRequest implements platform.WorkloadCheckpointer.
//
// It uses the `pods: patch` privilege, so it is confined the way
// RequestCheckpoint is: only the keys of checkpointRequestKeys, and a write
// that tests the identity of the object and the value of every key it removes,
// so a request that a newer incident stamped after the read is never removed.
func (p *Platform) ClearCheckpointRequest(ctx context.Context, s platform.StampedWorkload) (bool, error) {
	if s.Namespace == "" || s.Name == "" || s.UID == "" || s.IncidentID == "" {
		return false, fmt.Errorf("%w: the request to remove names no workload, UID or incident", platform.ErrCheckpointScope)
	}
	pod, err := p.client.CoreV1().Pods(s.Namespace).Get(ctx, s.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("checkpoint: reading %s/%s: %w", s.Namespace, s.Name, err)
	}
	if string(pod.UID) != s.UID || stampedIncident(pod) != s.IncidentID {
		return false, nil
	}

	patch, err := json.Marshal(checkpointClearPatch(pod))
	if err != nil {
		return false, err
	}
	if _, err := p.client.CoreV1().Pods(s.Namespace).Patch(ctx, s.Name, k8stypes.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			return false, nil
		case apierrors.IsInvalid(err), apierrors.IsConflict(err):
			return false, fmt.Errorf("%w: %s/%s: %v", platform.ErrCheckpointConflict, s.Namespace, s.Name, err)
		}
		return false, fmt.Errorf("checkpoint: removing the request from %s/%s: %w", s.Namespace, s.Name, err)
	}
	return true, nil
}

// stampedIncident is the incident the request on pod names, read as
// checkpoint.ParseRequest reads it. A request whose deadline does not parse is
// no request to honor, but its keys are still there to remove.
func stampedIncident(pod *corev1.Pod) string {
	return strings.TrimSpace(pod.Annotations[checkpoint.AnnotationIncident])
}

// checkpointClearPatch removes the request keys that pod carries. All tests
// come first, so the write is refused as a whole when any of them fails.
func checkpointClearPatch(pod *corev1.Pod) []map[string]any {
	ops := []map[string]any{{"op": "test", "path": "/metadata/uid", "value": string(pod.UID)}}
	var removals []map[string]any
	for _, key := range slices.Sorted(maps.Keys(checkpointRequestKeys)) {
		value, present := pod.Annotations[key]
		if !present {
			continue
		}
		ops = append(ops, annotationTestOp(key, value, true))
		removals = append(removals, map[string]any{
			"op": "remove", "path": "/metadata/annotations/" + escapeJSONPointer(key),
		})
	}
	return append(ops, removals...)
}
