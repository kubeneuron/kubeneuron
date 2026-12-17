// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
)

func claimObject(name string, drivers ...string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "resource.k8s.io/v1",
		"kind":       "ResourceClaim",
		"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
	}}
	if len(drivers) > 0 {
		results := make([]interface{}, 0, len(drivers))
		for _, d := range drivers {
			results = append(results, map[string]interface{}{"driver": d, "pool": "n1", "device": "dev0", "request": "r"})
		}
		_ = unstructured.SetNestedSlice(obj.Object, results, "status", "allocation", "devices", "results")
	}
	return obj
}

func claimPlatform(objects ...runtime.Object) (*Platform, *dynamicfake.FakeDynamicClient) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{draResourceClaims: "ResourceClaimList"}, objects...)
	return &Platform{dynamic: dyn}, dyn
}

func TestPodClaimNames(t *testing.T) {
	p := pod("trainer", controllerRef("ReplicaSet"), corev1.PodRunning, false)
	p.Spec.ResourceClaims = []corev1.PodResourceClaim{
		{Name: "direct", ResourceClaimName: strPtr("shared-gpu")},
		{Name: "templ", ResourceClaimTemplateName: strPtr("gpu-template")},
		{Name: "unneeded", ResourceClaimTemplateName: strPtr("other")},
		{Name: "pending", ResourceClaimTemplateName: strPtr("gpu-template")},
	}
	p.Status.ResourceClaimStatuses = []corev1.PodResourceClaimStatus{
		{Name: "templ", ResourceClaimName: strPtr("trainer-templ-x7")},
		{Name: "unneeded"},
	}
	got, unrecorded := podClaimNames(p)
	if want := []string{"shared-gpu", "trainer-templ-x7"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("podClaimNames = %q, want %q", got, want)
	}
	if want := []string{"pending"}; !reflect.DeepEqual(unrecorded, want) {
		t.Fatalf("podClaimNames unrecorded = %q, want %q", unrecorded, want)
	}

	ds := pod("plugin", controllerRef("DaemonSet"), corev1.PodRunning, false)
	ds.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "direct", ResourceClaimName: strPtr("shared-gpu")}}
	if got, unrecorded := podClaimNames(ds); got != nil || unrecorded != nil {
		t.Fatalf("a DaemonSet pod's claims must be left out, got %q, %q", got, unrecorded)
	}
}

func TestClaimsHoldGPU(t *testing.T) {
	p, dyn := claimPlatform(
		claimObject("nvidia", "gpu.nvidia.com"),
		claimObject("nic", "nic.example.com"),
		claimObject("mixed", "nic.example.com", "gpu.amd.com"),
		claimObject("unallocated"),
	)
	for _, tc := range []struct {
		claims []string
		want   bool
	}{
		{[]string{"nvidia"}, true},
		{[]string{"nic"}, false},
		{[]string{"nic", "mixed"}, true},
		{[]string{"unallocated"}, false},
		{nil, false},
	} {
		got, err := p.ClaimsHoldGPU(context.Background(), platform.Workload{Namespace: "default", Name: "trainer", ResourceClaims: tc.claims})
		if err != nil {
			t.Fatalf("%v: %v", tc.claims, err)
		}
		if got != tc.want {
			t.Errorf("%v: ClaimsHoldGPU = %v, want %v", tc.claims, got, tc.want)
		}
	}

	failsWith := func(t *testing.T, p *Platform, claim, reason string) {
		t.Helper()
		_, err := p.ClaimsHoldGPU(context.Background(), platform.Workload{Namespace: "default", Name: "trainer", ResourceClaims: []string{claim}})
		var claimErr *platform.ClaimReadError
		if !errors.As(err, &claimErr) || claimErr.Reason != reason {
			t.Fatalf("err = %v, want a claim read error with reason %q", err, reason)
		}
		if strings.Contains(claimErr.Error(), "secret-api-text") {
			t.Fatalf("the API's error text leaked into %q", claimErr.Error())
		}
	}
	t.Run("missing", func(t *testing.T) { failsWith(t, p, "gone", claimReasonNotFound) })
	t.Run("not created", func(t *testing.T) {
		_, err := p.ClaimsHoldGPU(context.Background(), platform.Workload{Namespace: "default", Name: "trainer",
			ResourceClaims: []string{"nvidia"}, UnrecordedClaims: []string{"pending"}})
		var claimErr *platform.ClaimReadError
		if !errors.As(err, &claimErr) || claimErr.Reason != claimReasonNotCreated || claimErr.Claim != "pending" {
			t.Fatalf("err = %v, want a claim read error for entry \"pending\" with reason %q", err, claimReasonNotCreated)
		}
	})
	t.Run("no client", func(t *testing.T) { failsWith(t, &Platform{}, "nvidia", claimReasonClientUnavailable) })
	t.Run("forbidden", func(t *testing.T) {
		dyn.PrependReactor("get", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(draResourceClaims.GroupResource(), "nvidia", errors.New("secret-api-text"))
		})
		failsWith(t, p, "nvidia", claimReasonForbidden)
	})
}
