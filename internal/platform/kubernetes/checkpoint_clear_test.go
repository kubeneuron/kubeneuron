// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// askedPod is a training pod that carries a request of incident, an answer of
// its own and an advisory: everything a removal has to leave alone.
func askedPod(incident string) *corev1.Pod {
	p := trainingPod()
	maps.Copy(p.Annotations, checkpointRequest(incident).Annotations())
	p.Annotations[checkpoint.AnnotationState] = checkpoint.StateCompleteFor(incident)
	maps.Copy(p.Annotations, checkpointAdvisory(incident, 1).Annotations())
	return p
}

func stampOf(p *corev1.Pod, incident string) platform.StampedWorkload {
	return platform.StampedWorkload{Namespace: p.Namespace, Name: p.Name, UID: string(p.UID), IncidentID: incident}
}

func noticeOf(p *corev1.Pod, incident string, round int) platform.StampedWorkload {
	s := stampOf(p, incident)
	s.Round = round
	return s
}

func TestClearCheckpointRequestRemovesOnlyTheRequestKeys(t *testing.T) {
	p1 := askedPod("inc-1")
	want := maps.Clone(p1.Annotations)
	for key := range checkpointRequestKeys {
		if _, ok := want[key]; !ok {
			t.Fatalf("the fixture does not carry %s", key)
		}
		delete(want, key)
	}
	client := fake.NewSimpleClientset(p1)
	p := &Platform{client: client}

	cleared, err := p.ClearCheckpointRequest(context.Background(), stampOf(p1, "inc-1"))
	if err != nil || !cleared {
		t.Fatalf("cleared = %v, err = %v", cleared, err)
	}
	if got := livePod(t, client, "training", "trainer").Annotations; !maps.Equal(got, want) {
		t.Fatalf("annotations after the removal:\n%v\nwant\n%v", got, want)
	}

	patches, _ := recordPatches(client)
	cleared, err = p.ClearCheckpointRequest(context.Background(), stampOf(p1, "inc-1"))
	if err != nil || cleared || *patches != 0 {
		t.Fatalf("second removal: cleared = %v, err = %v, patches = %d; want nothing to do", cleared, err, *patches)
	}
}

// A request that lost some of its keys, or whose deadline no longer parses, is
// residue all the same.
func TestClearCheckpointRequestRemovesAPartialRequest(t *testing.T) {
	p1 := trainingPod()
	p1.Annotations[checkpoint.AnnotationIncident] = " inc-1 "
	p1.Annotations[checkpoint.AnnotationDeadlineAt] = "soon"
	client := fake.NewSimpleClientset(p1)
	p := &Platform{client: client}

	cleared, err := p.ClearCheckpointRequest(context.Background(), stampOf(p1, "inc-1"))
	if err != nil || !cleared {
		t.Fatalf("cleared = %v, err = %v", cleared, err)
	}
	for key := range checkpointRequestKeys {
		if value, ok := livePod(t, client, "training", "trainer").Annotations[key]; ok {
			t.Errorf("%s = %q is still there", key, value)
		}
	}
}

func TestClearCheckpointRequestLeavesWhatIsNotTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		live func() []runtime.Object
	}{
		{"the pod is gone", func() []runtime.Object { return nil }},
		{"the pod was replaced", func() []runtime.Object {
			p := askedPod("inc-1")
			p.UID = "uid-2"
			return []runtime.Object{p}
		}},
		{"a newer incident asked", func() []runtime.Object { return []runtime.Object{askedPod("inc-2")} }},
		{"no request", func() []runtime.Object { return []runtime.Object{trainingPod()} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(tc.live()...)
			patches, _ := recordPatches(client)
			p := &Platform{client: client}
			cleared, err := p.ClearCheckpointRequest(context.Background(), stampOf(trainingPod(), "inc-1"))
			if err != nil || cleared || *patches != 0 {
				t.Fatalf("cleared = %v, err = %v, patches = %d; want nothing written", cleared, err, *patches)
			}
		})
	}
}

