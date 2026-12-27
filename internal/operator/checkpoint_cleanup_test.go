// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/jsonpath"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
)

// cleanupRig is an installation on a fake API server, whose controller has
// the checkpoint role, and the operator that reconciles it.
type cleanupRig struct {
	t        *testing.T
	api      client.Client
	operator *KubeNeuronReconciler
	events   *record.FakeRecorder
	// bindingUpdates scripts the error of a write to the checkpoint binding.
	bindingUpdates error
	// reads, writes and statusWrites script the errors of the operator's other
	// calls, by the name of the object.
	reads, writes map[string]error
	statusWrites  error
	// lists is the error of a list of policies.
	lists error
	// cached is what the operator's next read of the installation returns, as
	// from a cache that lags behind.
	cached *kubeneuronv1alpha1.KubeNeuron
}

const (
	cleanupSummaryName = "fleet" + inventory.Suffix
	cleanupRuntimeName = "fleet" + RuntimeConfigSuffix
)

func newCleanupRig(t *testing.T) *cleanupRig {
	t.Helper()
	rig := newUnusedCheckpointRig(t)
	rig.switchTo(true)
	rig.reconcile()
	rig.assertBound(true)
	rig.assertCondition("")
	return rig
}

func newUnusedCheckpointRig(t *testing.T) *cleanupRig {
	t.Helper()
	var roles []client.Object
	for _, role := range staticControllerClusterRoles(t) {
		roles = append(roles, role)
	}
	api, operator := reconcileObservabilityFixture(t, testKubeNeuron(), roles...)
	rig := &cleanupRig{t: t, api: api, operator: operator, events: record.NewFakeRecorder(100)}
	operator.Recorder = rig.events
	operator.Client = interceptor.NewClient(api.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
			if object.GetName() == "fleet-controller-checkpoint" && rig.bindingUpdates != nil {
				return rig.bindingUpdates
			}
			if err := rig.writes[object.GetName()]; err != nil {
				return err
			}
			return c.Update(ctx, object, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if err := rig.reads[key.Name]; err != nil {
				return err
			}
			if installation, ok := object.(*kubeneuronv1alpha1.KubeNeuron); ok && rig.cached != nil {
				rig.cached.DeepCopyInto(installation)
				rig.cached = nil
				return nil
			}
			return c.Get(ctx, key, object, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*kubeneuronv1alpha1.GPURemediationPolicyList); ok && rig.lists != nil {
				return rig.lists
			}
			return c.List(ctx, list, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, object client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if rig.statusWrites != nil {
				return rig.statusWrites
			}
			return c.SubResource(subresource).Patch(ctx, object, patch, opts...)
		},
	})
	return rig
}

// reconcileFails wants a pass that ends with want.
func (rig *cleanupRig) reconcileFails(want error) {
	rig.t.Helper()
	if _, err := rig.operator.Reconcile(rig.t.Context(), fleetRequest); !errors.Is(err, want) {
		rig.t.Fatalf("Reconcile() error = %v, want %v", err, want)
	}
}

// published is the runtime configuration that the controller loads.
func (rig *cleanupRig) published() map[string]string {
	rig.t.Helper()
	var published corev1.ConfigMap
	if err := rig.api.Get(rig.t.Context(), client.ObjectKey{Namespace: "kube-neuron-system", Name: cleanupRuntimeName}, &published); err != nil {
		rig.t.Fatal(err)
	}
	return published.Data
}

func (rig *cleanupRig) installation() *kubeneuronv1alpha1.KubeNeuron {
	rig.t.Helper()
	var installation kubeneuronv1alpha1.KubeNeuron
	if err := rig.api.Get(rig.t.Context(), fleetRequest.NamespacedName, &installation); err != nil {
		rig.t.Fatal(err)
	}
	return &installation
}

func (rig *cleanupRig) edit(change func(*kubeneuronv1alpha1.KubeNeuron)) {
	rig.t.Helper()
	installation := rig.installation()
	change(installation)
	installation.Generation++
	if err := rig.api.Update(rig.t.Context(), installation); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *cleanupRig) switchTo(on bool) {
	rig.t.Helper()
	rig.edit(func(installation *kubeneuronv1alpha1.KubeNeuron) {
		installation.Spec.Safety.CheckpointCoordination = &kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: on, Namespaces: []string{"ml"}}
	})
}

func (rig *cleanupRig) reconcile() time.Duration {
	rig.t.Helper()
	result, err := rig.operator.Reconcile(rig.t.Context(), fleetRequest)
	if err != nil {
		rig.t.Fatalf("Reconcile() error = %v", err)
	}
	return result.RequeueAfter
}

// startedAgo moves the start of the clean-up into the past.
func (rig *cleanupRig) startedAgo(d time.Duration) {
	rig.t.Helper()
	installation := rig.installation()
	condition := meta.FindStatusCondition(installation.Status.Conditions, checkpointCleanupCondition)
	if condition == nil {
		rig.t.Fatal("no clean-up")
	}
	condition.LastTransitionTime = metav1.NewTime(time.Now().Add(-d))
	if err := rig.api.Status().Update(rig.t.Context(), installation); err != nil {
		rig.t.Fatal(err)
	}
}

// breakPolicy makes the policy name a playbook that does not exist.
func (rig *cleanupRig) breakPolicy() {
	rig.t.Helper()
	var policy kubeneuronv1alpha1.GPURemediationPolicyList
	if err := rig.api.List(rig.t.Context(), &policy); err != nil || len(policy.Items) != 1 {
		rig.t.Fatalf("policies = %d, %v", len(policy.Items), err)
	}
	policy.Items[0].Spec.PlaybookRef = "does-not-exist"
	if err := rig.api.Update(rig.t.Context(), &policy.Items[0]); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *cleanupRig) summary() *corev1.ConfigMap {
	rig.t.Helper()
	var summary corev1.ConfigMap
	if err := rig.api.Get(rig.t.Context(), client.ObjectKey{Namespace: "kube-neuron-system", Name: "fleet" + inventory.Suffix}, &summary); err != nil {
		rig.t.Fatal(err)
	}
	return &summary
}

