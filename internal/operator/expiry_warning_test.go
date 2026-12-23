// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/pki"
)

// With issuer External, cert-manager can write into Secrets that the operator
// made first and that keep its label. The operator says nothing about them
// until a certificate comes close to its expiry, then repeats it before the
// Event is gone, and has nothing more to say once the certificate is renewed.
func TestExpiryWarningsUnderExternal(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	installation := operatorIssued(testKubeNeuron())
	installation.UID = "fleet-uid"
	installation.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerExternal
	api, scheme := pkiAPI(t, installation, interceptor.Funcs{})
	recorder := record.NewFakeRecorder(100)
	r := &KubeNeuronReconciler{Client: api, Scheme: scheme, Recorder: recorder}

	names, _ := pkiSecretNames(installation)
	authority, err := pki.NewAuthority("example-ca", start)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(at time.Time) (map[string][]byte, string) {
		t.Helper()
		leaf, err := authority.IssueServer("x", []string{"x.example.test"}, at)
		if err != nil {
			t.Fatal(err)
		}
		notAfter, err := pki.NotAfter(leaf.CertPEM)
		if err != nil {
			t.Fatal(err)
		}
		return map[string][]byte{corev1.TLSCertKey: leaf.CertPEM, corev1.TLSPrivateKeyKey: leaf.KeyPEM}, notAfter.UTC().Format(time.RFC3339)
	}
	data, expires := issue(start)
	ca := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: installation.Spec.Namespace, Name: names[RoleServerCA]},
		Data:       map[string][]byte{"ca.crt": authority.CertPEM},
	}
	leaf := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: installation.Spec.Namespace, Name: names[RoleServer],
			Labels: map[string]string{managedPKILabel: "true"}},
		Type: corev1.SecretTypeTLS,
		Data: data,
	}
	for _, secret := range []*corev1.Secret{ca, leaf} {
		if err := api.Create(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}
	reconcile := func(r *KubeNeuronReconciler, after time.Duration) []string {
		t.Helper()
		current := &kubeneuronv1alpha1.KubeNeuron{}
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, current); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReconcilePKI(ctx, current, start.Add(after)); err != nil {
			t.Fatal(err)
		}
		var events []string
		for len(recorder.Events) > 0 {
			events = append(events, <-recorder.Events)
		}
		return events
	}
	const day = 24 * time.Hour
	want := func(expires string) string {
		return "Warning TLSMaterialExpiring The certificate in Secret " + names[RoleServer] + " expires on " + expires +
			". The operator does not renew it, because spec.tls.issuer is External. Make sure that something else does."
	}
	expect := func(what string, got []string, want ...string) {
		t.Helper()
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s: events = %q\nwant %q", what, got, want)
		}
	}

	expect("a new certificate", reconcile(r, 0))
	expect("31 days before it expires", reconcile(r, 59*day))
	expect("close to its expiry", reconcile(r, 61*day), want(expires))
	expect("the next pass", reconcile(r, 61*day+2*time.Minute))
	expect("just before the repeat", reconcile(r, 61*day+expiryWarningEvery-time.Second))
	expect("the repeat", reconcile(r, 61*day+expiryWarningEvery), want(expires))
	expect("the pass after that", reconcile(r, 61*day+expiryWarningEvery+2*time.Minute))

	restarted := &KubeNeuronReconciler{Client: api, Scheme: scheme, Recorder: recorder}
	expect("after an operator restart", reconcile(restarted, 61*day+expiryWarningEvery+4*time.Minute), want(expires))
	expect("the next pass after a restart", reconcile(restarted, 61*day+expiryWarningEvery+6*time.Minute))

	leaf.Data, expires = issue(start.Add(63 * day))
	if err := api.Update(ctx, leaf); err != nil {
		t.Fatal(err)
	}
	expect("once renewed", reconcile(r, 63*day))
	expect("a day after the renewal", reconcile(r, 64*day))
	expect("close to the new expiry", reconcile(r, (63+61)*day), want(expires))
}

