// SPDX-License-Identifier: Apache-2.0

package capacityreason

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestGuidanceOfNamesTheQuotaTheCloudNamed(t *testing.T) {
	regional := &NamedQuota{Name: "PREEMPTIBLE_NVIDIA_T4_GPUS", Region: "us-central1"}
	global := &NamedQuota{Name: "GPUS_ALL_REGIONS"}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"regional": {&Failure{Reason: Quota, Quota: regional},
			"The cloud refused a new node: quota PREEMPTIBLE_NVIDIA_T4_GPUS in region us-central1 is used up. Request an increase of this quota from the cloud provider."},
		"all regions": {&Failure{Reason: Quota, Quota: global},
			"The cloud refused a new node: quota GPUS_ALL_REGIONS for all regions is used up. Request an increase of this quota from the cloud provider."},
		"wrapped": {fmt.Errorf("step: %w", &Failure{Reason: Quota, Quota: regional}),
			"The cloud refused a new node: quota PREEMPTIBLE_NVIDIA_T4_GPUS in region us-central1 is used up. Request an increase of this quota from the cloud provider."},
		"no quota named":    {&Failure{Reason: Quota}, Quota.Guidance()},
		"not a quota":       {&Failure{Reason: Unavailable, Quota: regional}, Unavailable.Guidance()},
		"unknown reason":    {&Failure{Reason: "made up", Quota: regional}, Unspecified.Guidance()},
		"not a failure":     {errors.New("quota"), Unspecified.Guidance()},
		"name with a space": {&Failure{Reason: Quota, Quota: &NamedQuota{Name: "NVIDIA T4", Region: "us-central1"}}, Quota.Guidance()},
		"name with a quote": {&Failure{Reason: Quota, Quota: &NamedQuota{Name: "X'Y"}}, Quota.Guidance()},
		"region with a slash": {&Failure{Reason: Quota, Quota: &NamedQuota{Name: "CPUS", Region: "projects/p"}},
			Quota.Guidance()},
		"empty name": {&Failure{Reason: Quota, Quota: &NamedQuota{Region: "us-central1"}}, Quota.Guidance()},
	} {
		if got := GuidanceOf(tc.err); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
		if named := QuotaOf(tc.err) != nil; named != strings.HasPrefix(tc.want, "The cloud refused") {
			t.Errorf("%s: QuotaOf named a quota: %t", name, named)
		}
	}
}

func TestFailureTextDoesNotNameTheQuota(t *testing.T) {
	err := &Failure{Reason: Quota, Quota: &NamedQuota{Name: "NVIDIA_T4_GPUS", Region: "us-central1"}, Cause: errors.New("raw")}
	if got, want := err.Error(), "no capacity for a replacement instance; nothing was deleted: quota exceeded for this machine type"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
}