func (rig *cleanupRig) asked() string {
	rig.t.Helper()
	return rig.summary().Annotations[inventory.CheckpointCleanupRequested]
}

// report does what the controller does once no request is left.
func (rig *cleanupRig) report(token string) {
	rig.t.Helper()
	summary := rig.summary()
	if summary.Data == nil {
		summary.Data = map[string]string{}
	}
	summary.Data[inventory.CheckpointCleanupDone] = token
	if err := rig.api.Update(rig.t.Context(), summary); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *cleanupRig) assertBound(want bool) {
	rig.t.Helper()
	var binding rbacv1.ClusterRoleBinding
	if err := rig.api.Get(rig.t.Context(), client.ObjectKey{Name: "fleet-controller-checkpoint"}, &binding); err != nil {
		rig.t.Fatal(err)
	}
	if got := len(binding.Subjects) == 1; got != want {
		rig.t.Fatalf("subjects of the checkpoint binding = %v, want bound = %v", binding.Subjects, want)
	}
}

// assertCondition checks the reason of CheckpointCleanupPending; an empty
// reason wants no condition.
func (rig *cleanupRig) assertCondition(reason string) *metav1.Condition {
	rig.t.Helper()
	condition := meta.FindStatusCondition(rig.installation().Status.Conditions, checkpointCleanupCondition)
	if reason == "" {
		if condition != nil {
			rig.t.Fatalf("condition = %+v, want none", condition)
		}
		return nil
	}
	if condition == nil || condition.Reason != reason || condition.Status != metav1.ConditionTrue {
		rig.t.Fatalf("condition = %+v, want reason %s", condition, reason)
	}
	return condition
}

func (rig *cleanupRig) cleanupEvents() []string {
	return rig.eventsWith(checkpointCleanupCondition)
}

// eventsWith empties the recorder and returns the events that contain text.
func (rig *cleanupRig) eventsWith(text string) []string {
	var found []string
	for {
		select {
		case event := <-rig.events.Events:
			if strings.Contains(event, text) {
				found = append(found, event)
			}
		default:
			return found
		}
	}
}

// The right outlives the switch until the controller reports, and no longer.
func TestCheckpointRightGoesOnceTheControllerReports(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	if again := rig.reconcile(); again != checkpointCleanupCheck {
		t.Fatalf("looks again after %v, want %v", again, checkpointCleanupCheck)
	}
	rig.assertBound(true)
	started := rig.assertCondition(checkpointCleanupInProgress)
	if limit := started.LastTransitionTime.Add(checkpointCleanupLimit).UTC().Format(time.RFC3339); !strings.Contains(started.Message, limit) {
		t.Fatalf("message %q does not name the limit %s", started.Message, limit)
	}
	token := rig.asked()
	if token == "" {
		t.Fatal("the controller was not asked")
	}

	// A report on another switch-off is none.
	rig.report("2020-01-01T00:00:00Z")
	rig.reconcile()
	rig.assertBound(true)
	if again := rig.assertCondition(checkpointCleanupInProgress); !again.LastTransitionTime.Equal(&started.LastTransitionTime) || rig.asked() != token {
		t.Fatalf("a second pass moved the start: %+v, %q", again, rig.asked())
	}

	rig.report(token)
	rig.reconcile()
	rig.assertBound(false)
	rig.assertCondition("")
	if asked := rig.asked(); asked != "" {
		t.Fatalf("the controller is still asked: %q", asked)
	}
	// It is over: nothing starts again.
	rig.reconcile()
	rig.assertBound(false)
	rig.assertCondition("")
	if events := rig.cleanupEvents(); len(events) != 0 {
		t.Fatalf("events = %q, want none", events)
	}
}

// A controller that is down reports nothing. The right goes at the limit all
// the same, and the condition says what may be left and how to remove it.
func TestCheckpointRightGoesAtTheLimitWithoutAReport(t *testing.T) {
	// The longest wait a workload can have been given, and time to report.
	if checkpointCleanupLimit != 40*time.Minute {
		t.Errorf("the right outlives the switch by up to %v, want 40m", checkpointCleanupLimit)
	}
	rig := newCleanupRig(t)
	rig.switchTo(false)
	rig.reconcile()
	rig.startedAgo(checkpointCleanupLimit - time.Minute)
	rig.reconcile()
	rig.assertBound(true)
	rig.assertCondition(checkpointCleanupInProgress)

	rig.startedAgo(checkpointCleanupLimit)
	rig.reconcile()
	rig.assertBound(false)
	left := rig.assertCondition(checkpointCleanupNotReported)
	for _, key := range slices.Concat(checkpoint.RequestAnnotations, checkpoint.AdvisoryAnnotations) {
		if !strings.Contains(left.Message, " "+key+"-") {
			t.Errorf("the command does not remove %s: %s", key, left.Message)
		}
	}
	rig.reconcile()
	rig.assertBound(false)
	if events := rig.cleanupEvents(); len(events) != 1 || !strings.HasPrefix(events[0], corev1.EventTypeWarning) ||
		!strings.Contains(events[0], "has the commands") {
		t.Fatalf("events = %q, want one warning that names the condition", events)
	}

	// The controller is back, and either found nothing or someone ran the
	// command: its late report ends the condition.
	if rig.asked() == "" {
		t.Fatal("the controller is not asked any more")
	}
	rig.report(rig.asked())
	rig.reconcile()
	rig.assertCondition("")
	rig.assertBound(false)
}

