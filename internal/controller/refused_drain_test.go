// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeneuron/kubeneuron/internal/cloud/stepfailure"
	"github.com/kubeneuron/kubeneuron/internal/notify/webhook"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// refusingDrain refuses every drain because of one pod, in the platform's words.
type refusingDrain struct {
	stackPlatform
	pod string
}

func (p *refusingDrain) Drain(context.Context, string, platform.DrainOptions) error {
	return owntext.Errorf("1 pod(s) on the node have no controller and cannot be evicted (%s)", p.pod)
}

// onePodAPI has one pod on the node. It refuses its eviction, or accepts it and
// keeps the pod.
func onePodAPI(t *testing.T, namespace, name string, refusal *apierrors.StatusError) http.HandlerFunc {
	controller := true
	list := corev1.PodList{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
		Items: []corev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace, Name: name, UID: "uid-1",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "owner", UID: "uid-2", Controller: &controller}},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}},
	}
	return func(w http.ResponseWriter, r *http.Request) {
		var answer any = list
		code := http.StatusOK
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/pods":
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/"+namespace+"/pods/"+name:
			pod := list.Items[0]
			pod.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
			answer = pod
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/"+namespace+"/pods/"+name+"/eviction":
			status := metav1.Status{Status: metav1.StatusSuccess, Code: http.StatusCreated}
			if refusal != nil {
				status = refusal.ErrStatus
			}
			status.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}
			answer, code = status, int(status.Code)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if err := json.NewEncoder(w).Encode(answer); err != nil {
			t.Error(err)
		}
	}
}

// apiDrain drains through the production platform adapter.
type apiDrain struct {
	stackPlatform
	drain func(context.Context, string, platform.DrainOptions) error
}

func (p *apiDrain) Drain(ctx context.Context, node string, opts platform.DrainOptions) error {
	return p.drain(ctx, node, opts)
}

// The pods that stopped a drain are named in the details of the history, which
// need the diagnostics permission, and nowhere else.
func TestRefusedDrainNamesThePodsInTheDetailsOnly(t *testing.T) {
	const pod = "team-a/notebook"
	drainedPodStaysInTheDetails(t, &refusingDrain{pod: pod}, pod, "1 pod(s) on the node have no controller and cannot be evicted ("+pod+")", "")
}

// So are the pods of a drain that ran out of time or could not evict a pod. The
// result has their number in the first case. No text of the API is stored.
func TestStoppedDrainNamesThePodsInTheDetailsOnly(t *testing.T) {
	const pod = "team-a/trainer"
	budget := apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
	budget.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: policyv1.DisruptionBudgetCause, Message: "The disruption budget secret-budget needs 1 healthy pods"}}
	forbidden := apierrors.NewForbidden(corev1.Resource("pods"), "trainer", errors.New("secret-role"))
	for name, tc := range map[string]struct {
		refusal        *apierrors.StatusError
		detail, result string
	}{
		"a disruption budget refuses": {
			budget,
			stepfailure.Timeout + ": the eviction of 1 pod(s) was not confirmed (" + pod + "); a disruption budget refused the eviction of 1 of them; kubectl get pdb -n <namespace> lists the budgets",
			stepfailure.Timeout + ": the eviction of 1 pod(s) was not confirmed; a disruption budget refused the eviction of 1 of them",
		},
		"the pod does not leave": {
			nil,
			stepfailure.Timeout + ": 1 pod(s) were still on the node (" + pod + ")",
			stepfailure.Timeout + ": 1 pod(s) were still on the node",
		},
		"the eviction fails": {
			forbidden,
			"the eviction of " + pod + " failed: " + stepfailure.Permission,
			stepfailure.Permission,
		},
	} {
		t.Run(name, func(t *testing.T) {
			plat := platformOver(t, onePodAPI(t, "team-a", "trainer", tc.refusal))
			drainedPodStaysInTheDetails(t, &apiDrain{drain: plat.Drain}, pod, tc.detail, "FAILED: "+tc.result)
		})
	}
}

// drainedPodStaysInTheDetails runs a playbook whose Drain stops because of pod.
// It wants that detail and, unless empty, that result.
func drainedPodStaysInTheDetails(t *testing.T, plat platform.Platform, pod, wantDetail, wantResult string) {
	t.Helper()
	c, st, notifier := walkFixture(t, false)
	c.platform = plat
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{
		"drain": {Name: "drain", Target: "node", Steps: []playbook.Step{{Name: "drain", Action: "platform.drain", Timeout: playbook.Duration(time.Second)}}},
	}, []playbook.Policy{{Class: types.ClassECCDBE, Playbook: "drain"}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	id := openIncidentFor(t, c, types.ClassECCDBE)
	drive(t, c, st, id, types.StateNeedsHuman)
	entries := trail(t, st, id)
	if detail := failedDetail(t, entries); detail != wantDetail {
		t.Errorf("the failed step's detail is %q, want %q", detail, wantDetail)
	}
	if i := slices.IndexFunc(entries, failedStepRow); wantResult != "" && entries[i].Result != wantResult {
		t.Errorf("the failed step's result is %q, want %q", entries[i].Result, wantResult)
	}
	for _, e := range entries {
		if text := fmt.Sprint(e.Result, e.Params); strings.Contains(text, "secret-") {
			t.Errorf("the row of %s has text of the API: %s", e.Action, text)
		}
		if strings.Contains(e.Result, pod) {
			t.Errorf("the result of %s names the pod: %q", e.Action, e.Result)
		}
	}
	for _, e := range types.WithholdDetails(entries) {
		if strings.Contains(fmt.Sprint(e.Result, e.Params), pod) {
			t.Errorf("a reader without the diagnostics permission gets the pod: %+v", e)
		}
	}
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	if len(notifier.events) == 0 {
		t.Fatal("no notification was sent")
	}
	for _, ev := range notifier.events {
		body, err := json.Marshal(webhook.Payload{Version: 1, Kind: string(ev.Kind), Message: ev.Message, Incident: ev.Incident})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), pod) || strings.Contains(string(body), "secret-") {
			t.Errorf("a notification names the pod: %s", body)
		}
	}
}
