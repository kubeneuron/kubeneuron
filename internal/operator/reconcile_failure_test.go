// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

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
	if got := eventNote(short, false); got != short {
		t.Fatalf("eventNote(%q) = %q, want it unchanged", short, got)
	}
	exact := strings.Repeat("a", maxEventNote-3) + "日"
	if got := eventNote(exact, false); got != exact {
		t.Fatalf("a note of exactly %d bytes was changed to %d bytes", maxEventNote, len(got))
	}
	for _, long := range []string{strings.Repeat("a", 3000), strings.Repeat("é", 1000), strings.Repeat("a", 1022) + "日"} {
		got := eventNote(long, false)
		if len(got) > maxEventNote {
			t.Errorf("eventNote of %d bytes is %d bytes, want at most %d", len(long), len(got), maxEventNote)
		}
		if !utf8.ValidString(got) || got != eventLogPointer {
			t.Errorf("eventNote(%d bytes) = %q, want only the pointer", len(long), got)
		}
	}
}

// A list of permitted namespaces can put the end of an Event note
// inside the service account name in the RoleBinding command. It can
// even take the message past the limit on a condition in the CRD.
func TestLongNamespaceEventOmitsTheCommand(t *testing.T) {
	refused := errors.New("status patch refused")
	for _, tc := range []struct {
		name               string
		count              int
		failPatch, failLog bool
		want               string
	}{
		{"written", 32, false, false, eventReadyPointer},
		{"patch failed", 32, true, false, eventLogPointer},
		{"log failed", 32, false, true, eventReadyPointer},
		{"both failed", 32, true, true, ""},
		{"longest names", 495, false, false, eventReadyPointer},
		{"condition too long", 496, false, false, eventLogPointer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			installation := testKubeNeuron()
			installation.Spec.Namespace = "compute"
			events := record.NewFakeRecorder(2)
			var log strings.Builder
			r := &KubeNeuronReconciler{Recorder: events, eventLog: &log}
			if tc.failLog {
				reader, writer := io.Pipe()
				_ = reader.Close()
				r.eventLog = writer
			}
			for i := range tc.count {
				name := fmt.Sprintf("training-%03d", i)
				if tc.count > 32 {
					name += strings.Repeat("a", 63-len(name))
				}
				r.InstallationNamespaces = append(r.InstallationNamespaces, name)
			}
			message := r.namespaceNotPermittedMessage(installation.Spec.Namespace)
			if len(message) <= maxEventNote || !strings.Contains(message, "kubectl") || (len(message) > 32768) != (tc.count == 496) {
				t.Fatalf("unexpected message of %d bytes", len(message))
			}
			r.Client = fake.NewClientBuilder().WithScheme(newOperatorScheme(t)).
				WithStatusSubresource(installation).WithObjects(installation).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if len(events.Events) != 0 {
							t.Fatal("Event before the status write")
						}
						if tc.failPatch || len(message) > 32768 {
							return refused
						}
						return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
					},
				}).Build()
			key := client.ObjectKeyFromObject(installation)
			if err := r.Get(ctx, key, installation); err != nil {
				t.Fatal(err)
			}
			err := r.updateNamespaceNotPermitted(ctx, installation, message)
			if tc.failPatch || len(message) > 32768 {
				if !errors.Is(err, refused) {
					t.Fatalf("patch error lost: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				var stored kubeneuronv1alpha1.KubeNeuron
				if err := r.Get(ctx, key, &stored); err != nil {
					t.Fatal(err)
				}
				if ready := meta.FindStatusCondition(stored.Status.Conditions, "Ready"); ready == nil || ready.Message != message {
					t.Fatal("Ready lost the message")
				}
			}
			if err == nil {
				// No change to Ready means neither a second Event nor another line.
				if err := r.updateNamespaceNotPermitted(ctx, installation, message); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.failLog {
				var line map[string]string
				if err := json.Unmarshal([]byte(log.String()), &line); err != nil || line["msg"] != message || line["installation"] != installation.Name || line["reason"] != namespaceNotPermitted {
					t.Fatalf("operator log lost the message: %v", err)
				}
			}
			if tc.want == "" {
				if len(events.Events) != 0 {
					t.Fatal("Event points to a message that was never written")
				}
				return
			}
			if len(events.Events) != 1 || <-events.Events != "Warning NamespaceNotPermitted "+tc.want || strings.Contains(tc.want, "kubectl") {
				t.Fatalf("expected one Event with %q", tc.want)
			}
		})
	}
}

