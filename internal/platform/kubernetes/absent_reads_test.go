// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
)

// readAnswer is one way the API server, or the way to it, answers a request
// without giving the object. Only the first says that the object is absent.
type readAnswer struct {
	name   string
	err    error
	absent bool
}

func readAnswers(resource schema.GroupResource) []readAnswer {
	return []readAnswer{
		{"not found", apierrors.NewNotFound(resource, "asked-for"), true},
		{"internal error", apierrors.NewInternalError(errors.New("storage is down")), false},
		{"server timeout", apierrors.NewServerTimeout(resource, "get", 1), false},
		{"forbidden", apierrors.NewForbidden(resource, "asked-for", errors.New("no access")), false},
		{"deadline", context.DeadlineExceeded, false},
		{"transport", errors.New("connection refused"), false},
	}
}

// Only NotFound for the read or for the write says that the pod a checkpoint
// notice is about is gone; every other answer is an error of its own.
func TestOnlyNotFoundReadsAsAGoneCheckpointPod(t *testing.T) {
	ctx := context.Background()
	request := func(p *Platform, w platform.Workload) error {
		_, err := p.RequestCheckpoint(ctx, checkpointPolicy(), "n1", w, checkpointRequest("inc-1"), time.Time{})
		return err
	}
	advise := func(p *Platform, w platform.Workload) error {
		return p.AdviseCheckpoint(ctx, advisoryPolicy(), "n1", w, checkpointAdvisory("inc-1", 1))
	}
	withdraw := func(p *Platform, w platform.Workload) error {
		_, err := p.WithdrawAdvisory(ctx, advisoryPolicy(), "n1", w, "inc-1", 1, checkpointNow.Add(time.Minute))
		return err
	}
	for _, call := range []struct {
		name string
		do   func(*Platform, platform.Workload) error
	}{{"request", request}, {"advise", advise}, {"withdraw", withdraw}} {
		for _, verb := range []string{"get", "patch"} {
			for _, answer := range readAnswers(schema.GroupResource{Resource: "pods"}) {
				t.Run(call.name+"/"+verb+"/"+answer.name, func(t *testing.T) {
					pod := trainingPod()
					client := fake.NewSimpleClientset(pod)
					p := &Platform{client: client}
					if call.name == "withdraw" {
						if err := advise(p, listedWorkload(pod)); err != nil {
							t.Fatal(err)
						}
					}
					answered := 0
					client.PrependReactor(verb, "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
						answered++
						return true, nil, answer.err
					})
					err := call.do(p, listedWorkload(pod))
					if answered != 1 || err == nil || errors.Is(err, platform.ErrCheckpointWorkloadGone) != answer.absent {
						t.Fatalf("err = %v after %d answers, want the pod reported gone: %v", err, answered, answer.absent)
					}
					if !answer.absent && !errors.Is(err, answer.err) {
						t.Fatalf("err = %v, want it to carry %v", err, answer.err)
					}
				})
			}
		}
	}
}

// answeringNodes is a node cache that answers every Get with one error.
type answeringNodes struct {
	corelisters.NodeLister
	err error
}

func (l answeringNodes) Get(string) (*corev1.Node, error) { return nil, l.err }

// NotFound from the synced node cache says that the Node is absent, without a
// live read. Any other error of the cache says nothing: the live read decides.
func TestOnlyNotFoundInTheNodeCacheReadsAsAnAbsentNode(t *testing.T) {
	ctx := context.Background()
	for name, read := range map[string]func(*Platform) (bool, error){
		"NodeLabels": func(p *Platform) (bool, error) {
			_, found, err := p.NodeLabels(ctx, "n1")
			return found, err
		},
		"NodeUID": func(p *Platform) (bool, error) {
			_, found, err := p.NodeUID(ctx, "n1")
			return found, err
		},
		"NodeResources": func(p *Platform) (bool, error) {
			_, found, err := p.NodeResources(ctx, "n1")
			return found, err
		},
	} {
		for _, answer := range readAnswers(schema.GroupResource{Resource: "nodes"}) {
			t.Run(name+"/"+answer.name, func(t *testing.T) {
				// The live Node exists, so the two sources differ.
				client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1", UID: "uid-n1"}})
				p := &Platform{client: client}
				var cached corelisters.NodeLister = answeringNodes{err: answer.err}
				p.nodeLister.Store(&cached)
				found, err := read(p)
				live := len(client.Actions())
				if err != nil || found == answer.absent || (live == 0) != answer.absent {
					t.Fatalf("found = %v, %v after %d live reads, want absent from the cache: %v", found, err, live, answer.absent)
				}
			})
		}
	}
}

