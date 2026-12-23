// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/pki"
)

func unsignedLeafMessage(problem, secret string) string {
	return problem + ", so agents cannot connect with it. " +
		"The operator does not replace a Secret without the label kubeneuron.io/managed-pki=true. " +
		"For the operator to issue this one, delete the cert-manager Certificate that writes it, if any, " +
		"then run: kubectl -n kube-neuron-system delete secret " + secret + ". " +
		"To use your own CA, set spec.tls.issuer to External and name its Secrets in spec.tls."
}

// A leaf Secret that is not the operator's stays as it is, and nothing can
// connect with it when another CA signed it. The operator says so once per
// Secret, keeps saying it in TLSMaterialValid, and stops when the Secret is
// gone or the operator no longer issues.
func TestALeafAnotherCASignedIsReported(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	installation := operatorIssued(testKubeNeuron())
	installation.UID = "fleet-uid"
	namespace := installation.Spec.Namespace
	api, scheme := pkiAPI(t, installation, interceptor.Funcs{})
	recorder := record.NewFakeRecorder(100)
	r := &KubeNeuronReconciler{Client: api, Scheme: scheme, Recorder: recorder}

	reconcile := func(change func(*kubeneuronv1alpha1.KubeNeuron)) (*metav1.Condition, []string) {
		t.Helper()
		current := &kubeneuronv1alpha1.KubeNeuron{}
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, current); err != nil {
			t.Fatal(err)
		}
		if change != nil {
			change(current)
			current.Generation++
			if err := api.Update(ctx, current); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.ReconcilePKI(ctx, current, now); err != nil {
			t.Fatal(err)
		}
		stored := &kubeneuronv1alpha1.KubeNeuron{}
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, stored); err != nil {
			t.Fatal(err)
		}
		var warnings []string
		for len(recorder.Events) > 0 {
			if event := <-recorder.Events; strings.Contains(event, leafNotSignedReason) {
				warnings = append(warnings, event)
			}
		}
		return meta.FindStatusCondition(stored.Status.Conditions, "TLSMaterialValid"), warnings
	}
	issuer := func(issuer kubeneuronv1alpha1.TLSIssuer) func(*kubeneuronv1alpha1.KubeNeuron) {
		return func(current *kubeneuronv1alpha1.KubeNeuron) { current.Spec.TLS.Issuer = issuer }
	}
	other, err := pki.NewAuthority("another-ca", now)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := other.IssueServer("x", []string{"x.example.test"}, now)
	if err != nil {
		t.Fatal(err)
	}
	replace := func(name string, data map[string][]byte) *corev1.Secret {
		t.Helper()
		secret := storedSecret(ctx, t, api, namespace, name)
		if secret != nil {
			if err := api.Delete(ctx, secret); err != nil {
				t.Fatal(err)
			}
		}
		if data == nil {
			return nil
		}
		secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Data: data}
		if err := api.Create(ctx, secret); err != nil {
			t.Fatal(err)
		}
		return secret
	}
	foreign := map[string][]byte{"tls.crt": leaf.CertPEM, "tls.key": leaf.KeyPEM}
	const server, agent = "fleet-controller-tls", "fleet-agent-tls"
	serverLine := unsignedLeafMessage("The CA in Secret fleet-controller-server-ca did not sign the certificate in Secret "+server, server)
	agentLine := unsignedLeafMessage("The CA in Secret fleet-agent-client-ca did not sign the certificate in Secret "+agent, agent)
	emptyLine := unsignedLeafMessage("Secret "+agent+" holds no readable certificate in tls.crt", agent)
	expect := func(step string, condition *metav1.Condition, events []string, lines, said []string) {
		t.Helper()
		if len(lines) == 0 {
			if condition != nil {
				t.Fatalf("%s: condition %+v, want none", step, condition)
			}
		} else if message := strings.Join(lines, "\n"); condition == nil || condition.Status != metav1.ConditionFalse ||
			condition.Reason != "LeafNotSignedByCA" || condition.Message != message {
			t.Fatalf("%s: condition %+v\nwant False, LeafNotSignedByCA, %q", step, condition, message)
		}
		var want []string
		for _, line := range said {
			want = append(want, "Warning LeafNotSignedByCA "+line)
		}
		if !slices.Equal(events, want) {
			t.Fatalf("%s: events %q\nwant %q", step, events, want)
		}
	}
	none := []string(nil)

	condition, events := reconcile(nil)
	expect("the operator's own leaves", condition, events, none, none)

	kept := replace(server, foreign)
	condition, events = reconcile(nil)
	expect("another CA signed the server leaf", condition, events, []string{serverLine}, []string{serverLine})
	if now := storedSecret(ctx, t, api, namespace, server); now.ResourceVersion != kept.ResourceVersion {
		t.Fatal("the operator changed a Secret that is not its own")
	}
	condition, events = reconcile(nil)
	expect("the same again", condition, events, []string{serverLine}, none)
	condition, events = reconcile(func(*kubeneuronv1alpha1.KubeNeuron) {})
	expect("another generation", condition, events, []string{serverLine}, none)

	replace(agent, map[string][]byte{"tls.crt": nil, "tls.key": nil})
	condition, events = reconcile(nil)
	expect("an empty agent leaf too", condition, events, []string{serverLine, emptyLine}, []string{emptyLine})
	replace(agent, foreign)
	condition, events = reconcile(nil)
	expect("another CA signed both", condition, events, []string{serverLine, agentLine}, []string{agentLine})
	condition, events = reconcile(issuer(kubeneuronv1alpha1.TLSIssuerExternal))
	expect("issuer External", condition, events, none, none)
	condition, events = reconcile(issuer(kubeneuronv1alpha1.TLSIssuerOperator))
	expect("issuer Operator again", condition, events, []string{serverLine, agentLine}, []string{serverLine, agentLine})

	replace(server, nil)
	condition, events = reconcile(nil)
	expect("the server Secret deleted", condition, events, []string{agentLine}, none)
	replace(agent, nil)
	condition, events = reconcile(nil)
	expect("both deleted", condition, events, none, none)
	for _, name := range []string{server, agent} {
		if secret := storedSecret(ctx, t, api, namespace, name); !isManagedPKI(secret) {
			t.Fatalf("the operator did not issue Secret %s", name)
		}
	}

	// The other side trusts every CA of the bundle, not the first alone.
	bundle := storedSecret(ctx, t, api, namespace, "fleet-controller-server-ca")
	bundle.Data["ca.crt"] = append(bundle.Data["ca.crt"], other.CertPEM...)
	if err := api.Update(ctx, bundle); err != nil {
		t.Fatal(err)
	}
	replace(server, foreign)
	condition, events = reconcile(nil)
	expect("the CA of the leaf is in the bundle", condition, events, none, none)

	replace(agent, foreign)
	reconcile(nil)
	condition, events = reconcile(func(current *kubeneuronv1alpha1.KubeNeuron) { current.Spec.TLS.ServerSecretRef = nil })
	expect("spec.tls incomplete", condition, events, none, none)
}