// A second failure with the same message needs no status write. The
// shortened Event must still have a destination, as must a TLS failure
// on a pass that cannot set Ready.
func TestLongReconcileFailureEvent(t *testing.T) {
	// The shortened Event needs its own line even when ordinary logging is off.
	ctx := ctrl.LoggerInto(t.Context(), logr.Discard())
	installation := testKubeNeuron()
	events := record.NewFakeRecorder(4)
	var log strings.Builder
	r := &KubeNeuronReconciler{
		Client: fake.NewClientBuilder().WithScheme(newOperatorScheme(t)).
			WithStatusSubresource(installation).WithObjects(installation).Build(),
		Recorder: events, eventLog: &log,
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(installation), installation); err != nil {
		t.Fatal(err)
	}
	failure := stepFailed("could not update "+strings.Repeat("a", 1024), errors.New(failureMarker))
	for i, want := range []string{eventReadyPointer, eventLogPointer, eventLogPointer} {
		log.Reset()
		if i == 2 {
			r.reportTLSFailure(ctx, installation, failure)
		} else if err := r.updateReconcileFailure(ctx, installation, nil, failure); !errors.Is(err, failure) {
			t.Fatalf("original error lost: %v", err)
		}
		if len(events.Events) != 1 || <-events.Events != "Warning ReconcileFailed "+want || !strings.Contains(log.String(), reconcileFailureText(failure)) || strings.Contains(log.String(), failureMarker) {
			t.Fatalf("pass %d: expected the full failure in the log and an Event pointing to it or a newly written condition", i)
		}
	}
}

func TestLongEventLog(t *testing.T) {
	installation := testKubeNeuron()
	var log strings.Builder
	r := &KubeNeuronReconciler{eventLog: &log}
	message := strings.Repeat("a", maxEventNote) + "\nlast line"
	r.event(installation, corev1.EventTypeNormal, "Test", message)
	events := record.NewFakeRecorder(2)
	r.Recorder = events
	r.event(installation, corev1.EventTypeWarning, "Test", message[:maxEventNote])
	if log.Len() != 0 {
		t.Fatal("logged a message without a recorder or one that fit")
	}
	if len(events.Events) != 1 || <-events.Events != "Warning Test "+message[:maxEventNote] {
		t.Fatal("a message that fit was changed")
	}

	// Use the production encoder as the reference for an ordinary line.
	var reference strings.Builder
	zap.New(zap.WriteTo(&reference)).Info(message, "installation", installation.Name, "reason", "Test")
	var want map[string]string
	if err := json.Unmarshal([]byte(reference.String()), &want); err != nil {
		t.Fatal(err)
	}
	for _, eventType := range []string{corev1.EventTypeNormal, corev1.EventTypeWarning} {
		log.Reset()
		r.event(installation, eventType, "Test", message)
		if len(events.Events) != 1 || <-events.Events != eventType+" Test "+eventLogPointer {
			t.Fatal("missing shortened Event")
		}
		var got map[string]string
		if err := json.Unmarshal([]byte(log.String()), &got); err != nil || strings.Count(log.String(), "\n") != 1 {
			t.Fatalf("expected one JSON line: %v", err)
		}
		if eventType == corev1.EventTypeWarning {
			want["level"] = "warn"
		}
		for _, ts := range []string{got["ts"], want["ts"]} {
			if _, err := time.Parse(time.RFC3339, ts); err != nil {
				t.Fatal(err)
			}
		}
		want["ts"] = got["ts"]
		if !maps.Equal(got, want) {
			t.Fatalf("operator log = %v, want %v", got, want)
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

func TestCompileFailureTextKeepsDependencyErrorsInLog(t *testing.T) {
	dependency := errors.New(failureMarker)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"unknown source", dependency, "Configuration validation failed. Check the operator log for details."},
		{"unknown wrapper", fmt.Errorf("%s: %w", failureMarker, invalidConfigf("an unrelated message")), "Configuration validation failed. Check the operator log for details."},
		{"nested parser", configAt(configAt(dependency, "spec.automatic.nodeCooldown"), "policy %q", "recover"), `policy "recover": spec.automatic.nodeCooldown could not be validated. Check the operator log for details.`},
		{"windows", configAt(dependency, "maintenance windows"), "maintenance windows could not be validated. Check the operator log for details."},
		{"node configs", configAt(dependency, "node configurations"), "node configurations could not be validated. Check the operator log for details."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := compileFailureText(tc.err); got != tc.want || strings.Contains(got, failureMarker) {
				t.Fatalf("condition = %q, want %q", got, tc.want)
			}
			if !strings.Contains(tc.err.Error(), failureMarker) {
				t.Fatal("lost cause for operator log")
			}
		})
	}
}

