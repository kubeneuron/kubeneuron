// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"encoding/json"
	"maps"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
)

// earlierRequest is a request of incident whose deadline has passed.
func earlierRequest(incident string) map[string]string {
	req := checkpointRequest(incident)
	req.RequestedAt = checkpointNow.Add(-20 * time.Minute)
	req.DeadlineAt = checkpointNow.Add(-10 * time.Minute)
	return req.Annotations()
}

// podWithAnswer is a training pod with the given request keys and state.
func podWithAnswer(request map[string]string, state string) *corev1.Pod {
	p := trainingPod()
	maps.Copy(p.Annotations, request)
	p.Annotations[checkpoint.AnnotationState] = state
	return p
}

// noRequestOfInc1 is every way a pod can carry no request of inc-1.
func noRequestOfInc1() map[string]map[string]string {
	broken := earlierRequest("inc-1")
	broken[checkpoint.AnnotationDeadlineAt] = "soon"
	return map[string]map[string]string{
		"no request":                           nil,
		"an expired request of another":        earlierRequest("inc-0"),
		"a request that is not one any longer": broken,
	}
}

// A workload that knows complete:<incident> only cannot say it a second time.
// The answer it gave to an earlier request of the incident therefore goes in
// the same write that makes the new one, and the new request is still open.
func TestANewRequestRemovesTheEarlierAnswerInTheSameWrite(t *testing.T) {
	for name, request := range noRequestOfInc1() {
		t.Run(name, func(t *testing.T) {
			p1 := podWithAnswer(request, checkpoint.StateCompleteFor("inc-1"))
			client := fake.NewSimpleClientset(p1)
			p := &Platform{client: client}
			p.ConfigureInstallation("cr-1")
			patches, last := recordPatches(client)
			want := maps.Clone(p1.Annotations)
			delete(want, checkpoint.AnnotationState)
			maps.Copy(want, checkpointRequest("inc-1").Annotations())
			want[checkpoint.AnnotationInstallation] = checkpoint.InstallationMark("cr-1", "inc-1")

			got, err := p.RequestCheckpoint(context.Background(), checkpointPolicy(), "n1", listedWorkload(p1), checkpointRequest("inc-1"))
			if err != nil {
				t.Fatal(err)
			}
			if !got.AnswerRemoved || got.Request != checkpointRequest("inc-1") {
				t.Fatalf("in force = %+v, want the new request and the removal reported", got)
			}
			if *patches != 1 {
				t.Fatalf("patches = %d, want the request, the mark and the removal in one", *patches)
			}
			live := livePod(t, client, "training", "trainer")
			if !maps.Equal(live.Annotations, want) {
				t.Fatalf("annotations:\n%v\nwant\n%v", live.Annotations, want)
			}
			var ops []map[string]any
			if err := json.Unmarshal(*last, &ops); err != nil {
				t.Fatal(err)
			}
			path, tested := "/metadata/annotations/"+escapeJSONPointer(checkpoint.AnnotationState), false
			for _, op := range ops {
				if op["path"] != path {
					continue
				}
				if op["op"] == "test" && op["value"] == checkpoint.StateCompleteFor("inc-1") {
					tested = true
				}
				if op["op"] == "remove" && !tested {
					t.Fatal("the answer is removed without a test of the value that was read")
				}
			}
			obs := p.ObserveCheckpoint(context.Background(), checkpointPolicy(), "n1", listedWorkload(p1))
			if outcome := checkpoint.Classify(checkpointNow, got.Request, listedWorkload(p1).Checkpoint(), obs); outcome != checkpoint.OutcomePending {
				t.Fatalf("Classify = %q, want pending: nobody has answered the new request", outcome)
			}
		})
	}
}

func TestANewRequestLeavesEveryOtherState(t *testing.T) {
	for name, request := range noRequestOfInc1() {
		for _, state := range []string{
			checkpoint.StateCompleteFor("inc-0"), checkpoint.StateCompleteFor("inc-10"), checkpoint.StateCompleteFor("inc-1") + " ",
			checkpoint.StateCompleteFor(""), "complete", "Complete:inc-1", "in-progress", "",
		} {
			t.Run(name+"/"+state, func(t *testing.T) {
				p1 := podWithAnswer(request, state)
				client := fake.NewSimpleClientset(p1)
				p := &Platform{client: client}

				got, err := p.RequestCheckpoint(context.Background(), checkpointPolicy(), "n1", listedWorkload(p1), checkpointRequest("inc-1"))
				if err != nil {
					t.Fatal(err)
				}
				if got.AnswerRemoved || got.Request != checkpointRequest("inc-1") {
					t.Fatalf("in force = %+v, want the new request and no removal", got)
				}
				if live, ok := livePod(t, client, "training", "trainer").Annotations[checkpoint.AnnotationState]; !ok || live != state {
					t.Fatalf("state = %q (present %v), want %q untouched", live, ok, state)
				}
			})
		}
	}
}

