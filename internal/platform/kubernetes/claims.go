// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/kubeneuron/kubeneuron/internal/nodehealth"
	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// draResourceClaims is read only to decide whether a pod holds a GPU
// (resolveGPUClaims in the controller: the evict_gpu_workload step, the
// impact preview, the checkpoint advisory before that step and its dry run),
// with get, one claim at a time, for a pod on the node that references it.
var draResourceClaims = draGroupVersion.WithResource("resourceclaims")

// claimReadTimeout bounds the read of one claim.
const claimReadTimeout = 5 * time.Second

// Reasons of a claim that could not be read.
const (
	claimReasonForbidden         = "forbidden"
	claimReasonNotFound          = "not-found"
	claimReasonTimeout           = "timeout"
	claimReasonReadFailed        = "read-failed"
	claimReasonNotCreated        = "not-created"
	claimReasonClientUnavailable = "dynamic-client-unavailable"
)

// podClaimNames returns the names of the ResourceClaim objects pod uses: the
// claim an entry of spec.resourceClaims names, or, for an entry made from a
// template, the claim status.resourceClaimStatuses records for it. An entry
// from a template with no record yet gives an empty name, so the step that
// reads the claims cannot take it as no claim. Node infrastructure gets none,
// as in podHoldsGPU.
func podClaimNames(pod *corev1.Pod) []string {
	if len(pod.Spec.ResourceClaims) == 0 || drainExclusion(pod) == platform.DrainExclusionInfrastructure {
		return nil
	}
	recorded := make(map[string]*string, len(pod.Status.ResourceClaimStatuses))
	for i := range pod.Status.ResourceClaimStatuses {
		st := &pod.Status.ResourceClaimStatuses[i]
		recorded[st.Name] = st.ResourceClaimName
	}
	var names []string
	for i := range pod.Spec.ResourceClaims {
		claim := &pod.Spec.ResourceClaims[i]
		switch {
		case claim.ResourceClaimName != nil:
			names = append(names, *claim.ResourceClaimName)
		case claim.ResourceClaimTemplateName != nil:
			name, ok := recorded[claim.Name]
			switch {
			case !ok:
				names = append(names, "")
			case name != nil:
				names = append(names, *name)
			}
			// A recorded nil name means the template needed no claim.
		}
	}
	return names
}

// ClaimsHoldGPU reads each of w's claims and reports whether one is allocated
// a device of an accelerator driver (nodehealth.AcceleratorDRADriver). A
// claim of any other driver, or one with no allocation, holds no GPU. The
// first claim that cannot be read fails the call.
func (p *Platform) ClaimsHoldGPU(ctx context.Context, w platform.Workload) (bool, error) {
	for _, name := range w.ResourceClaims {
		holds, err := p.claimHoldsGPU(ctx, w.Namespace, name)
		if err != nil || holds {
			return holds, err
		}
	}
	return false, nil
}

func (p *Platform) claimHoldsGPU(ctx context.Context, namespace, name string) (bool, error) {
	if name == "" {
		return false, &platform.ClaimReadError{Claim: name, Reason: claimReasonNotCreated, Err: errors.New("claim from a template not recorded in the pod status")}
	}
	if p.dynamic == nil {
		return false, &platform.ClaimReadError{Claim: name, Reason: claimReasonClientUnavailable, Err: errors.New("no dynamic client")}
	}
	ctx, cancel := context.WithTimeout(ctx, claimReadTimeout)
	defer cancel()
	claim, err := p.dynamic.Resource(draResourceClaims).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		reason := claimReasonReadFailed
		switch {
		case apierrors.IsForbidden(err):
			reason = claimReasonForbidden
		case apierrors.IsNotFound(err):
			reason = claimReasonNotFound
		case errors.Is(err, context.DeadlineExceeded) || apierrors.IsTimeout(err):
			reason = claimReasonTimeout
		}
		return false, &platform.ClaimReadError{Claim: name, Reason: reason, Err: err}
	}
	results, _, err := unstructured.NestedSlice(claim.Object, "status", "allocation", "devices", "results")
	if err != nil {
		return false, &platform.ClaimReadError{Claim: name, Reason: claimReasonReadFailed, Err: err}
	}
	for _, r := range results {
		result, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		if driver, _ := result["driver"].(string); nodehealth.AcceleratorDRADriver(driver) {
			return true, nil
		}
	}
	return false, nil
}
