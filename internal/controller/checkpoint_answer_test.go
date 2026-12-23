// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"maps"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// answeringPod is a Pod on n1 behind the real adapter. answers is what the
// workload in it does: with it, every live request is answered with
// complete:<incident>, the second time it is looked at. The workload remembers
// nothing, so it says the same for a second request of the same incident.
type answeringPod struct {
	client  *fake.Clientset
	answers bool
	looks   int
}

func newAnsweringPod(clock func() time.Time, annotations map[string]string) *answeringPod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "training", Name: "trainer", UID: "uid-trainer", Annotations: map[string]string{checkpoint.AnnotationOptIn: checkpoint.OptInValue}},
		Spec:       corev1.PodSpec{NodeName: "n1"},
	}
	maps.Copy(pod.Annotations, annotations)
	p := &answeringPod{client: fake.NewClientset(pod)}
	pods := corev1.SchemeGroupVersion.WithResource("pods")
	p.client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		p.looks = 0
		return false, nil, nil
	})
	p.client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		live := p.live()
		request, ok := checkpoint.ParseRequest(live.Annotations)
		if !p.answers || !ok || !request.DeadlineAt.After(clock()) {
			return false, nil, nil
		}
		if p.looks++; p.looks == 2 {
			live.Annotations[checkpoint.AnnotationState] = checkpoint.StateCompleteFor(request.IncidentID)
			if err := p.client.Tracker().Update(pods, live, "training"); err != nil {
				return true, nil, err
			}
		}
		return false, nil, nil
	})
	return p
}

// live reads the Pod without the workload noticing.
func (p *answeringPod) live() *corev1.Pod {
	object, err := p.client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), "training", "trainer")
	if err != nil {
		panic(err)
	}
	return object.(*corev1.Pod).DeepCopy()
}

// The workload answered this incident once, then another incident asked it.
// This incident asks again, and only an answer to that request ends the wait.
func TestASecondRequestWaitsForItsOwnAnswer(t *testing.T) {
	for _, answers := range []bool{true, false} {
		c, inc, clock := checkpointFixture(t, nil, enabledPolicy())
		other := checkpoint.Request{
			IncidentID: "inc-other", RequestedAt: clock.Now().Add(-20 * time.Minute), DeadlineAt: clock.Now().Add(-10 * time.Minute),
			Reason: inc.Class, NextAction: "platform.drain",
		}.Annotations()
		other[checkpoint.AnnotationState] = checkpoint.StateCompleteFor(inc.ID)
		pod := newAnsweringPod(clock.Now, other)
		pod.answers = answers
		c.platform = podAPIPlatform(t, pod.client)
		if !answers {
			// Nobody answers: the clock moves on with each look.
			pod.client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				clock.Advance(time.Minute)
				return false, nil, nil
			})
		}

		s, _ := c.coordinateCheckpoint(t.Context(), inc, evictStep(), "evict_gpu_workload", []platform.Workload{optedIn("trainer", true)})

		want, state := checkpoint.OutcomeExpired, ""
		if answers {
			want, state = checkpoint.OutcomeAcknowledged, checkpoint.StateCompleteFor(inc.ID)
		}
		if !s.waited || len(s.counts) != 1 || s.counts[want] != 1 {
			t.Fatalf("answers %v: waited = %v, counts = %v; want a wait that ends with %s", answers, s.waited, s.counts, want)
		}
		if got := pod.live().Annotations[checkpoint.AnnotationState]; got != state {
			t.Fatalf("answers %v: state = %q, want %q", answers, got, state)
		}
		results := auditResults(t, c, inc)
		requireAudit(t, results, "before platform.evict_gpu_workload; removed the answer to an earlier request of this incident from 1 workload(s) training/trainer")
		for _, result := range results {
			if strings.Contains(result, checkpoint.StateCompletePrefix) || strings.Contains(result, "wait 0s") || strings.Contains(result, "wait -") {
				t.Fatalf("audit row %q", result)
			}
		}
	}
}

// A first request removes nothing, and its row says nothing about it.
func TestTheRequestRowNamesARemovalOnlyWhenThereWasOne(t *testing.T) {
	c, inc, clock := checkpointFixture(t, nil, enabledPolicy())
	pod := newAnsweringPod(clock.Now, map[string]string{checkpoint.AnnotationState: checkpoint.StateCompleteFor("inc-other")})
	pod.answers = true
	c.platform = podAPIPlatform(t, pod.client)

	s, _ := c.coordinateCheckpoint(t.Context(), inc, evictStep(), "evict_gpu_workload", []platform.Workload{optedIn("trainer", true)})
	if s.counts[checkpoint.OutcomeAcknowledged] != 1 {
		t.Fatalf("counts = %v, want one answer", s.counts)
	}
	for _, result := range auditResults(t, c, inc) {
		if strings.Contains(result, "removed") {
			t.Fatalf("audit row %q names a removal that did not happen", result)
		}
	}
}