// The limit does not wait for a configuration that can be published.
func TestCheckpointRightGoesAtTheLimitWithABrokenConfiguration(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	rig.reconcile()
	rig.startedAgo(checkpointCleanupLimit)
	rig.breakPolicy()
	_, _ = rig.operator.Reconcile(t.Context(), fleetRequest)
	if ready := meta.FindStatusCondition(rig.installation().Status.Conditions, "ConfigurationValid"); ready == nil || ready.Status != metav1.ConditionFalse {
		t.Fatalf("the configuration is not broken: %+v", rig.installation().Status.Conditions)
	}
	rig.assertBound(false)
	rig.assertCondition(checkpointCleanupNotReported)
}

// A pass can begin with an installation as it was before the switch-off was
// recorded. However that pass ends, the clean-up keeps its condition with the
// time it started, so the right goes at the limit.
func TestAStalePassDoesNotForgetTheCleanup(t *testing.T) {
	broken := errors.New("the API server refuses it")
	for name, breakPass := range map[string]func(rig *cleanupRig){
		"the pass succeeds":                    func(*cleanupRig) {},
		"the configuration does not compile":   func(rig *cleanupRig) { rig.breakPolicy() },
		"the configuration is not listed":      func(rig *cleanupRig) { rig.lists = broken },
		"a later step fails":                   func(rig *cleanupRig) { rig.reads = map[string]error{"fleet-agent-auth-reader": broken} },
		"the namespace is not permitted":       func(rig *cleanupRig) { rig.operator.InstallationNamespaces = []string{"elsewhere"} },
		"node-level actions are refused first": func(rig *cleanupRig) { rig.operator.AllowNodeLevelActions = false },
	} {
		t.Run(name, func(t *testing.T) {
			rig := newCleanupRig(t)
			rig.operator.APIReader = rig.api
			rig.switchTo(false)
			stale := rig.installation()
			rig.reconcile()
			started := *rig.assertCondition(checkpointCleanupInProgress)
			breakPass(rig)
			rig.eventsWith("")

			rig.cached = stale
			// A conflict is no failure: the pass starts again soon.
			if again := rig.reconcile(); again != time.Second {
				t.Fatalf("looks again after %v, want %v", again, time.Second)
			}
			if events := rig.eventsWith("ReconcileFailed"); len(events) > 0 {
				t.Errorf("events = %q", events)
			}
			if again := *rig.assertCondition(checkpointCleanupInProgress); again != started {
				t.Fatalf("condition = %+v, was %+v", again, started)
			}
			for range 3 {
				_, _ = rig.operator.Reconcile(t.Context(), fleetRequest)
			}
			if again := *rig.assertCondition(checkpointCleanupInProgress); again != started {
				t.Fatalf("condition = %+v, was %+v", again, started)
			}
			rig.assertBound(true)
			rig.startedAgo(checkpointCleanupLimit)
			_, _ = rig.operator.Reconcile(t.Context(), fleetRequest)
			rig.assertBound(false)
			rig.assertCondition(checkpointCleanupNotReported)
		})
	}
}

// The TLS material is settled also in a pass that ends with a broken
// configuration. A write conflict there is no failure to report.
func TestAConflictOverTheTLSMaterialIsNotReported(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, "fleet-controller-server-ca", errors.New("read it again"))
	refused := errors.New("the API server refuses it")
	const text = "reconcile TLS material while"
	for name, breakPass := range map[string]func(rig *cleanupRig){
		"the configuration does not compile": func(rig *cleanupRig) { rig.breakPolicy() },
		"the configuration is not listed":    func(rig *cleanupRig) { rig.lists = refused },
	} {
		t.Run(name, func(t *testing.T) {
			rig := newCleanupRig(t)
			breakPass(rig)
			rig.eventsWith("")
			rig.reads = map[string]error{"fleet-controller-server-ca": conflict}
			_, _ = rig.operator.Reconcile(t.Context(), fleetRequest)
			if events := rig.eventsWith(text); len(events) != 0 {
				t.Errorf("events after a conflict = %q", events)
			}
			rig.reads = map[string]error{"fleet-controller-server-ca": refused}
			_, _ = rig.operator.Reconcile(t.Context(), fleetRequest)
			if events := rig.eventsWith(text); len(events) != 1 {
				t.Errorf("events after a failure = %q, want one", events)
			}
		})
	}
}

// The limit runs from the switch, whatever step of a pass fails after it, and
// at the limit the right goes although no pass ever got further.
func TestCheckpointLimitHoldsWhenLaterStepsFail(t *testing.T) {
	broken := errors.New("the API server refuses it")
	for name, breakStep := range map[string]func(rig *cleanupRig){
		"the inventory summary is not written":   func(rig *cleanupRig) { rig.writes = map[string]error{cleanupSummaryName: broken} },
		"the inventory summary is not read":      func(rig *cleanupRig) { rig.reads = map[string]error{cleanupSummaryName: broken} },
		"the runtime ConfigMap is not written":   func(rig *cleanupRig) { rig.writes = map[string]error{cleanupRuntimeName: broken} },
		"the grant for agent sign-in is refused": func(rig *cleanupRig) { rig.reads = map[string]error{"fleet-agent-auth-reader": broken} },
	} {
		t.Run(name, func(t *testing.T) {
			rig := newCleanupRig(t)
			rig.switchTo(false)
			breakStep(rig)
			for range 3 {
				rig.reconcileFails(broken)
			}
			started := *rig.assertCondition(checkpointCleanupInProgress)
			rig.assertBound(true)
			rig.reconcileFails(broken)
			if again := *rig.assertCondition(checkpointCleanupInProgress); again != started {
				t.Fatalf("condition = %+v, was %+v", again, started)
			}
			rig.startedAgo(checkpointCleanupLimit)
			rig.reconcileFails(broken)
			rig.assertBound(false)
			rig.assertCondition(checkpointCleanupNotReported)
		})
	}
}

