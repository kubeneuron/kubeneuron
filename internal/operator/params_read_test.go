// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// No GPUPlaybook the project ships carries a param that its action does not
// read: the packs in config/policies and config/cloud-policies, their copies
// in deploy/install.sh, the sample and the approval example.
func TestShippedPlaybooksReadEveryParam(t *testing.T) {
	var books []kubeneuronv1alpha1.GPUPlaybook
	for _, dir := range []string{policyPackDir, "../../config/cloud-policies"} {
		pack, _ := loadPack(t, dir)
		books = append(books, pack...)
	}
	books = append(books, installScriptPlaybooks(t)...)
	for _, file := range []string{
		"../../config/samples/kubeneuron_v1alpha1_gpuplaybook.yaml",
		"../../examples/approval/try-approval.yaml",
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		found := decodeGPUPlaybooks(t, file, string(raw))
		if len(found) == 0 {
			t.Fatalf("%s: no GPUPlaybook", file)
		}
		books = append(books, found...)
	}
	for i := range books {
		if condition := paramsReadCondition(&books[i]); condition.Status != metav1.ConditionTrue {
			t.Errorf("GPUPlaybook %s: %s", books[i].Name, condition.Message)
		}
	}
}

// installScriptPlaybooks decodes the GPUPlaybooks of the packs that
// deploy/install.sh writes from its heredocs, for the default installation
// name.
func installScriptPlaybooks(t *testing.T) []kubeneuronv1alpha1.GPUPlaybook {
	t.Helper()
	script, err := os.ReadFile(installScript)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(script), "$NAME", packInstallation)
	var books []kubeneuronv1alpha1.GPUPlaybook
	for _, heredoc := range regexp.MustCompile(`(?ms)^\s*cat\b[^\n]*<<EOF\n(.*?)^EOF$`).FindAllStringSubmatch(text, -1) {
		books = append(books, decodeGPUPlaybooks(t, installScript, heredoc[1])...)
	}
	if want := len(regexp.MustCompile(`(?m)^kind: GPUPlaybook$`).FindAllString(text, -1)); len(books) != want || want == 0 {
		t.Fatalf("decoded %d GPUPlaybooks from %s, which writes %d", len(books), installScript, want)
	}
	return books
}

func decodeGPUPlaybooks(t *testing.T, file, text string) []kubeneuronv1alpha1.GPUPlaybook {
	t.Helper()
	var books []kubeneuronv1alpha1.GPUPlaybook
	for _, doc := range splitYAMLDocuments(text) {
		if !regexp.MustCompile(`(?m)^kind: GPUPlaybook$`).MatchString(doc) {
			continue
		}
		var book kubeneuronv1alpha1.GPUPlaybook
		if err := yaml.UnmarshalStrict([]byte(doc), &book); err != nil {
			t.Fatalf("%s: GPUPlaybook: %v", file, err)
		}
		books = append(books, book)
	}
	return books
}

// A playbook with params that its action does not read still compiles, gets
// ParamsRead False with one warning per param, and keeps it: a second pass
// over the same playbook writes nothing.
func TestParamsReadConditionWarnsAndHolds(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	book, policy := reconcileConfiguration(installation)
	book.Generation = 2
	book.Spec.Steps[0].Params = map[string]string{"note": "seen", "quiet_window": "10m", "diag_level": "1"}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
			&appsv1.Deployment{},
			&appsv1.DaemonSet{},
		).
		WithObjects(installation, namespace, book, policy).
		Build()
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}}

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	var first kubeneuronv1alpha1.GPUPlaybook
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: book.Name}, &first); err != nil {
		t.Fatal(err)
	}
	if ready := meta.FindStatusCondition(first.Status.Conditions, "Ready"); ready == nil || ready.Status != metav1.ConditionTrue {
		t.Fatalf("Ready = %#v, want an unread param not to fail compilation", ready)
	}
	read := meta.FindStatusCondition(first.Status.Conditions, "ParamsRead")
	want := "step observe: action Observe does not read params.diag_level, so it has no effect. " +
		"Remove it, or see the params each action reads in docs/playbook-authoring.md\n" +
		"step observe: action Observe does not read params.quiet_window, so it has no effect. " +
		"Remove it, or see the params each action reads in docs/playbook-authoring.md"
	if read == nil || read.Status != metav1.ConditionFalse || read.Reason != "UnreadParams" ||
		read.Message != want || read.ObservedGeneration != book.Generation {
		t.Fatalf("ParamsRead = %#v, want False/UnreadParams with message %q", read, want)
	}

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	var second kubeneuronv1alpha1.GPUPlaybook
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: book.Name}, &second); err != nil {
		t.Fatal(err)
	}
	if second.ResourceVersion != first.ResourceVersion {
		t.Errorf("the second pass wrote the playbook again: status %#v, then %#v", first.Status, second.Status)
	}
}