// The write itself is guarded: what changed after the read refuses it whole.
func TestClearCheckpointRequestGuardsTheWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
	}{
		{"replaced", func(p *corev1.Pod) { p.UID = "uid-2" }},
		{"asked by a newer incident", func(p *corev1.Pod) {
			maps.Copy(p.Annotations, checkpointRequest("inc-2").Annotations())
		}},
		{"new deadline", func(p *corev1.Pod) { p.Annotations[checkpoint.AnnotationDeadlineAt] = "2026-08-05T12:00:00Z" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := askedPod("inc-1")
			live := askedPod("inc-1")
			tc.change(live)
			client := fake.NewSimpleClientset(live)
			client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, read.DeepCopy(), nil
			})
			p := &Platform{client: client}
			cleared, err := p.ClearCheckpointRequest(context.Background(), stampOf(read, "inc-1"))
			if err == nil || cleared {
				t.Fatalf("cleared = %v, err = %v; want the write refused", cleared, err)
			}
			got, err := client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), "training", "trainer")
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(got.(*corev1.Pod).Annotations, live.Annotations) {
				t.Fatalf("annotations = %v, want them untouched", got.(*corev1.Pod).Annotations)
			}
		})
	}
}

func TestClearCheckpointRequestReportsFailures(t *testing.T) {
	pods := schema.GroupResource{Resource: "pods"}
	for _, tc := range []struct {
		name, verb string
		err        error
		conflict   bool
		fails      bool
	}{
		{"read", "get", apierrors.NewInternalError(errors.New("down")), false, true},
		{"refused", "patch", apierrors.NewForbidden(pods, "trainer", nil), false, true},
		{"409", "patch", apierrors.NewConflict(pods, "trainer", nil), true, true},
		{"422", "patch", apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, "trainer", nil), true, true},
		{"gone at the write", "patch", apierrors.NewNotFound(pods, "trainer"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p1 := askedPod("inc-1")
			client := fake.NewSimpleClientset(p1)
			client.PrependReactor(tc.verb, "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, tc.err
			})
			p := &Platform{client: client}
			cleared, err := p.ClearCheckpointRequest(context.Background(), stampOf(p1, "inc-1"))
			if cleared || (err != nil) != tc.fails || errors.Is(err, platform.ErrCheckpointConflict) != tc.conflict {
				t.Fatalf("cleared = %v, err = %v", cleared, err)
			}
		})
	}
	p := &Platform{client: fake.NewSimpleClientset()}
	for _, s := range []platform.StampedWorkload{
		{Name: "a", UID: "u", IncidentID: "i"}, {Namespace: "n", UID: "u", IncidentID: "i"},
		{Namespace: "n", Name: "a", IncidentID: "i"}, {Namespace: "n", Name: "a", UID: "u"},
		{Namespace: "n", Name: "a", UID: "u", IncidentID: "i", Round: 1},
	} {
		if _, err := p.ClearCheckpointRequest(context.Background(), s); !errors.Is(err, platform.ErrCheckpointScope) {
			t.Errorf("%+v: err = %v, want ErrCheckpointScope", s, err)
		}
	}
}

func TestListCheckpointStampsReadsEveryPageAndNamespace(t *testing.T) {
	asked := askedPod("inc-1")
	noticed := trainingPod()
	noticed.Name, noticed.UID = "noticed", "uid-3"
	maps.Copy(noticed.Annotations, checkpointAdvisory("inc-3", 4).Annotations())
	withdrawn := trainingPod()
	withdrawn.Name, withdrawn.UID = "withdrawn", "uid-4"
	maps.Copy(withdrawn.Annotations, checkpointAdvisory("inc-3", 4).Annotations())
	maps.Copy(withdrawn.Annotations, checkpoint.WithdrawalAnnotations(checkpointNow))
	finished := askedPod("inc-2")
	finished.Namespace, finished.Name, finished.UID = "elsewhere", "done", "uid-9"
	finished.Status.Phase = corev1.PodSucceeded
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		list := action.(k8stesting.ListActionImpl)
		if list.GetNamespace() != metav1.NamespaceAll || list.ListOptions.Limit != stampListPage {
			t.Errorf("list of namespace %q with limit %d", list.GetNamespace(), list.ListOptions.Limit)
		}
		switch list.ListOptions.Continue {
		case "":
			return true, &corev1.PodList{ListMeta: metav1.ListMeta{Continue: "next"}, Items: []corev1.Pod{*trainingPod(), *asked, *noticed, *withdrawn}}, nil
		case "next":
			return true, &corev1.PodList{Items: []corev1.Pod{*finished}}, nil
		}
		return true, nil, errors.New("unknown page")
	})
	p := &Platform{client: client}
	got, err := p.ListCheckpointStamps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []platform.StampedWorkload{
		stampOf(asked, "inc-1"), noticeOf(asked, "inc-1", 1), noticeOf(noticed, "inc-3", 4),
		stampOf(finished, "inc-2"), noticeOf(finished, "inc-2", 1),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	client.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.ListActionImpl).ListOptions.Continue == "next" {
			return true, nil, errors.New("page lost")
		}
		return false, nil, nil
	})
	if got, err := p.ListCheckpointStamps(context.Background()); err == nil || got != nil {
		t.Fatalf("got %v, err = %v; a listing that lost a page is not an answer", got, err)
	}
}