// The controller is asked although a grant that has nothing to do with it
// cannot be made: its report must not wait for that.
func TestCheckpointCleanupIsAskedForWhenAGrantFails(t *testing.T) {
	broken := errors.New("the API server refuses it")
	for _, role := range []string{"fleet-agent-auth-reader", "fleet-autoscaler-status"} {
		t.Run(role, func(t *testing.T) {
			rig := newCleanupRig(t)
			rig.switchTo(false)
			rig.reads = map[string]error{role: broken}
			rig.reconcileFails(broken)
			token := rig.asked()
			if token == "" {
				t.Fatal("the controller was not asked")
			}
			rig.report(token)
			rig.reconcileFails(broken)
			rig.assertBound(false)
			rig.assertCondition("")
		})
	}
}

// A switch is published only once it is recorded: a switch-off with its limit
// and the controller's word on what to clean up, a switch-on without those of
// the earlier switch-off.
func TestCheckpointSwitchIsPublishedOnceItIsRecorded(t *testing.T) {
	broken := errors.New("the API server refuses it")
	for name, tc := range map[string]struct {
		on   bool
		fail func(rig *cleanupRig, err error)
	}{
		"off, no condition":       {fail: func(rig *cleanupRig, err error) { rig.statusWrites = err }},
		"off, no summary":         {fail: func(rig *cleanupRig, err error) { rig.writes = map[string]error{cleanupSummaryName: err} }},
		"on, the condition stays": {on: true, fail: func(rig *cleanupRig, err error) { rig.statusWrites = err }},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newCleanupRig(t)
			// With node-level actions allowed and one pass done, the pass has
			// no other status to write before this one.
			rig.operator.AllowNodeLevelActions = true
			rig.edit(func(installation *kubeneuronv1alpha1.KubeNeuron) { installation.Spec.Safety.NodeLevelActions = true })
			rig.switchTo(!tc.on)
			rig.reconcile()
			before := rig.published()
			rig.switchTo(tc.on)
			tc.fail(rig, broken)
			rig.reconcileFails(broken)
			if !maps.Equal(rig.published(), before) {
				t.Fatal("the switch was published")
			}
			tc.fail(rig, nil)
			rig.reconcile()
			if maps.Equal(rig.published(), before) {
				t.Fatal("the switch was not published")
			}
		})
	}
}

// A summary that cannot be written holds back no configuration but a
// switch-off.
func TestABrokenSummaryDoesNotHoldBackTheConfiguration(t *testing.T) {
	rig := newUnusedCheckpointRig(t)
	rig.reconcile()
	before := rig.published()
	broken := errors.New("the API server refuses it")
	rig.reads = map[string]error{cleanupSummaryName: broken}
	rig.switchTo(true)
	rig.reconcileFails(broken)
	if maps.Equal(rig.published(), before) {
		t.Fatal("the configuration was not published")
	}
}

// A report that cannot be read is none: the clean-up waits for the limit, and
// the right goes there. The failure is still reported.
func TestCheckpointRightGoesAtTheLimitWithAnUnreadableReport(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	rig.reconcile()
	rig.report(rig.asked())
	broken := errors.New("the API server does not answer")
	rig.reads = map[string]error{cleanupSummaryName: broken}
	start := rig.assertCondition(checkpointCleanupInProgress).LastTransitionTime
	if err := rig.operator.continueCheckpointCleanup(t.Context(), rig.installation(), start.Add(checkpointCleanupLimit-time.Second)); !errors.Is(err, broken) {
		t.Fatalf("error = %v, want %v", err, broken)
	}
	rig.assertBound(true)
	rig.assertCondition(checkpointCleanupInProgress)
	if err := rig.operator.continueCheckpointCleanup(t.Context(), rig.installation(), start.Add(checkpointCleanupLimit)); !errors.Is(err, broken) {
		t.Fatalf("error = %v, want %v", err, broken)
	}
	rig.assertBound(false)
	rig.assertCondition(checkpointCleanupNotReported)

	rig.reads = nil
	rig.reconcile()
	rig.assertBound(false)
	rig.assertCondition("")
}

// Each switch-off has a word of its own, although two fall into one second,
// and keeps it whatever else is changed on the installation.
func TestEachCheckpointSwitchOffHasItsOwnWord(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	rig.reconcile()
	first, second := rig.asked(), rig.assertCondition(checkpointCleanupInProgress).LastTransitionTime
	rig.report(first)
	rig.switchTo(true)
	rig.reconcile()
	rig.switchTo(false)
	if err := rig.operator.startCheckpointCleanup(t.Context(), rig.installation(), second.Time); err != nil {
		t.Fatal(err)
	}
	if again := rig.assertCondition(checkpointCleanupInProgress); !again.LastTransitionTime.Equal(&second) {
		t.Fatalf("the second switch-off started at %v, want %v: the test proves nothing", again.LastTransitionTime, second)
	}
	rig.reconcile()
	rig.reconcile()
	rig.assertBound(true)
	rig.assertCondition(checkpointCleanupInProgress)
	word := rig.asked()
	if word == "" || word == first {
		t.Fatalf("asked for %q after %q, want a new word", word, first)
	}

	other := func(installation *kubeneuronv1alpha1.KubeNeuron) {
		installation.Spec.Safety.CheckpointCoordination.Namespaces = append(installation.Spec.Safety.CheckpointCoordination.Namespaces, "more")
	}
	rig.edit(other)
	rig.reconcile()
	if again := rig.asked(); again != word {
		t.Fatalf("asked for %q, was %q", again, word)
	}
	rig.startedAgo(checkpointCleanupLimit)
	rig.reconcile()
	rig.assertCondition(checkpointCleanupNotReported)
	word = rig.asked()
	rig.edit(other)
	rig.reconcile()
	if again := rig.asked(); again != word {
		t.Fatalf("asked for %q after the limit, was %q", again, word)
	}
}