// A request that is already on the pod is the one the workload answered, also
// when its deadline is written again because the new window is shorter.
func TestTheAnswerToTheRequestInForceStays(t *testing.T) {
	asked := checkpointRequest("inc-1")
	shorter := asked
	shorter.DeadlineAt = asked.DeadlineAt.Add(-time.Minute)
	for name, req := range map[string]checkpoint.Request{"nothing to write": asked, "the deadline is written": shorter} {
		t.Run(name, func(t *testing.T) {
			p1 := podWithAnswer(asked.Annotations(), checkpoint.StateCompleteFor("inc-1"))
			client := fake.NewSimpleClientset(p1)
			p := &Platform{client: client}
			patches, _ := recordPatches(client)

			got, err := p.RequestCheckpoint(context.Background(), checkpointPolicy(), "n1", listedWorkload(p1), req)
			if err != nil {
				t.Fatal(err)
			}
			if wrote := *patches == 1; got.AnswerRemoved || got.Request != req || wrote != (req != asked) {
				t.Fatalf("in force = %+v, patches = %d", got, *patches)
			}
			obs := p.ObserveCheckpoint(context.Background(), checkpointPolicy(), "n1", listedWorkload(p1))
			if outcome := checkpoint.Classify(checkpointNow, got.Request, listedWorkload(p1).Checkpoint(), obs); outcome != checkpoint.OutcomeAcknowledged {
				t.Fatalf("Classify = %q, want acknowledged", outcome)
			}
		})
	}
}

// The workload writes its state while KubeNeuron is between the read and the
// write. Nothing is written over it, and the next call decides on what is
// there by then.
func TestANewRequestIsRefusedWhenTheStateMovedMeanwhile(t *testing.T) {
	answer := checkpoint.StateCompleteFor("inc-1")
	for _, tc := range []struct {
		name, read, live string
		removed          bool
	}{
		{"an answer appears", "", answer, true},
		{"another state becomes the answer", "in-progress", answer, true},
		{"the answer becomes another state", answer, "in-progress", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read, moved := trainingPod(), podWithAnswer(nil, tc.live)
			if tc.read != "" {
				read = podWithAnswer(nil, tc.read)
			}
			client := fake.NewSimpleClientset(moved)
			p := &Platform{client: client}
			gets := 0
			client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				gets++
				return gets == 1, read.DeepCopy(), nil
			})

			got, err := p.RequestCheckpoint(context.Background(), checkpointPolicy(), "n1", listedWorkload(read), checkpointRequest("inc-1"))
			if err == nil || got.AnswerRemoved {
				t.Fatalf("in force = %+v, err = %v; want the write refused", got, err)
			}
			if live := livePod(t, client, "training", "trainer"); !maps.Equal(live.Annotations, moved.Annotations) {
				t.Fatalf("annotations = %v, want nothing written", live.Annotations)
			}
			got, err = p.RequestCheckpoint(context.Background(), checkpointPolicy(), "n1", listedWorkload(read), checkpointRequest("inc-1"))
			if err != nil || got.AnswerRemoved != tc.removed {
				t.Fatalf("second call: in force = %+v, err = %v; want removed = %v", got, err, tc.removed)
			}
			state, ok := livePod(t, client, "training", "trainer").Annotations[checkpoint.AnnotationState]
			if ok == tc.removed || (ok && state != tc.live) {
				t.Fatalf("state = %q (present %v) after the second call", state, ok)
			}
		})
	}
}

// Only a request asks for an answer: a notice leaves the one that is there, and
// so does the removal of the request itself.
func TestNoOtherWriteTouchesTheState(t *testing.T) {
	for _, state := range []string{checkpoint.StateCompleteFor("inc-1"), checkpoint.StateCompleteFor("inc-0"), "in-progress", ""} {
		p1 := podWithAnswer(checkpointRequest("inc-1").Annotations(), state)
		client := fake.NewSimpleClientset(p1)
		p := &Platform{client: client}
		check := func(after string) {
			t.Helper()
			if live, ok := livePod(t, client, "training", "trainer").Annotations[checkpoint.AnnotationState]; !ok || live != state {
				t.Fatalf("state = %q (present %v) after %s, want %q untouched", live, ok, after, state)
			}
		}
		if err := p.AdviseCheckpoint(context.Background(), checkpointPolicy(), "n1", listedWorkload(p1), checkpointAdvisory("inc-1", 1)); err != nil {
			t.Fatal(err)
		}
		check("a notice")
		if cleared, err := p.ClearCheckpointRequest(context.Background(), stampOf(p1, "inc-1")); err != nil || !cleared {
			t.Fatalf("cleared = %v, err = %v", cleared, err)
		}
		check("the removal of the request")
	}
}
