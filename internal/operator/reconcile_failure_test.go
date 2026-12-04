// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// failureMarker stands for text a dependency wrote: an API server message,
// a webhook denial, a parser error. It must reach the returned error, which
// controller-runtime logs, and never an Event or a condition.
const failureMarker = "dependency-marker-7f3a"

func TestReconcileFailureTextKeepsOnlyOwnedWords(t *testing.T) {
	cause := errors.New(failureMarker)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"step over a dependency error", stepFailed("list GPUPlaybook resources", cause),
			"list GPUPlaybook resources failed; the operator log has the cause"},
		{"wrapped step", fmt.Errorf("outer %w", stepFailed("render controller Deployment", cause)),
			"render controller Deployment failed; the operator log has the cause"},
		{"step over an owned failure", stepFailed("reconcile agent DaemonSet a", ownedf("DaemonSet %q is not controlled", "a")),
			`reconcile agent DaemonSet a: DaemonSet "a" is not controlled`},
		{"owned failure alone", ownedf("namespace %q does not exist", "x"), `namespace "x" does not exist`},
		{"bare dependency error", cause, "reconciliation failed; the operator log has the cause"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reconcileFailureText(tc.err); got != tc.want {
				t.Fatalf("reconcileFailureText() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReconcileFailureKeepsDependencyTextOutOfEventsAndConditions(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&kubeneuronv1alpha1.KubeNeuron{}).
		WithObjects(installation).
		Build()
	events := record.NewFakeRecorder(16)
	reconciler := &KubeNeuronReconciler{
		Client:   &listFailingClient{Client: baseClient, err: errors.New(failureMarker)},
		Scheme:   scheme,
		Recorder: events,
	}

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}})
	if err == nil || !strings.Contains(err.Error(), failureMarker) {
		t.Fatalf("Reconcile() error = %v, want the cause for the operator log", err)
	}
	var actual kubeneuronv1alpha1.KubeNeuron
	if err := baseClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &actual); err != nil {
		t.Fatal(err)
	}
	for _, condition := range actual.Status.Conditions {
		if strings.Contains(condition.Message, failureMarker) {
			t.Fatalf("condition %s message = %q, carries the dependency text", condition.Type, condition.Message)
		}
	}
	if ready := meta.FindStatusCondition(actual.Status.Conditions, "Ready"); ready == nil ||
		!strings.Contains(ready.Message, "failed; the operator log has the cause") {
		t.Fatalf("Ready = %#v, want the failed step and a pointer to the log", ready)
	}
	close(events.Events)
	seen := false
	for event := range events.Events {
		if strings.Contains(event, failureMarker) {
			t.Fatalf("Event %q carries the dependency text", event)
		}
		seen = seen || strings.Contains(event, "ReconcileFailed")
	}
	if !seen {
		t.Fatal("no ReconcileFailed Event")
	}
}

func TestEventNoteStaysWithinTheEventsAPILimit(t *testing.T) {
	short := "TLS material issued or renewed"
	if got := eventNote(short); got != short {
		t.Fatalf("eventNote(%q) = %q, want it unchanged", short, got)
	}
	exact := strings.Repeat("a", maxEventNote)
	if got := eventNote(exact); got != exact {
		t.Fatalf("a note of exactly %d bytes was changed to %d bytes", maxEventNote, len(got))
	}
	for _, long := range []string{strings.Repeat("a", 3000), strings.Repeat("é", 1000), strings.Repeat("a", 1021) + "日本"} {
		got := eventNote(long)
		if len(got) > maxEventNote {
			t.Errorf("eventNote of %d bytes is %d bytes, want at most %d", len(long), len(got), maxEventNote)
		}
		if !utf8.ValidString(got) || !strings.HasSuffix(got, "…") || !strings.HasPrefix(long, strings.TrimSuffix(got, "…")) {
			t.Errorf("eventNote(%d bytes) = %q, want a valid prefix of the message and an ellipsis", len(long), got)
		}
	}
}

func TestConfigurationInvalidEventLeavesTheCompileErrorToTheConditionAndTheLog(t *testing.T) {
	var logged strings.Builder
	ctx := ctrl.LoggerInto(context.Background(), funcr.New(func(prefix, args string) {
		logged.WriteString(args + "\n")
	}, funcr.Options{}))
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	playbook, policy := reconcileConfiguration(installation)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	start := metav1.Now()
	end := metav1.NewTime(start.Add(time.Hour))
	// The compile error names the window, so the marker stands for a value
	// from the installation's configuration that the error quotes.
	window := &kubeneuronv1alpha1.GPUMaintenanceWindow{
		ObjectMeta: metav1.ObjectMeta{Name: failureMarker},
		Spec: kubeneuronv1alpha1.GPUMaintenanceWindowSpec{
			KubeNeuronRef: installation.Name,
			StartsAt:      &start, EndsAt: &end, PauseAutomation: true,
			NodeSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "maintenance", Operator: metav1.LabelSelectorOpExists},
			}},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
			&kubeneuronv1alpha1.GPUMaintenanceWindow{},
		).
		WithObjects(installation, namespace, playbook, policy, window).
		Build()
	events := record.NewFakeRecorder(16)
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme, Recorder: events}

	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	var actual kubeneuronv1alpha1.KubeNeuron
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: installation.Name}, &actual); err != nil {
		t.Fatal(err)
	}
	if valid := meta.FindStatusCondition(actual.Status.Conditions, "ConfigurationValid"); valid == nil ||
		valid.Status != metav1.ConditionFalse || !strings.Contains(valid.Message, failureMarker) {
		t.Fatalf("ConfigurationValid = %#v, want False with the compile error", valid)
	}
	if !strings.Contains(logged.String(), failureMarker) {
		t.Fatalf("operator log = %q, want the compile error", logged.String())
	}
	close(events.Events)
	seen := false
	for event := range events.Events {
		if strings.Contains(event, failureMarker) {
			t.Fatalf("Event %q carries the compile error", event)
		}
		if strings.Contains(event, "ConfigurationInvalid") {
			seen = true
			if want := configurationInvalidNote(installation.Name); !strings.HasSuffix(event, " "+want) {
				t.Fatalf("ConfigurationInvalid Event = %q, want %q", event, want)
			}
		}
	}
	if !seen {
		t.Fatal("no ConfigurationInvalid Event")
	}
}