// The cache can show the installation as it was before an earlier pass
// started the clean-up. The one that runs keeps its limit and its word.
func TestAStaleInstallationStartsNoOtherCleanup(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	stale := rig.installation()
	rig.reconcile()
	started, word := *rig.assertCondition(checkpointCleanupInProgress), rig.asked()
	rig.operator.APIReader = rig.api
	if err := rig.operator.startCheckpointCleanup(t.Context(), stale, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if again := *rig.assertCondition(checkpointCleanupInProgress); again != started {
		t.Fatalf("condition = %+v, was %+v", again, started)
	}
	if got := checkpointCleanupToken(stale); got != word || !checkpointCleanupRunning(stale) {
		t.Fatalf("the pass goes on with %q, want %q", got, word)
	}
}

// Nor does a clean-up that is over, with its report, take the right from a
// feature that is on again. A failed look at the stored installation delays
// the end of a clean-up, but not beyond the limit.
func TestAStaleReportDoesNotTakeTheRight(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	rig.reconcile()
	rig.report(rig.asked())
	stale := rig.installation()
	start := rig.assertCondition(checkpointCleanupInProgress).LastTransitionTime
	broken := errors.New("the API server does not answer")
	live := func(err error) client.Client {
		return interceptor.NewClient(rig.api.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
				if _, ok := object.(*kubeneuronv1alpha1.KubeNeuron); ok && err != nil {
					return err
				}
				return c.Get(ctx, key, object, opts...)
			},
		})
	}

	rig.operator.APIReader = live(broken)
	if err := rig.operator.continueCheckpointCleanup(t.Context(), rig.installation(), start.Time); !errors.Is(err, broken) {
		t.Fatalf("error = %v, want %v", err, broken)
	}
	rig.assertBound(true)
	rig.assertCondition(checkpointCleanupInProgress)

	rig.operator.APIReader = live(nil)
	rig.switchTo(true)
	for _, now := range []time.Time{start.Time, start.Add(checkpointCleanupLimit)} {
		if err := rig.operator.continueCheckpointCleanup(t.Context(), stale.DeepCopy(), now); err != nil {
			t.Fatal(err)
		}
		rig.assertBound(true)
		rig.assertCondition(checkpointCleanupInProgress)
	}

	// Nor does one that is over for another reason, at the limit either.
	rig.switchTo(false)
	for name, change := range map[string]func(*kubeneuronv1alpha1.KubeNeuron) error{
		"the installation is gone": func(*kubeneuronv1alpha1.KubeNeuron) error {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "kubeneurons"}, "fleet")
		},
		"the installation was made anew": func(stored *kubeneuronv1alpha1.KubeNeuron) error {
			stored.UID = "another-installation"
			return nil
		},
		"a later clean-up runs": func(stored *kubeneuronv1alpha1.KubeNeuron) error {
			stored.Status.Conditions[slices.IndexFunc(stored.Status.Conditions, func(condition metav1.Condition) bool {
				return condition.Type == checkpointCleanupCondition
			})].ObservedGeneration++
			return nil
		},
	} {
		rig.operator.APIReader = interceptor.NewClient(rig.api.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
				err := c.Get(ctx, key, object, opts...)
				if stored, ok := object.(*kubeneuronv1alpha1.KubeNeuron); ok && err == nil {
					return change(stored)
				}
				return err
			},
		})
		for _, now := range []time.Time{start.Time, start.Add(checkpointCleanupLimit)} {
			if err := rig.operator.continueCheckpointCleanup(t.Context(), rig.installation(), now); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			rig.assertBound(true)
			rig.assertCondition(checkpointCleanupInProgress)
		}
	}

	rig.operator.APIReader = live(broken)
	if err := rig.operator.continueCheckpointCleanup(t.Context(), rig.installation(), start.Add(checkpointCleanupLimit)); !errors.Is(err, broken) {
		t.Fatalf("error = %v, want %v", err, broken)
	}
	rig.assertBound(false)
}

// A clean-up whose end cannot be recorded goes on under the same word, so the
// report that ended it still counts.
func TestCheckpointCleanupEndIsRecordedLater(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	rig.reconcile()
	word := rig.asked()
	rig.report(word)
	rig.statusWrites = errors.New("the API server refuses it")
	rig.reconcileFails(rig.statusWrites)
	rig.assertBound(false)
	rig.assertCondition(checkpointCleanupInProgress)
	if again := rig.asked(); again != word {
		t.Fatalf("asked for %q, was %q", again, word)
	}
	rig.statusWrites = nil
	rig.reconcile()
	rig.assertBound(false)
	rig.assertCondition("")
}

// The right is of the cluster. An installation in a namespace that the
// operator may not work in any more loses it at the limit too.
func TestCheckpointRightGoesAtTheLimitInANamespaceThatIsNotPermitted(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	rig.reconcile()
	rig.operator.InstallationNamespaces = []string{"elsewhere"}
	if again := rig.reconcile(); again != checkpointCleanupCheck {
		t.Fatalf("looks again after %v, want %v", again, checkpointCleanupCheck)
	}
	rig.assertBound(true)
	rig.startedAgo(checkpointCleanupLimit)
	// The right goes, and what could not be recorded is tried again.
	rig.statusWrites = errors.New("the API server refuses it")
	if again := rig.reconcile(); again != checkpointCleanupCheck {
		t.Fatalf("looks again after %v, want %v", again, checkpointCleanupCheck)
	}
	rig.assertBound(false)
	rig.assertCondition(checkpointCleanupInProgress)
	rig.statusWrites = nil
	if again := rig.reconcile(); again != 0 {
		t.Fatalf("looks again after %v, want no look", again)
	}
	rig.assertBound(false)
	rig.assertCondition(checkpointCleanupNotReported)
}