// The limit is on the expiry warnings only: another Event about the same
// Secret goes out while a warning is held back.
func TestExpiryWarningsHoldBackNoOtherEvent(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	installation := operatorIssued(testKubeNeuron())
	installation.UID = "fleet-uid"
	api, scheme := pkiAPI(t, installation, interceptor.Funcs{})
	recorder := record.NewFakeRecorder(100)
	r := &KubeNeuronReconciler{Client: api, Scheme: scheme, Recorder: recorder}
	names, _ := pkiSecretNames(installation)
	reconcile := func() (expiring, unsigned int) {
		t.Helper()
		current := &kubeneuronv1alpha1.KubeNeuron{}
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, current); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReconcilePKI(ctx, current, now); err != nil {
			t.Fatal(err)
		}
		for len(recorder.Events) > 0 {
			switch event := <-recorder.Events; {
			case !strings.Contains(event, names[RoleServer]):
			case strings.Contains(event, "TLSMaterialExpiring"):
				expiring++
			case strings.Contains(event, leafNotSignedReason):
				unsigned++
			}
		}
		return expiring, unsigned
	}
	reconcile()

	// The CA the operator made signs a certificate that is close to its expiry,
	// in a Secret without the operator's label.
	signing := &corev1.Secret{}
	if err := api.Get(ctx, client.ObjectKey{Namespace: installation.Spec.Namespace, Name: names[RoleServerCA] + signingKeySuffix}, signing); err != nil {
		t.Fatal(err)
	}
	own, err := loadAuthority(signing.Data[signingKeyCertificateKey], signing, nil)
	if err != nil {
		t.Fatal(err)
	}
	other, err := pki.NewAuthority("another-ca", now)
	if err != nil {
		t.Fatal(err)
	}
	put := func(authority *pki.Authority) {
		t.Helper()
		leaf, err := authority.IssueServer("x", []string{"x.example.test"}, now.Add(-70*24*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		secret := &corev1.Secret{}
		if err := api.Get(ctx, client.ObjectKey{Namespace: installation.Spec.Namespace, Name: names[RoleServer]}, secret); err != nil {
			t.Fatal(err)
		}
		secret.Labels = nil
		secret.Data = map[string][]byte{corev1.TLSCertKey: leaf.CertPEM, corev1.TLSPrivateKeyKey: leaf.KeyPEM}
		if err := api.Update(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}
	put(own)
	if expiring, unsigned := reconcile(); expiring != 1 || unsigned != 0 {
		t.Fatalf("a certificate close to its expiry: %d TLSMaterialExpiring, %d %s; want 1 and 0", expiring, unsigned, leafNotSignedReason)
	}
	// Certificates carry whole seconds, so this one expires at the same time.
	put(other)
	if expiring, unsigned := reconcile(); expiring != 0 || unsigned != 1 {
		t.Fatalf("another CA's certificate, same expiry: %d TLSMaterialExpiring, %d %s; want 0 and 1", expiring, unsigned, leafNotSignedReason)
	}
}

// correlatedRecorder passes each Event through client-go's own limits, on a
// clock of the test, and counts what they let through and what they drop.
type correlatedRecorder struct {
	record.EventRecorder
	t             *testing.T
	limits        *record.EventCorrelator
	sent, dropped map[string]int
}

func (r *correlatedRecorder) Event(object runtime.Object, eventType, reason, message string) {
	r.t.Helper()
	installation := object.(*kubeneuronv1alpha1.KubeNeuron)
	result, err := r.limits.EventCorrelate(&corev1.Event{
		InvolvedObject: corev1.ObjectReference{Kind: "KubeNeuron", Name: installation.Name, UID: installation.UID},
		Source:         corev1.EventSource{Component: "kubeneuron-operator"},
		Type:           eventType, Reason: reason, Message: message,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	if result.Skip {
		r.dropped[reason]++
		return
	}
	r.sent[reason]++
}

// client-go limits the Events of one object together. Warnings about all four
// Secrets for days leave room for each other and for an hourly Event of
// another reason; sent in every pass, they would not.
func TestExpiryWarningsStayWithinTheEventLimit(t *testing.T) {
	installation := testKubeNeuron()
	installation.UID = "fleet-uid"
	warnings := []string{"server CA", "server", "client CA", "client"}
	const passEvery, passes = 2 * time.Minute, 3 * 24 * 30
	run := func(send func(r *KubeNeuronReconciler, now time.Time)) *correlatedRecorder {
		now := clocktesting.NewFakePassiveClock(time.Now())
		recorder := &correlatedRecorder{t: t, limits: record.NewEventCorrelator(now), sent: map[string]int{}, dropped: map[string]int{}}
		r := &KubeNeuronReconciler{Recorder: recorder}
		for pass := range passes {
			send(r, now.Now())
			if pass%30 == 0 {
				r.event(installation, corev1.EventTypeWarning, leafNotSignedReason, fmt.Sprintf("the leaf of hour %d", pass/30))
			}
			now.SetTime(now.Now().Add(passEvery))
		}
		return recorder
	}

	limited := run(func(r *KubeNeuronReconciler, now time.Time) { r.sendExpiryWarnings(installation, warnings, now) })
	rounds := int((passes-1)*passEvery/expiryWarningEvery) + 1
	if len(limited.dropped) != 0 || limited.sent["TLSMaterialExpiring"] != 4*rounds || limited.sent[leafNotSignedReason] != 72 {
		t.Errorf("sent %v, dropped %v; want %d TLSMaterialExpiring, 72 %s and none dropped", limited.sent, limited.dropped, 4*rounds, leafNotSignedReason)
	}

	everyPass := run(func(r *KubeNeuronReconciler, _ time.Time) {
		for _, message := range warnings {
			r.event(installation, corev1.EventTypeWarning, "TLSMaterialExpiring", message)
		}
	})
	if everyPass.dropped[leafNotSignedReason] == 0 {
		t.Errorf("warnings in every pass dropped %v; this test no longer shows what the limit is for", everyPass.dropped)
	}
}

// The operator does not renew a leaf under a CA that is not its own, whoever
// issued the leaf, and says so of each one that is close to its expiry, and of
// each Secret that holds no certificate.
func TestLeavesUnderAnUnmanagedCAAreWarnedAbout(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	names, _ := pkiSecretNames(installation)
	authority, err := pki.NewAuthority("example-ca", now)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := authority.IssueServer("x", []string{"x.example.test"}, now.Add(-70*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	notAfter, err := pki.NotAfter(leaf.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []PKIRole{RoleServer, RoleClient} {
		for _, tc := range []struct {
			name   string
			labels map[string]string
			cert   []byte
			why    string
		}{
			{name: "own leaf", cert: leaf.CertPEM, why: "the Secret does not have the label kubeneuron.io/managed-pki=true"},
			{name: "labelled leaf", cert: leaf.CertPEM, labels: map[string]string{managedPKILabel: "true"},
				why: "its CA Secret " + names[leafAuthorities[role]] + " does not have the label kubeneuron.io/managed-pki=true"},
			{name: "no certificate", why: "the Secret does not have the label kubeneuron.io/managed-pki=true"},
		} {
			t.Run(string(role)+" "+tc.name, func(t *testing.T) {
				plan, err := planPKI(installation, pkiInputs{
					leafAuthorities[role]: {Data: map[string][]byte{"ca.crt": authority.CertPEM}},
					role: {ObjectMeta: metav1.ObjectMeta{Labels: tc.labels},
						Data: map[string][]byte{corev1.TLSCertKey: tc.cert}},
				}, now)
				if err != nil {
					t.Fatal(err)
				}
				want := []string{"The certificate in Secret " + names[role] + " expires on " + notAfter.UTC().Format(time.RFC3339) +
					". The operator does not renew it, because " + tc.why + ". Make sure that something else does."}
				if tc.cert == nil {
					want = []string{"The operator cannot read the certificate in Secret " + names[role] +
						". The operator does not renew it, because " + tc.why + "."}
				}
				if !slices.Equal(plan.Warnings, want) {
					t.Fatalf("warnings = %q\nwant %q", plan.Warnings, want)
				}
			})
		}
	}
}

// A leaf that cannot be read is what LeafNotSignedByCA is about. It gets no
// second report as an expiring one.
func TestAnUnreadableLeafIsReportedOnce(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	existing := settledInputs(t, installation, now)
	existing[RoleServer].Labels = nil
	existing[RoleServer].Data[corev1.TLSCertKey] = []byte("garbage")
	plan, err := planPKI(installation, existing, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Unsigned) != 1 || len(plan.Warnings) != 0 {
		t.Fatalf("unsigned = %+v, warnings = %q; want one and none", plan.Unsigned, plan.Warnings)
	}
}

// Two installations can have Secrets of the same name in two namespaces, and
// each one's warning is its own.
func TestExpiryWarningsArePerInstallation(t *testing.T) {
	recorder := record.NewFakeRecorder(10)
	r := &KubeNeuronReconciler{Recorder: recorder}
	one, two := testKubeNeuron(), testKubeNeuron()
	one.UID, two.UID = "one", "two"
	now := time.Now()
	for range 2 {
		r.sendExpiryWarnings(one, []string{"the same text"}, now)
		r.sendExpiryWarnings(two, []string{"the same text"}, now)
	}
	if len(recorder.Events) != 2 {
		t.Fatalf("%d Events, want one for each installation", len(recorder.Events))
	}
}

// The operator remembers a bounded number of sent warnings. Without room it
// repeats one early, and keeps none back.
func TestExpiryWarningsAreBounded(t *testing.T) {
	now := time.Now()
	r := &KubeNeuronReconciler{}
	warning := func(i int) expiryWarning {
		return expiryWarning{installation: types.UID("fleet-uid"), message: fmt.Sprint(i)}
	}
	for i := range 2 * maxExpiryWarnings {
		if !r.expiryWarningDue(warning(i), now.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("warning %d was kept back", i)
		}
		if len(r.expiryWarnings) > maxExpiryWarnings {
			t.Fatalf("%d warnings remembered, want at most %d", len(r.expiryWarnings), maxExpiryWarnings)
		}
	}
	last := now.Add(2 * maxExpiryWarnings * time.Second)
	if r.expiryWarningDue(warning(maxExpiryWarnings), last) {
		t.Fatal("the oldest warning that is still remembered was sent again")
	}
	if !r.expiryWarningDue(warning(maxExpiryWarnings-1), last) {
		t.Fatal("a forgotten warning was kept back")
	}
	if other := (expiryWarning{installation: "other-uid", message: fmt.Sprint(maxExpiryWarnings + 9)}); !r.expiryWarningDue(other, last) {
		t.Fatal("one installation's warning kept back another's")
	}
	if !r.expiryWarningDue(warning(2*maxExpiryWarnings-1), now) {
		t.Fatal("a clock that was set back kept a warning back")
	}
	if !r.expiryWarningDue(warning(0), last.Add(expiryWarningEvery)) || len(r.expiryWarnings) != 1 {
		t.Fatalf("%d warnings remembered after expiryWarningEvery, want the one just sent", len(r.expiryWarnings))
	}
}

// An API server keeps an Event for an hour by default. The repeat comes with
// the first pass after expiryWarningEvery, so both together stay below it.
func TestAnExpiryWarningIsRepeatedBeforeItsEventExpires(t *testing.T) {
	if last := expiryWarningEvery + settledRequeue(&kubeneuronv1alpha1.KubeNeuron{}); last >= time.Hour {
		t.Fatalf("the warning is repeated after up to %s, and its Event is gone after %s", last, time.Hour)
	}
}