// The removal, and the command the operator prints for a request the
// controller could not remove, take off the same keys.
func TestCheckpointRequestKeysAreTheProtocols(t *testing.T) {
	keys := slices.Sorted(maps.Keys(checkpointRequestKeys))
	if want := slices.Sorted(slices.Values(checkpoint.RequestAnnotations)); !slices.Equal(keys, want) {
		t.Fatalf("the removal takes off %q, the protocol has %q", keys, want)
	}
}

// Of all keys on the pod, only the time of the withdrawal is written.
func TestWithdrawStampedAdvisoryOnlyDatesTheWithdrawal(t *testing.T) {
	for name, tc := range map[string]struct {
		change   func(*corev1.Pod)
		at, want time.Time
	}{
		"standing":                               {at: checkpointNow.Add(time.Minute), want: checkpointNow.Add(time.Minute)},
		"the clock is behind that of the notice": {at: checkpointNow.Add(-time.Hour), want: checkpointNow},
		"an earlier round was withdrawn": {
			change: func(p *corev1.Pod) {
				maps.Copy(p.Annotations, checkpoint.WithdrawalAnnotations(checkpointNow.Add(-time.Hour)))
			},
			at: checkpointNow.Add(time.Minute), want: checkpointNow.Add(time.Minute),
		},
		"no node, padded values": {
			change: func(p *corev1.Pod) {
				p.Spec.NodeName = ""
				p.Annotations[checkpoint.AnnotationAdvisoryIncident] = " inc-1 "
				p.Annotations[checkpoint.AnnotationAdvisoryRound] = " 1 "
			},
			at: checkpointNow.Add(time.Minute), want: checkpointNow.Add(time.Minute),
		},
	} {
		t.Run(name, func(t *testing.T) {
			pod := askedPod("inc-1")
			if tc.change != nil {
				tc.change(pod)
			}
			want := maps.Clone(pod.Annotations)
			maps.Copy(want, checkpoint.WithdrawalAnnotations(tc.want))
			client := fake.NewSimpleClientset(pod)
			p := &Platform{client: client}
			withdrawn, err := p.WithdrawStampedAdvisory(context.Background(), noticeOf(pod, "inc-1", 1), tc.at)
			if err != nil || !withdrawn {
				t.Fatalf("withdrawn = %v, err = %v", withdrawn, err)
			}
			got := livePod(t, client, "training", "trainer").Annotations
			if !maps.Equal(got, want) {
				t.Fatalf("annotations after the withdrawal:\n%v\nwant\n%v", got, want)
			}
			if !checkpoint.IsAdvisoryWithdrawn(got) {
				t.Fatal("a reader still sees the notice in force")
			}

			patches, _ := recordPatches(client)
			withdrawn, err = p.WithdrawStampedAdvisory(context.Background(), noticeOf(pod, "inc-1", 1), tc.at.Add(time.Hour))
			if err != nil || withdrawn || *patches != 0 {
				t.Fatalf("second withdrawal: withdrawn = %v, err = %v, patches = %d; want nothing to do", withdrawn, err, *patches)
			}
		})
	}
}

func TestWithdrawStampedAdvisoryLeavesWhatIsNotTheNotice(t *testing.T) {
	replaced := askedPod("inc-1")
	replaced.UID = "uid-2"
	newer := askedPod("inc-1")
	maps.Copy(newer.Annotations, checkpointAdvisory("inc-1", 2).Annotations())
	for name, live := range map[string][]runtime.Object{
		"the pod is gone":      nil,
		"the pod was replaced": {replaced},
		"another incident's":   {askedPod("inc-2")},
		"a newer round's":      {newer},
		"no notice on the pod": {trainingPod()},
	} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewSimpleClientset(live...)
			patches, _ := recordPatches(client)
			p := &Platform{client: client}
			withdrawn, err := p.WithdrawStampedAdvisory(context.Background(), noticeOf(trainingPod(), "inc-1", 1), checkpointNow)
			if err != nil || withdrawn || *patches != 0 {
				t.Fatalf("withdrawn = %v, err = %v, patches = %d; want nothing written", withdrawn, err, *patches)
			}
		})
	}
}