// The limit is looked at in every pass, so failed passes must not grow far
// apart.
func TestFailedPassesAreRetriedWithinTheirLimit(t *testing.T) {
	retries := (&KubeNeuronReconciler{}).retries()
	var longest time.Duration
	for range 50 {
		longest = max(longest, retries.When(fleetRequest))
	}
	if longest != reconcileRetry || longest > checkpointCleanupCheck {
		t.Fatalf("a failed pass is retried after up to %v, want %v", longest, reconcileRetry)
	}
}

// The condition never says the right is gone while it is not.
func TestFailedRemovalOfTheCheckpointRightIsReportedAndRetried(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	rig.reconcile()
	rig.startedAgo(checkpointCleanupLimit)
	rig.bindingUpdates = errors.New("the API server does not answer")
	if _, err := rig.operator.Reconcile(t.Context(), fleetRequest); !errors.Is(err, rig.bindingUpdates) {
		t.Fatalf("Reconcile() error = %v", err)
	}
	rig.assertBound(true)
	rig.assertCondition(checkpointCleanupInProgress)
	rig.bindingUpdates = nil
	rig.reconcile()
	rig.assertBound(false)
	rig.assertCondition(checkpointCleanupNotReported)
}

// Coordination that is switched on again needs the right and no clean-up,
// whether the clean-up still ran or had passed its limit. The next switch-off
// is a new one.
func TestCheckpointCoordinationSwitchedOnAgain(t *testing.T) {
	for name, age := range map[string]time.Duration{"during the clean-up": time.Minute, "after the limit": checkpointCleanupLimit} {
		t.Run(name, func(t *testing.T) {
			rig := newCleanupRig(t)
			rig.switchTo(false)
			rig.reconcile()
			rig.startedAgo(age)
			rig.reconcile()
			earlier := rig.asked()
			rig.switchTo(true)
			rig.reconcile()
			rig.assertBound(true)
			rig.assertCondition("")
			if asked := rig.asked(); asked != "" {
				t.Fatalf("the controller is still asked: %q", asked)
			}
			// The controller had already sent the report on the earlier one.
			rig.report(earlier)
			rig.switchTo(false)
			rig.reconcile()
			rig.reconcile()
			rig.assertBound(true)
			rig.assertCondition(checkpointCleanupInProgress)
			if asked := rig.asked(); asked == "" || asked == earlier {
				t.Fatalf("asked for %q after %q, want a new word", asked, earlier)
			}
		})
	}
}

// Coordination that is on again needs no limit, although the clean-up has
// passed it: the right is not taken away for a moment, and nothing is warned
// about.
func TestCheckpointRightStaysWhenSwitchedOnAtTheLimit(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	rig.reconcile()
	rig.startedAgo(checkpointCleanupLimit)
	rig.switchTo(true)
	rig.bindingUpdates = errors.New("the binding was changed")
	rig.reconcile()
	rig.assertBound(true)
	rig.assertCondition("")
	if events := rig.cleanupEvents(); len(events) != 0 {
		t.Fatalf("events = %q, want none", events)
	}
}

// What the condition means for a pass, by its reason and the switch.
func TestCheckpointCleanupStateFollowsTheConditionAndTheSwitch(t *testing.T) {
	start := time.Date(2026, time.September, 29, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, reason string
		on, running  bool
		external     bool // the operator also follows what an External store accepts
		token        string
	}{
		{name: "never switched off"},
		{name: "in progress", reason: checkpointCleanupInProgress, running: true, token: "7/2026-09-29T10:00:00Z"},
		{name: "in progress with an External store", reason: checkpointCleanupInProgress, running: true, external: true, token: "7/2026-09-29T10:00:00Z"},
		{name: "past the limit", reason: checkpointCleanupNotReported, token: "7/2026-09-29T10:00:00Z"},
		{name: "on again", reason: checkpointCleanupInProgress, on: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installation := testKubeNeuron()
			if tc.external {
				installation = externalStoreBehindCollector()
			}
			installation.Spec.Safety.CheckpointCoordination = &kubeneuronv1alpha1.CheckpointCoordinationSpec{Enabled: tc.on}
			if got := deliveryWatched(installation); got != tc.external {
				t.Fatalf("deliveryWatched = %v, want %v", got, tc.external)
			}
			settled := settledRequeue(installation)
			if settled <= checkpointCleanupCheck {
				t.Fatalf("a settled installation is looked at after %v", settled)
			}
			if tc.reason != "" {
				installation.Status.Conditions = append(installation.Status.Conditions, metav1.Condition{
					Type: checkpointCleanupCondition, Status: metav1.ConditionTrue, Reason: tc.reason, LastTransitionTime: metav1.NewTime(start), ObservedGeneration: 7,
				})
			}
			want := settled
			if tc.running {
				want = checkpointCleanupCheck
			}
			if got := settledRequeue(installation); got != want {
				t.Errorf("looks again after %v, want %v", got, want)
			}
			if got := checkpointCleanupRunning(installation); got != tc.running {
				t.Errorf("running = %v, want %v", got, tc.running)
			}
			if got := checkpointCleanupToken(installation); got != tc.token {
				t.Errorf("token = %q, want %q", got, tc.token)
			}
		})
	}
}