// install.sh prints at most 1000 characters of a condition's message: with
// the names it gives the Secrets, that is room for both leaves.
func TestTheMessageAboutBothLeavesFitsInstallSh(t *testing.T) {
	plan := &PKIPlan{}
	empty := &corev1.Secret{}
	other, err := pki.NewAuthority("another-ca", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	foreign := &corev1.Secret{Data: map[string][]byte{"tls.crt": other.CertPEM}}
	for _, secret := range []*corev1.Secret{empty, foreign} {
		plan.Unsigned = nil
		checkUnmanagedLeaf(plan, secret, "kubeneuron-controller-tls", "kubeneuron-controller-server-ca", nil, "kube-neuron")
		checkUnmanagedLeaf(plan, secret, "kubeneuron-agent-tls", "kubeneuron-agent-client-ca", nil, "kube-neuron")
		if got := len(plan.Unsigned[0].Message + "\n" + plan.Unsigned[1].Message); got > 1000 {
			t.Errorf("the message about both leaves has %d characters", got)
		}
	}
}

// The two reasons of TLSMaterialValid=False do not remove each other: only
// what set one clears it.
func TestTheReasonsOfTLSMaterialValidStayApart(t *testing.T) {
	ctx := context.Background()
	installation := operatorIssued(testKubeNeuron())
	api, scheme := pkiAPI(t, installation, interceptor.Funcs{})
	r := &KubeNeuronReconciler{Client: api, Scheme: scheme}
	reason := func() string {
		if condition := meta.FindStatusCondition(installation.Status.Conditions, "TLSMaterialValid"); condition != nil {
			return condition.Reason
		}
		return ""
	}
	set := func(leaves ...unsignedLeaf) {
		t.Helper()
		if err := r.setLeavesNotSigned(ctx, installation, leaves); err != nil {
			t.Fatal(err)
		}
	}
	set(unsignedLeaf{Secret: "s", Message: "m"})
	setTLSMaterialCondition(installation, nil)
	if got := reason(); got != "LeafNotSignedByCA" {
		t.Fatalf("after a finished reconcile the reason is %q", got)
	}
	setTLSMaterialCondition(installation, &CARotationRequiredError{Secret: "s", Reason: "r"})
	set()
	if got := reason(); got != "CARotationRequired" {
		t.Fatalf("without such a leaf the reason is %q, want the CA rotation kept", got)
	}
}

// The controller never becomes ready with such a leaf, and its Pod does not
// say why: Ready names the Secret and the condition.
func TestReadyPointsAtTheUnsignedLeaf(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	other, err := pki.NewAuthority("another-ca", now)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := other.IssueServer("x", []string{"x.example.test"}, now)
	if err != nil {
		t.Fatal(err)
	}
	ready := func(extra ...client.Object) string {
		t.Helper()
		api, start, _ := cachedFixture(t, operatorIssued(testKubeNeuron()), extra...)
		if _, err := start().Reconcile(ctx, fleetRequest); err != nil {
			t.Fatal(err)
		}
		var installation kubeneuronv1alpha1.KubeNeuron
		if err := api.Get(ctx, fleetRequest.NamespacedName, &installation); err != nil {
			t.Fatal(err)
		}
		condition := meta.FindStatusCondition(installation.Status.Conditions, "Ready")
		if condition == nil || condition.Status != metav1.ConditionFalse {
			t.Fatalf("Ready = %+v, want False", condition)
		}
		if meta.FindStatusCondition(installation.Status.Conditions, "TLSMaterialValid") == nil != (len(extra) == 0) {
			t.Fatalf("conditions = %+v", installation.Status.Conditions)
		}
		return condition.Message
	}
	without := ready()
	with := ready(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testKubeNeuron().Spec.Namespace, Name: "fleet-controller-tls"},
		Data:       map[string][]byte{"tls.crt": leaf.CertPEM, "tls.key": leaf.KeyPEM},
	})
	want := strings.TrimSuffix(without, ".") + ". The condition TLSMaterialValid says what to do about Secret fleet-controller-tls"
	if with != want {
		t.Fatalf("Ready message %q\nwant %q", with, want)
	}
	if got := withUnsignedLeaves("", []string{"a", "b"}); got !=
		"controller or agents are not yet available. The condition TLSMaterialValid says what to do about Secret a and Secret b" {
		t.Fatalf("both leaves: %q", got)
	}
}