// The write itself is guarded: what changed after the read refuses it.
func TestWithdrawStampedAdvisoryGuardsTheWrite(t *testing.T) {
	for name, change := range map[string]func(*corev1.Pod){
		"replaced": func(p *corev1.Pod) { p.UID = "uid-2" },
		"another incident's notice": func(p *corev1.Pod) {
			p.Annotations[checkpoint.AnnotationAdvisoryIncident] = "inc-2"
		},
		"a newer round's notice": func(p *corev1.Pod) {
			p.Annotations[checkpoint.AnnotationAdvisoryRound] = "2"
		},
		"withdrawn meanwhile": func(p *corev1.Pod) {
			maps.Copy(p.Annotations, checkpoint.WithdrawalAnnotations(checkpointNow.Add(time.Second)))
		},
	} {
		for _, dated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, withdrawal key present before: %v", name, dated), func(t *testing.T) {
				read, live := askedPod("inc-1"), askedPod("inc-1")
				if dated {
					for _, p := range []*corev1.Pod{read, live} {
						maps.Copy(p.Annotations, checkpoint.WithdrawalAnnotations(checkpointNow.Add(-time.Hour)))
					}
				}
				change(live)
				client := fake.NewSimpleClientset(live)
				client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, read.DeepCopy(), nil
				})
				p := &Platform{client: client}
				withdrawn, err := p.WithdrawStampedAdvisory(context.Background(), noticeOf(read, "inc-1", 1), checkpointNow.Add(time.Minute))
				if err == nil || withdrawn {
					t.Fatalf("withdrawn = %v, err = %v; want the write refused", withdrawn, err)
				}
				got, err := client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), "training", "trainer")
				if err != nil {
					t.Fatal(err)
				}
				if !maps.Equal(got.(*corev1.Pod).Annotations, live.Annotations) {
					t.Fatalf("annotations = %v, want them untouched", got.(*corev1.Pod).Annotations)
				}
			})
		}
	}
}

func TestWithdrawStampedAdvisoryReportsFailures(t *testing.T) {
	pods := schema.GroupResource{Resource: "pods"}
	for _, tc := range []struct {
		name, verb string
		err        error
		conflict   bool
		fails      bool
	}{
		{"read", "get", apierrors.NewInternalError(errors.New("down")), false, true},
		{"refused", "patch", apierrors.NewForbidden(pods, "trainer", nil), false, true},
		{"409", "patch", apierrors.NewConflict(pods, "trainer", nil), true, true},
		{"422", "patch", apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, "trainer", nil), true, true},
		{"gone at the write", "patch", apierrors.NewNotFound(pods, "trainer"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := askedPod("inc-1")
			client := fake.NewSimpleClientset(pod)
			client.PrependReactor(tc.verb, "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, tc.err
			})
			p := &Platform{client: client}
			withdrawn, err := p.WithdrawStampedAdvisory(context.Background(), noticeOf(pod, "inc-1", 1), checkpointNow)
			if withdrawn || (err != nil) != tc.fails || errors.Is(err, platform.ErrCheckpointConflict) != tc.conflict {
				t.Fatalf("withdrawn = %v, err = %v", withdrawn, err)
			}
		})
	}
	pod := askedPod("inc-1")
	p := &Platform{client: fake.NewSimpleClientset(pod)}
	for _, tc := range []struct {
		s  platform.StampedWorkload
		at time.Time
	}{
		{stampOf(pod, "inc-1"), checkpointNow},
		{noticeOf(pod, "inc-1", -1), checkpointNow},
		{noticeOf(pod, "inc-1", 1), time.Time{}},
		{platform.StampedWorkload{Namespace: "training", Name: "trainer", IncidentID: "inc-1", Round: 1}, checkpointNow},
	} {
		if withdrawn, err := p.WithdrawStampedAdvisory(context.Background(), tc.s, tc.at); withdrawn || !errors.Is(err, platform.ErrCheckpointScope) {
			t.Errorf("%+v at %v: withdrawn = %v, err = %v, want ErrCheckpointScope", tc.s, tc.at, withdrawn, err)
		}
	}
}