// A claim or a device API is reported absent on NotFound alone; every other
// answer keeps a reason that does not say so.
func TestOnlyNotFoundIsReportedAsAnAbsentClaimOrDeviceAPI(t *testing.T) {
	ctx := context.Background()
	for _, answer := range readAnswers(draResourceClaims.GroupResource()) {
		t.Run("claim/"+answer.name, func(t *testing.T) {
			p, dyn := claimPlatform(claimObject("c", "gpu.nvidia.com"))
			dyn.PrependReactor("get", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, answer.err })
			_, err := p.ClaimsHoldGPU(ctx, platform.Workload{Namespace: "default", Name: "trainer", ResourceClaims: []string{"c"}})
			var claimErr *platform.ClaimReadError
			if !errors.As(err, &claimErr) || (claimErr.Reason == claimReasonNotFound) != answer.absent {
				t.Fatalf("err = %v, want reason %q: %v", err, claimReasonNotFound, answer.absent)
			}
		})
	}
	for _, answer := range readAnswers(draResourceSlices.GroupResource()) {
		t.Run("device API/"+answer.name, func(t *testing.T) {
			p, dyn := draHealthPlatform([]string{"n1"})
			dyn.PrependReactor("list", "resourceslices", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, answer.err })
			_, err := p.DRAHealth(ctx)
			var healthErr *platform.DRAHealthError
			if !errors.As(err, &healthErr) || (healthErr.Reason == draReasonAPIUnavailable) != answer.absent {
				t.Fatalf("err = %v, want reason %q: %v", err, draReasonAPIUnavailable, answer.absent)
			}
		})
	}
}

// contextReads resolves the context of contextPod against a cluster that
// holds what the pod's labels name, with one answer for one kind of request.
func contextReads(t *testing.T, which platform.ContextSelection, verb string, gvr schema.GroupVersionResource, answer error) (platform.WorkloadContext, []k8stesting.Action) {
	t.Helper()
	kueue := unstructuredObject(kueueWorkloadsLegacy, "Workload", "ml-training", "job-trainer", nil)
	kueue.SetLabels(map[string]string{kueueJobUIDLbl: "uid-job"})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		kueueWorkloads: "WorkloadList", kueueWorkloadsLegacy: "WorkloadList", rayClusters: "RayClusterList", rayJobs: "RayJobList",
	}, kueue,
		unstructuredObject(rayClusters, "RayCluster", "ml-training", "run-42-raycluster", nil),
		unstructuredObject(rayJobs, "RayJob", "ml-training", "run-42", nil))
	answered := false
	dyn.PrependReactor(verb, gvr.Resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetResource() != gvr {
			return false, nil, nil
		}
		answered = true
		return true, nil, answer
	})
	pod := contextPod()
	p := &Platform{client: fake.NewSimpleClientset(pod), dynamic: dyn}
	got := p.ResolveWorkloadContext(context.Background(), listedWorkload(pod), which)
	if !answered {
		t.Fatalf("no %s of %s was asked for", verb, gvr.Resource)
	}
	return got, dyn.Actions()
}

// The older Kueue version is asked only when the newer one is not served.
// Every other answer is reported, and not replaced by the older version's.
func TestKueueFallsBackOnlyWhenTheVersionIsNotServed(t *testing.T) {
	answers := append(readAnswers(kueueWorkloads.GroupResource()), readAnswer{"no match", &meta.NoResourceMatchError{PartialResource: kueueWorkloads}, true})
	for _, answer := range answers {
		t.Run(answer.name, func(t *testing.T) {
			got, actions := contextReads(t, platform.ContextSelection{Kueue: true}, "list", kueueWorkloads, answer.err)
			older := len(actions) == 2 && actions[1].GetResource() == kueueWorkloadsLegacy
			_, observed := got.Context["kueue"]
			if older != answer.absent || observed != answer.absent || (got.NotObserved["kueue"] == "") != answer.absent {
				t.Fatalf("context = %s, not observed = %v after %d reads, want the older version read: %v", got.Context["kueue"], got.NotObserved, len(actions), answer.absent)
			}
		})
	}
}