// Only the checkpoint role waits for the clean-up. The role of a feature that
// is switched off with it goes at once.
func TestCheckpointCleanupKeepsNoOtherRole(t *testing.T) {
	rig := newCleanupRig(t)
	draSubjects := func() int {
		var binding rbacv1.ClusterRoleBinding
		if err := rig.api.Get(t.Context(), client.ObjectKey{Name: "fleet-controller-dra"}, &binding); err != nil {
			t.Fatal(err)
		}
		return len(binding.Subjects)
	}
	rig.edit(func(installation *kubeneuronv1alpha1.KubeNeuron) {
		installation.Spec.Safety.AcceleratorHealth = &kubeneuronv1alpha1.AcceleratorHealthSpec{DRA: &kubeneuronv1alpha1.AcceleratorHealthDRASpec{Enabled: true}}
	})
	rig.reconcile()
	if draSubjects() != 1 {
		t.Fatal("the dra role is not bound")
	}
	rig.edit(func(installation *kubeneuronv1alpha1.KubeNeuron) {
		installation.Spec.Safety.AcceleratorHealth = nil
		installation.Spec.Safety.CheckpointCoordination.Enabled = false
	})
	rig.reconcile()
	rig.assertBound(true)
	if draSubjects() != 0 {
		t.Fatal("the dra role is still bound")
	}
}

// A binding of that name that belongs to somebody else is no right of this
// installation.
func TestAForeignBindingStartsNoCleanup(t *testing.T) {
	rig := newCleanupRig(t)
	var binding rbacv1.ClusterRoleBinding
	if err := rig.api.Get(t.Context(), client.ObjectKey{Name: "fleet-controller-checkpoint"}, &binding); err != nil {
		t.Fatal(err)
	}
	binding.OwnerReferences[0].UID = "another-installation"
	if err := rig.api.Update(t.Context(), &binding); err != nil {
		t.Fatal(err)
	}
	rig.switchTo(false)
	if err := rig.operator.startCheckpointCleanup(t.Context(), rig.installation(), time.Now()); err != nil {
		t.Fatal(err)
	}
	rig.assertCondition("")
}

// An installation that never had the right starts nothing, and is not read
// past the cache to find that out.
func TestNoCleanupWithoutTheCheckpointRight(t *testing.T) {
	rig := newUnusedCheckpointRig(t)
	rig.operator.APIReader = interceptor.NewClient(rig.api.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if key.Name == "fleet-controller-checkpoint" {
				t.Error("the API server was asked for the binding")
			}
			return c.Get(ctx, key, object, opts...)
		},
	})
	for range 2 {
		rig.reconcile()
		rig.assertCondition("")
		if asked := rig.asked(); asked != "" {
			t.Fatalf("the controller was asked: %q", asked)
		}
	}
}

// The cache can show the binding as it was before the clean-up took its
// subject. That does not start another one.
func TestAStaleBindingStartsNoCleanup(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	installation := rig.installation()
	rig.operator.APIReader = interceptor.NewClient(rig.api.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, object, opts...); err != nil {
				return err
			}
			if binding, ok := object.(*rbacv1.ClusterRoleBinding); ok {
				binding.Subjects = nil
			}
			return nil
		},
	})
	if err := rig.operator.startCheckpointCleanup(t.Context(), installation, time.Now()); err != nil {
		t.Fatal(err)
	}
	rig.assertCondition("")
}

// A clean-up that runs is not started again: its limit does not move, in the
// condition's time and in its text.
func TestARunningCleanupIsNotStartedAgain(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	rig.reconcile()
	started := *rig.assertCondition(checkpointCleanupInProgress)
	if err := rig.operator.startCheckpointCleanup(t.Context(), rig.installation(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if again := *rig.assertCondition(checkpointCleanupInProgress); again != started {
		t.Fatalf("condition = %+v, was %+v", again, started)
	}
}

// Only the report in this installation's own summary counts. Without one the
// clean-up waits, and ends at the limit.
func TestCheckpointCleanupTakesNoOtherReport(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, rig *cleanupRig, summary *corev1.ConfigMap){
		"no summary": func(t *testing.T, rig *cleanupRig, summary *corev1.ConfigMap) {
			if err := rig.api.Delete(t.Context(), summary); err != nil {
				t.Fatal(err)
			}
		},
		"another installation's summary": func(t *testing.T, rig *cleanupRig, summary *corev1.ConfigMap) {
			summary.OwnerReferences[0].UID = "another-installation"
			if err := rig.api.Update(t.Context(), summary); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newCleanupRig(t)
			rig.switchTo(false)
			rig.reconcile()
			rig.report(rig.asked())
			change(t, rig, rig.summary())
			start := rig.assertCondition(checkpointCleanupInProgress).LastTransitionTime
			if err := rig.operator.continueCheckpointCleanup(t.Context(), rig.installation(), start.Time); err != nil {
				t.Fatal(err)
			}
			rig.assertBound(true)
			rig.assertCondition(checkpointCleanupInProgress)
			if err := rig.operator.continueCheckpointCleanup(t.Context(), rig.installation(), start.Add(checkpointCleanupLimit)); err != nil {
				t.Fatal(err)
			}
			rig.assertBound(false)
			rig.assertCondition(checkpointCleanupNotReported)
		})
	}
}

// The status write of the clean-up does not bring back what the operator
// refused in memory: the API server's answer holds the spec as it is stored.
func TestCheckpointCleanupKeepsTheRefusalOfNodeLevelActions(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	installation := rig.installation()
	if !installation.Spec.Safety.NodeLevelActions {
		t.Fatal("the installation does not opt in")
	}
	installation.Spec.Safety.NodeLevelActions = false
	if err := rig.operator.startCheckpointCleanup(t.Context(), installation, time.Now()); err != nil {
		t.Fatal(err)
	}
	rig.assertCondition(checkpointCleanupInProgress)
	if installation.Spec.Safety.NodeLevelActions {
		t.Fatal("starting the clean-up allowed node-level actions again")
	}
	if err := rig.operator.continueCheckpointCleanup(t.Context(), installation, time.Now().Add(checkpointCleanupLimit)); err != nil {
		t.Fatal(err)
	}
	rig.assertCondition(checkpointCleanupNotReported)
	installation.Spec.Safety.CheckpointCoordination.Enabled = true
	if err := rig.operator.startCheckpointCleanup(t.Context(), installation, time.Now()); err != nil {
		t.Fatal(err)
	}
	rig.assertCondition("")
	if installation.Spec.Safety.NodeLevelActions {
		t.Fatal("ending the clean-up allowed node-level actions again")
	}
}

