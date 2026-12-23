// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// stampListPage is the page size of the cluster-wide read behind
// ListCheckpointStamps. No server-side selector matches an annotation, so
// the filter is here, and only what it keeps is held from one page to the next.
const stampListPage = 500

// ListCheckpointStamps implements platform.WorkloadCheckpointer.
//
// Anyone who may write a workload can choose the incident of a request or
// notice. One that no store can hold is left out, and its value is not logged.
// One that only an older release can have written is listed, but never as our
// own, so it counts only if the store knows the incident: no older release
// wrote the mark.
func (p *Platform) ListCheckpointStamps(ctx context.Context) ([]platform.ListedStamp, error) {
	var stamped []platform.ListedStamp
	var ignored int
	var ignoredOn string
	readable := func(pod *corev1.Pod, incident string) bool {
		if checkpoint.MayBeStoredIncidentID(incident) {
			return true
		}
		if ignored++; ignored == 1 {
			ignoredOn = pod.Namespace + "/" + pod.Name
		}
		return false
	}
	opts := metav1.ListOptions{Limit: stampListPage}
	for {
		list, err := p.client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("checkpoint: listing the pods that carry a request or a notice: %w", err)
		}
		for i := range list.Items {
			pod := &list.Items[i]
			s := platform.StampedWorkload{Namespace: pod.Namespace, Name: pod.Name, UID: string(pod.UID)}
			if s.IncidentID = stampedIncident(pod); s.IncidentID != "" && readable(pod, s.IncidentID) {
				own := checkpoint.IsIncidentID(s.IncidentID) && p.ownCheckpoint(pod, checkpoint.AnnotationInstallation, s.IncidentID)
				req, _ := checkpoint.ParseRequest(pod.Annotations)
				stamped = append(stamped, platform.ListedStamp{StampedWorkload: s, Own: own, Node: pod.Spec.NodeName, Request: req})
			}
			if adv, ok := standingAdvisory(pod); ok && readable(pod, adv.IncidentID) {
				s.IncidentID, s.Round = adv.IncidentID, adv.Round
				own := checkpoint.IsIncidentID(s.IncidentID) && p.ownCheckpoint(pod, checkpoint.AnnotationAdvisoryInstallation, s.IncidentID)
				stamped = append(stamped, platform.ListedStamp{StampedWorkload: s, Own: own, Node: pod.Spec.NodeName})
			}
		}
		if opts.Continue = list.Continue; opts.Continue == "" {
			if ignored > 0 {
				slog.Warn("checkpoint: requests or notices on workloads name an incident with a value that cannot be an incident ID; they are left as they are",
					"count", ignored, "first_workload", ignoredOn)
			}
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
	if s.Round != 0 {
		return false, fmt.Errorf("%w: a notice is withdrawn, not removed", platform.ErrCheckpointScope)
	}
	pod, err := p.stampedPod(ctx, s)
	if err != nil || pod == nil || stampedIncident(pod) != s.IncidentID {
		return false, err
	}
	return p.patchStampedPod(ctx, s, "removing the request from", checkpointClearPatch(pod))
}

// WithdrawStampedAdvisory implements platform.WorkloadCheckpointer.
//
// The write tests the identity of the object, the incident and round as they
// were read, and the withdrawal key it sets, so a newer notice is never
// withdrawn. The node is not tested: the UID already names one object, and a
// notice stays on it whatever happened to its node.
func (p *Platform) WithdrawStampedAdvisory(ctx context.Context, s platform.StampedWorkload, at time.Time) (bool, error) {
	if s.Round <= 0 || at.IsZero() {
		return false, fmt.Errorf("%w: the notice to withdraw names no round or time", platform.ErrCheckpointScope)
	}
	pod, err := p.stampedPod(ctx, s)
	if err != nil || pod == nil {
		return false, err
	}
	adv, ok := standingAdvisory(pod)
	if !ok || adv.IncidentID != s.IncidentID || adv.Round != s.Round {
		return false, nil
	}
	ops := []map[string]any{{"op": "test", "path": "/metadata/uid", "value": string(pod.UID)}}
	for _, key := range []string{checkpoint.AnnotationAdvisoryIncident, checkpoint.AnnotationAdvisoryRound} {
		ops = append(ops, annotationTestOp(key, pod.Annotations[key], true))
	}
	key := checkpoint.AnnotationAdvisoryWithdrawnAt
	old, present := pod.Annotations[key]
	ops = append(ops, annotationTestOp(key, old, present),
		setAnnotationOp(key, checkpoint.WithdrawalAnnotations(withdrawalTime(adv, at))[key]))
	return p.patchStampedPod(ctx, s, "withdrawing the notice on", ops)
}

// stampedPod reads the exact object s names. It is nil without an error when
// that object is gone or was replaced.
func (p *Platform) stampedPod(ctx context.Context, s platform.StampedWorkload) (*corev1.Pod, error) {
	if s.Namespace == "" || s.Name == "" || s.UID == "" || s.IncidentID == "" {
		return nil, fmt.Errorf("%w: the stamp names no workload, UID or incident", platform.ErrCheckpointScope)
	}
	pod, err := p.client.CoreV1().Pods(s.Namespace).Get(ctx, s.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("checkpoint: reading %s/%s: %w", s.Namespace, s.Name, err)
	case string(pod.UID) != s.UID:
		return nil, nil
	}
	return pod, nil
}

// patchStampedPod sends ops to the object s names. It reports false without
// an error when the object is gone by then.
func (p *Platform) patchStampedPod(ctx context.Context, s platform.StampedWorkload, what string, ops []map[string]any) (bool, error) {
	patch, err := json.Marshal(ops)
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
		return false, fmt.Errorf("checkpoint: %s %s/%s: %w", what, s.Namespace, s.Name, err)
	}
	return true, nil
}

// stampedIncident is the incident the request on pod names, read as
// checkpoint.ParseRequest reads it. A request whose deadline does not parse is
// no request to honor, but its keys are still there to remove.
func stampedIncident(pod *corev1.Pod) string {
	return strings.TrimSpace(pod.Annotations[checkpoint.AnnotationIncident])
}

// standingAdvisory is the advisory in force on pod, if there is one.
func standingAdvisory(pod *corev1.Pod) (checkpoint.Advisory, bool) {
	adv, ok := checkpoint.ParseAdvisory(pod.Annotations)
	return adv, ok && !checkpoint.IsAdvisoryWithdrawn(pod.Annotations)
}

// withdrawalTime is at, or the time of the advisory itself when at is before
// it: a withdrawal older than its notice does not count, and the notice may
// come from a controller whose clock was ahead of this one's.
func withdrawalTime(adv checkpoint.Advisory, at time.Time) time.Time {
	if at.Before(adv.AdvisedAt) {
		return adv.AdvisedAt
	}
	return at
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