func TestReconcileCompileParserDetailStaysInLog(t *testing.T) {
	var logged strings.Builder
	ctx := ctrl.LoggerInto(t.Context(), funcr.New(func(_, args string) {
		logged.WriteString(args + "\n")
	}, funcr.Options{}))
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.Spec.Safety.FlapWindow = failureMarker
	playbook, policy := reconcileConfiguration(installation)
	window := &kubeneuronv1alpha1.GPUMaintenanceWindow{
		ObjectMeta: metav1.ObjectMeta{Name: "during-upgrade"},
		Spec:       kubeneuronv1alpha1.GPUMaintenanceWindowSpec{KubeNeuronRef: installation.Name},
	}
	node := &kubeneuronv1alpha1.GPUNodeConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "worker"},
		Spec: kubeneuronv1alpha1.GPUNodeConfigSpec{KubeNeuronRef: installation.Name, NodeName: "worker",
			SSHSecretRef: &kubeneuronv1alpha1.SecretReference{Name: "ssh"}},
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(installation, playbook, policy, window, node).
		WithObjects(installation, namespace, playbook, policy, window, node).Build()
	events := record.NewFakeRecorder(16)
	r := &KubeNeuronReconciler{Client: c, Scheme: scheme, Recorder: events}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(installation)}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), failureMarker) {
		t.Fatalf("parser details missing from log: %q", logged.String())
	}
	for _, obj := range []client.Object{installation, window, node, playbook, policy} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		conditions []metav1.Condition
		kind, want string
	}{
		{installation.Status.Conditions, "ConfigurationValid", "spec.safety.flapWindow could not be validated. Check the operator log for details."},
		{window.Status.Conditions, "Ready", `maintenance window "during-upgrade": startsAt and endsAt are required`},
		{node.Status.Conditions, "Ready", `node config "worker": sshSecretRef/bmcSecretRef are not supported: no actuator consumes them yet`},
		{playbook.Status.Conditions, "Ready", installationCompileFailed},
		{policy.Status.Conditions, "Ready", installationCompileFailed},
	} {
		cond := meta.FindStatusCondition(tc.conditions, tc.kind)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Message != tc.want {
			t.Fatalf("%s = %+v, want False and %q", tc.kind, cond, tc.want)
		}
		for _, other := range tc.conditions {
			if strings.Contains(other.Message, failureMarker) {
				t.Fatalf("parser detail in %s", other.Type)
			}
		}
	}
	close(events.Events)
	for event := range events.Events {
		if strings.Contains(event, failureMarker) {
			t.Fatal("parser detail in Event")
		}
	}
}

func TestSnapshotPublishedAfterDigestWrite(t *testing.T) {
	ctx := t.Context()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	playbook, policy := reconcileConfiguration(installation)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	refused := errors.New("write refused")
	refuseConfig, refuseDigest := true, true
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(installation, playbook, policy).
		WithObjects(installation, namespace, playbook, policy).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok && refuseConfig && obj.GetName() == installation.Name+RuntimeConfigSuffix {
					return refused
				}
				return c.Create(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if root, ok := obj.(*kubeneuronv1alpha1.KubeNeuron); ok && refuseDigest && root.Status.ConfigDigest != "" {
					return refused
				}
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(installation)}
	for _, pass := range []struct {
		name                    string
		config, digest, publish bool
	}{
		{"runtime write refused", true, true, false},
		{"digest write refused", false, true, false},
		{"retry", false, false, true},
		{"unchanged", false, false, false},
	} {
		refuseConfig, refuseDigest = pass.config, pass.digest
		rec := record.NewFakeRecorder(32)
		// Retry with a fresh reconciler using only the persisted status.
		r := &KubeNeuronReconciler{Client: api, Scheme: scheme, Recorder: rec}
		_, err := r.Reconcile(ctx, req)
		if refuseDigest && !errors.Is(err, refused) || !refuseDigest && err != nil {
			t.Fatalf("%s: %v", pass.name, err)
		}
		var got kubeneuronv1alpha1.KubeNeuron
		if err := api.Get(ctx, req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		if (got.Status.ConfigDigest == "") != refuseDigest {
			t.Fatalf("%s: stored digest %q", pass.name, got.Status.ConfigDigest)
		}
		close(rec.Events)
		count := 0
		for event := range rec.Events {
			if strings.Contains(event, "SnapshotPublished") {
				count++
				if !pass.publish || !strings.Contains(event, got.Status.ConfigDigest) {
					t.Errorf("%s: unexpected Event %q", pass.name, event)
				}
			}
		}
		if count > 1 || (count == 1) != pass.publish {
			t.Errorf("%s: got %d publication Events", pass.name, count)
		}
	}
}