// A clean-up is no reason to start the controller again: it would lose the
// time it has.
func TestCheckpointCleanupDoesNotRestartTheController(t *testing.T) {
	rig := newCleanupRig(t)
	rig.switchTo(false)
	template := func() string {
		var deployment appsv1.Deployment
		if err := rig.api.Get(t.Context(), client.ObjectKey{Namespace: "kube-neuron-system", Name: "fleet-controller"}, &deployment); err != nil {
			t.Fatal(err)
		}
		return deployment.Spec.Template.String()
	}
	rig.reconcile()
	during := template()
	rig.report(rig.asked())
	rig.reconcile()
	rig.assertCondition("")
	if after := template(); after != during {
		t.Fatalf("the end of the clean-up changed the controller's Pod template:\n%s\n%s", during, after)
	}
}

// The printed command lists the Pods that carry a request or a notice, and only
// those.
func TestCheckpointCleanupMessageListsThePods(t *testing.T) {
	message := checkpointCleanupNotReportedMessage(time.Now())
	if !strings.Contains(message, "-o jsonpath='"+checkpointStampTemplate+"'") {
		t.Fatalf("message = %q", message)
	}
	// Two times on a line do not mean a withdrawn notice, so the message says how
	// to compare them.
	if rule := "the notice is withdrawn when the withdrawal is not before the time of the notice. "; !strings.Contains(message, rule) {
		t.Errorf("message does not say %q: %q", rule, message)
	}
	// The uninstall prints the same command, so both say the same before it.
	installer, err := os.ReadFile("../../deploy/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	check := regexp.MustCompile(`(?m)^checkpoint_before_removal="([^"]+)"$`).FindSubmatch(installer)
	if check == nil {
		t.Fatal("the installer has no checkpoint_before_removal")
	}
	if !strings.Contains(message, checkpoint.AdvisoryAnnotations[len(checkpoint.AdvisoryAnnotations)-1]+"-. "+string(check[1])+" ") {
		t.Errorf("message does not say %q after the command: %q", check[1], message)
	}
	pod := func(name string, annotations map[string]any) any {
		metadata := map[string]any{"namespace": "ml", "name": name}
		if annotations != nil {
			metadata["annotations"] = annotations
		}
		return map[string]any{"metadata": metadata}
	}
	list := map[string]any{"items": []any{
		pod("plain", nil),
		pod("other", map[string]any{"example.com/owner": "a"}),
		pod("train", map[string]any{checkpoint.AnnotationIncident: "inc-1", "example.com/owner": "a"}),
		pod("eval", map[string]any{checkpoint.AnnotationIncident: "inc-2", checkpoint.AnnotationAdvisoryIncident: "inc-3"}),
		pod("told", map[string]any{checkpoint.AnnotationAdvisoryIncident: "inc-4", checkpoint.AnnotationAdvisoryAt: "2026-09-29T09:00:00Z", checkpoint.AnnotationAdvisoryWithdrawnAt: "2026-09-29T10:00:00Z"}),
		pod("again", map[string]any{checkpoint.AnnotationAdvisoryIncident: "inc-5", checkpoint.AnnotationAdvisoryAt: "2026-09-29T11:00:00Z", checkpoint.AnnotationAdvisoryWithdrawnAt: "2026-09-29T10:00:00Z"}),
		pod("stands", map[string]any{checkpoint.AnnotationAdvisoryIncident: "inc-6", checkpoint.AnnotationAdvisoryAt: "2026-09-29T11:00:00Z"}),
	}}
	// kubectl allows missing keys by default.
	parser := jsonpath.New("pods").AllowMissingKeys(true)
	if err := parser.Parse(checkpointStampTemplate); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := parser.Execute(&out, list); err != nil {
		t.Fatal(err)
	}
	if want := "ml train request inc-1\nml eval request inc-2\nml eval notice inc-3  \nml told notice inc-4 2026-09-29T09:00:00Z 2026-09-29T10:00:00Z\n" +
		"ml again notice inc-5 2026-09-29T11:00:00Z 2026-09-29T10:00:00Z\nml stands notice inc-6 2026-09-29T11:00:00Z \n"; out.String() != want {
		t.Fatalf("listed %q, want %q", out.String(), want)
	}
}

// The commands have no room in an Event, so it names the condition that has
// them, and an Event holds that whole text.
func TestCheckpointCleanupEventPointsToTheCondition(t *testing.T) {
	message := checkpointCleanupNotReportedEvent(time.Now())
	if eventNote(message, false) != message {
		t.Fatalf("the message has %d bytes, an Event takes %d", len(message), maxEventNote)
	}
	if !strings.Contains(message, checkpointCleanupCondition) || strings.Contains(message, "kubectl") {
		t.Fatalf("message = %q", message)
	}
}

// The uninstall removes the requests and notices that no controller is left to
// follow up. It is a shell script with its own copy of the keys, so the copy is compared.
func TestUninstallKnowsTheCheckpointKeys(t *testing.T) {
	script, err := os.ReadFile("../../deploy/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, list, found := strings.Cut(string(script), "\ncheckpoint_keys=(")
	list, _, closed := strings.Cut(list, ")")
	if !found || !closed {
		t.Fatal("deploy/install.sh has no checkpoint_keys list")
	}
	want := slices.Concat(checkpoint.RequestAnnotations, checkpoint.AdvisoryAnnotations)
	if got := strings.Fields(list); !slices.Equal(got, want) {
		t.Errorf("deploy/install.sh removes %q, the controller writes %q", got, want)
	}
}