// Only NotFound for the named RayCluster says that it does not exist. The
// NotFound of an API group that is not served names no kind and says nothing
// about the cluster, and neither does any other answer.
func TestOnlyNotFoundReadsAsAnAbsentRayCluster(t *testing.T) {
	notServed := apierrors.NewGenericServerResponse(404, "get", schema.GroupResource{}, "", "the server could not find the requested resource", 0, false)
	answers := append(readAnswers(rayClusters.GroupResource()), readAnswer{"group not served", notServed, false})
	for _, answer := range answers {
		t.Run(answer.name, func(t *testing.T) {
			got, _ := contextReads(t, platform.ContextSelection{KubeRay: true}, "get", rayClusters, answer.err)
			raw, observed := got.Context["ray"]
			if observed != answer.absent || (got.NotObserved["kuberay"] == "") != answer.absent {
				t.Fatalf("ray = %s, not observed = %v, want an absent cluster: %v", raw, got.NotObserved, answer.absent)
			}
			if !answer.absent {
				return
			}
			var ray map[string]any
			if err := json.Unmarshal(raw, &ray); err != nil || ray["cluster_found"] != false {
				t.Fatalf("ray = %s (%v), want cluster_found false", raw, err)
			}
		})
	}
}

// A RayJob that is gone leaves the context of its cluster in place; a read of
// it that fails otherwise is reported.
func TestOnlyNotFoundReadsAsAnAbsentRayJob(t *testing.T) {
	for _, answer := range readAnswers(rayJobs.GroupResource()) {
		t.Run(answer.name, func(t *testing.T) {
			got, _ := contextReads(t, platform.ContextSelection{KubeRay: true}, "get", rayJobs, answer.err)
			if _, observed := got.Context["ray"]; observed != answer.absent || (got.NotObserved["kuberay"] == "") != answer.absent {
				t.Fatalf("ray = %s, not observed = %v, want the context kept: %v", got.Context["ray"], got.NotObserved, answer.absent)
			}
		})
	}
}

// A listing that fails does not say that the node has no pods left, also
// while the caller's time is not over.
func TestAFailedPodListingIsNotAnEmptyNode(t *testing.T) {
	for name, wait := range map[string]func(context.Context, *Platform) error{
		"drain": func(ctx context.Context, p *Platform) error {
			return p.waitDrained(ctx, "n1", platform.DrainOptions{}, time.NewTicker(time.Millisecond))
		},
		"evicted pods": func(ctx context.Context, p *Platform) error {
			return p.WaitWorkloadsGone(ctx, "n1", []platform.Workload{{Namespace: "training", Name: "trainer"}})
		},
	} {
		for _, answer := range readAnswers(schema.GroupResource{Resource: "pods"}) {
			t.Run(name+"/"+answer.name, func(t *testing.T) {
				client := fake.NewSimpleClientset()
				client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, answer.err })
				if err := wait(t.Context(), &Platform{client: client}); !errors.Is(err, answer.err) {
					t.Fatalf("err = %v, want %v", err, answer.err)
				}
			})
		}
	}
}

// A node is reported as removed only when the watch says it was deleted.
func TestOnlyADeletedEventRemovesANode(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1"},
		Status:     corev1.NodeStatus{Capacity: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("8")}},
	}
	events := watch.NewFake()
	client := fake.NewClientset()
	client.PrependWatchReactor("nodes", k8stesting.DefaultWatchReactor(events, nil))
	got, err := (&Platform{client: client}).WatchNodes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name string
		send func(runtime.Object)
		want platform.NodeEventType
	}{
		{"added", events.Add, platform.NodeAdded},
		{"modified", events.Modify, platform.NodeUpdated},
		{"deleted", events.Delete, platform.NodeRemoved},
	} {
		step.send(node)
		if ev := <-got; ev.Type != step.want || ev.Node.Name != "n1" {
			t.Fatalf("%s: event %v of %q, want %v", step.name, ev.Type, ev.Node.Name, step.want)
		}
	}
}
