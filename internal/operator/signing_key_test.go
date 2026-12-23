// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/pki"
)

// rc2Inputs is the material as v1.0.0-rc.2 issued it: the signing key of each
// CA beside its bundle, in the CA Secret, and no signing-key Secrets.
func rc2Inputs(t *testing.T, installation *kubeneuronv1alpha1.KubeNeuron, now time.Time) pkiInputs {
	t.Helper()
	plan, err := planPKI(installation, pkiInputs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	existing := issuedInputs(installation, pkiInputs{}, plan)
	for ca, signing := range signingKeyRoles {
		bundle := existing[ca].DeepCopy()
		bundle.Data[caPrivateKeyKey] = existing[signing].Data[caPrivateKeyKey]
		existing[ca] = bundle
		delete(existing, signing)
	}
	return existing
}

// settledInputs is the material once the operator has issued it and has
// nothing left to write.
func settledInputs(t *testing.T, installation *kubeneuronv1alpha1.KubeNeuron, now time.Time) pkiInputs {
	t.Helper()
	plan, err := planPKI(installation, pkiInputs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	return issuedInputs(installation, pkiInputs{}, plan)
}

func planNames(plan *PKIPlan) []string {
	var names []string
	for _, secret := range plan.Secrets {
		names = append(names, secret.Name)
	}
	return names
}

// The upgrade from v1.0.0-rc.2 moves each signing key out of the CA Secret
// that Pods reference, and changes nothing else: the same CAs, the same
// certificates, and so no workload rolls.
func TestUpgradeMovesEachSigningKeyOutOfItsCASecret(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	existing := rc2Inputs(t, installation, now)
	plan, err := planPKI(installation, existing, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Secrets) != 4 || plan.Rotated {
		t.Fatalf("secrets = %v, rotated = %v; want each CA Secret and its signing key written, and nothing reissued",
			planNames(plan), plan.Rotated)
	}
	got := secretsByName(plan)
	for ca := range signingKeyRoles {
		name := existing[ca].Name
		signing := got[name+signingKeySuffix]
		if signing == nil || string(signing.Data["ca.key"]) != string(existing[ca].Data["ca.key"]) ||
			string(signing.Data["ca.crt"]) != string(existing[ca].Data["ca.crt"]) {
			t.Fatalf("%s-signing-key must hold the CA and the key %s held", name, name)
		}
		bundle := got[name]
		if bundle == nil || len(bundle.Data) != 1 || string(bundle.Data["ca.crt"]) != string(existing[ca].Data["ca.crt"]) {
			t.Fatalf("%s must keep its bundle, and only that", name)
		}
		if writtenAt(plan, name+signingKeySuffix) > writtenAt(plan, name) {
			t.Fatalf("the key leaves %s before it is in %s-signing-key", name, name)
		}
	}
	settled, err := planPKI(installation, issuedInputs(installation, existing, plan), now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(settled.Secrets) != 0 {
		t.Fatalf("secrets = %v, want nothing left to write once the keys are moved", planNames(settled))
	}
}

// A signing-key Secret that holds the key of another CA does not stop the
// move while the CA Secret still holds the right one: that is used, and the
// signing-key Secret is written again with it.
func TestASigningKeyOfAnotherCAIsReplacedByTheOneThatMatches(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	existing := rc2Inputs(t, installation, now)
	other, err := pki.NewAuthority("another", now)
	if err != nil {
		t.Fatal(err)
	}
	existing[RoleServerCASigningKey] = signingKeySecret(installation, "kubeneuron-controller-server-ca-signing-key", other)
	plan, err := planPKI(installation, existing, now)
	if err != nil {
		t.Fatalf("planPKI() error = %v, want the key in the CA Secret used", err)
	}
	got := secretsByName(plan)
	signing := got["kubeneuron-controller-server-ca-signing-key"]
	if signing == nil || string(signing.Data["ca.key"]) != string(existing[RoleServerCA].Data["ca.key"]) {
		t.Fatal("the signing-key Secret must be written again with the key that matches the CA")
	}
	if bundle := got["kubeneuron-controller-server-ca"]; bundle == nil || len(bundle.Data) != 1 {
		t.Fatal("the key must then leave the CA Secret")
	}
	if got["kubeneuron-controller-tls"] != nil || plan.Rotated {
		t.Fatal("the CA did not change, so its leaf must not be reissued")
	}
}

// Once the key has left the CA Secret, its signing-key Secret is the only
// copy. Without it — deleted, holding another key, or a CA Secret restored
// from a backup without it — the operator writes nothing and makes no new
// CA: the fleet trusts the old one, and the controller and agents keep
// working on their current certificates.
func TestALostSigningKeyIsNotReplacedByANewCA(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	other, err := pki.NewAuthority("another", now)
	if err != nil {
		t.Fatal(err)
	}
	for name, lose := range map[string]func(pkiInputs){
		"deleted": func(existing pkiInputs) { delete(existing, RoleServerCASigningKey) },
		"another CA's key": func(existing pkiInputs) {
			existing[RoleServerCASigningKey] = signingKeySecret(installation, "kubeneuron-controller-server-ca-signing-key", other)
		},
		"garbage": func(existing pkiInputs) {
			existing[RoleServerCASigningKey].Data["ca.key"] = []byte("garbage")
		},
	} {
		existing := settledInputs(t, installation, now)
		existing[RoleServerCASigningKey] = existing[RoleServerCASigningKey].DeepCopy()
		lose(existing)
		plan, err := planPKI(installation, existing, now.Add(time.Hour))
		var rotation *CARotationRequiredError
		if !errors.As(err, &rotation) || plan != nil {
			t.Fatalf("%s: planPKI() = %v, %v; want CARotationRequired and nothing written", name, plan, err)
		}
		if rotation.Secret != "kubeneuron-controller-server-ca" || rotation.Advice == "" ||
			!strings.Contains(rotation.Reason, "Secret kubeneuron-controller-server-ca-signing-key and Secret kubeneuron-controller-server-ca") {
			t.Fatalf("%s: %+v, want the CA Secret and both places the key was looked for named, with what to do", name, rotation)
		}
	}
}

// The same holds when the issuer was External for a while and the CA Secret
// now holds a certificate of someone else's CA under the managed label: the
// key kept for the old CA does not match it.
func TestAForeignCertificateUnderTheOldSigningKeyRequiresRotation(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	existing := settledInputs(t, installation, now)
	foreign, err := pki.NewAuthority("someone-elses-ca", now)
	if err != nil {
		t.Fatal(err)
	}
	bundle := existing[RoleClientCA].DeepCopy()
	bundle.Data["ca.crt"] = foreign.CertPEM
	existing[RoleClientCA] = bundle
	plan, err := planPKI(installation, existing, now.Add(time.Hour))
	var rotation *CARotationRequiredError
	if !errors.As(err, &rotation) || plan != nil || rotation.Secret != "kubeneuron-agent-client-ca" {
		t.Fatalf("planPKI() = %v, %v; want CARotationRequired for kubeneuron-agent-client-ca and no new CA", plan, err)
	}
}

// A CA Secret deleted alone is restored from its signing-key Secret, with the
// same CA: the agents still trust it, and a new one would cut them off.
func TestACASecretDeletedAloneIsRestoredFromItsSigningKey(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	existing := settledInputs(t, installation, now)
	original := existing[RoleServerCA]
	delete(existing, RoleServerCA)
	plan, err := planPKI(installation, existing, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if names := planNames(plan); len(names) != 1 || names[0] != "kubeneuron-controller-server-ca" || plan.Rotated {
		t.Fatalf("secrets = %v, rotated = %v; want only the CA Secret written again", names, plan.Rotated)
	}
	if restored := plan.Secrets[0]; string(restored.Data["ca.crt"]) != string(original.Data["ca.crt"]) || len(restored.Data) != 1 {
		t.Fatal("the CA Secret must hold the same CA again, and no key")
	}

	// A signing-key Secret that holds no CA restores nothing.
	broken := existing[RoleServerCASigningKey].DeepCopy()
	broken.Data["ca.crt"] = []byte("garbage")
	existing[RoleServerCASigningKey] = broken
	if _, err := planPKI(installation, existing, now.Add(time.Hour)); !errors.As(err, new(*CARotationRequiredError)) {
		t.Fatalf("planPKI() error = %v, want CARotationRequired rather than a new CA", err)
	}
}

// What the condition says when the key is lost: what happened, what still
// works, and what to do. The rotation procedure does not help here.
func TestALostSigningKeySaysWhatToDo(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	existing := settledInputs(t, installation, now)
	delete(existing, RoleServerCASigningKey)
	_, err := planPKI(installation, existing, now)
	if err == nil {
		t.Fatal("planPKI() succeeded without the signing key")
	}
	setTLSMaterialCondition(installation, err)
	condition := meta.FindStatusCondition(installation.Status.Conditions, "TLSMaterialValid")
	want := "kubeneuron-controller-server-ca: its signing key is missing, or does not match the CA, in both Secret " +
		"kubeneuron-controller-server-ca-signing-key and Secret kubeneuron-controller-server-ca. " +
		"Nothing else in this installation converges until the key is back or new CAs are issued. " +
		"The controller and agents keep working on their current certificates until those expire. " +
		"If you have a copy of Secret kubeneuron-controller-server-ca-signing-key, restore it; " +
		`otherwise issue new CAs as docs/operations.md describes in "Issuing new CAs".`
	if condition == nil || condition.Reason != "CARotationRequired" || condition.Message != want {
		t.Fatalf("condition = %+v\nwant message %q", condition, want)
	}
	if !strings.HasPrefix(err.Error(), "managed CA Secret kubeneuron-controller-server-ca requires manual rotation: its signing key is missing") ||
		!strings.HasSuffix(err.Error(), `as docs/operations.md describes in "Issuing new CAs".`) {
		t.Fatalf("error = %q", err)
	}
}

// A CA the operator issued that expires soon, has expired, or cannot be read
// stops the reconcile. The condition says when, and leads to "Issuing new
// CAs": hack/tls-rotate.sh does not take the material the operator issued.
func TestAnExpiringOrUnreadableCASaysWhatToDo(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	existing := settledInputs(t, installation, now)
	block, _ := pem.Decode(existing[RoleServerCA].Data["ca.crt"])
	if block == nil {
		t.Fatal("the server CA Secret holds no PEM certificate")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	expiry := certificate.NotAfter.UTC().Format(time.DateOnly)
	inTime := "Nothing else in this installation converges until new CAs are issued. " +
		"The operator does not replace a CA by itself, because agents cannot report to the controller while the new one rolls out. " +
		`Issue new CAs as docs/operations.md describes in "Issuing new CAs".`

	broken := maps.Clone(existing)
	bundle := broken[RoleClientCA].DeepCopy()
	bundle.Data["ca.crt"] = []byte("garbage")
	broken[RoleClientCA] = bundle

	for _, tc := range []struct {
		name     string
		existing pkiInputs
		at       time.Time
		want     string
	}{
		{
			name:     "expiring",
			existing: existing,
			at:       certificate.NotAfter.Add(-20 * 24 * time.Hour),
			want:     "kubeneuron-controller-server-ca: the CA certificate expires on " + expiry + ". " + inTime,
		},
		{
			name:     "expired",
			existing: existing,
			at:       certificate.NotAfter.Add(time.Hour),
			want:     "kubeneuron-controller-server-ca: the CA certificate expired on " + expiry + ". " + inTime,
		},
		{
			name:     "unreadable",
			existing: broken,
			at:       now.Add(time.Hour),
			want: "kubeneuron-agent-client-ca: the CA certificate in this Secret cannot be read. " +
				"Nothing else in this installation converges until it can be read again or new CAs are issued. " +
				"Pods that are already running keep working; a Pod that restarts may not start or connect until the Secret can be read again. " +
				"If you have a copy of Secret kubeneuron-agent-client-ca, restore it; " +
				`otherwise see "Issuing new CAs" in docs/operations.md, which also says when the operator can restore this Secret by itself.`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := planPKI(installation, tc.existing, tc.at)
			if !errors.As(err, new(*CARotationRequiredError)) {
				t.Fatalf("planPKI() error = %v, want CARotationRequired", err)
			}
			inst := installation.DeepCopy()
			setTLSMaterialCondition(inst, err)
			condition := meta.FindStatusCondition(inst.Status.Conditions, "TLSMaterialValid")
			if condition == nil || condition.Reason != "CARotationRequired" || condition.Message != tc.want {
				t.Fatalf("condition = %+v\nwant message %q", condition, tc.want)
			}
		})
	}
}

// With issuer External the operator reads no signing key, so a CA it issued
// before is judged by its certificate alone: a CA Secret without a key is not
// "unreadable". What it says of a labelled Secret is what it says of any other.
func TestExternalIssuerJudgesAManagedCAByItsCertificate(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	existing := settledInputs(t, installation, now)
	for _, signing := range signingKeyRoles {
		delete(existing, signing)
	}
	if plan := planUnissued(installation, existing, now.Add(time.Hour)); len(plan.Warnings) != 0 || len(plan.Secrets) != 0 {
		t.Fatalf("planUnissued() = %+v; want nothing to say about healthy material", plan)
	}
	names, _ := pkiSecretNames(installation)
	warning := func(role PKIRole, key, expires string) string {
		notAfter, err := pki.NotAfter(existing[role].Data[key])
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("The certificate in Secret %s %s on %s. The operator does not renew it, because spec.tls.issuer is External. "+
			"Make sure that something else does.", names[role], expires, notAfter.UTC().Format(time.RFC3339))
	}
	leaves := []string{warning(RoleServer, corev1.TLSCertKey, "expires"), warning(RoleClient, corev1.TLSCertKey, "expires")}
	if plan := planUnissued(installation, existing, now.Add(pki.LeafLifetime-20*24*time.Hour)); !slices.Equal(plan.Warnings, leaves) {
		t.Fatalf("near the leaves' expiry: %q\nwant %q", plan.Warnings, leaves)
	}
	all := []string{warning(RoleServerCA, "ca.crt", "expires"), warning(RoleClientCA, "ca.crt", "expires"),
		warning(RoleServer, corev1.TLSCertKey, "expired"), warning(RoleClient, corev1.TLSCertKey, "expired")}
	if plan := planUnissued(installation, existing, now.Add(pki.CALifetime-20*24*time.Hour)); !slices.Equal(plan.Warnings, all) {
		t.Fatalf("near the CAs' expiry: %q\nwant %q", plan.Warnings, all)
	}
	broken := existing[RoleClientCA].DeepCopy()
	existing[RoleClientCA] = broken
	unreadable := []string{"The operator cannot read the certificate in Secret " + names[RoleClientCA] +
		". The operator does not renew it, because spec.tls.issuer is External."}
	for name, data := range map[string]map[string][]byte{"garbage": {"ca.crt": []byte("garbage")}, "empty": {"ca.crt": {}}, "no data": nil} {
		broken.Data = data
		if plan := planUnissued(installation, existing, now); !slices.Equal(plan.Warnings, unreadable) {
			t.Errorf("with a broken CA (%s): %q\nwant %q", name, plan.Warnings, unreadable)
		}
	}
}

// Whatever the reference, a Pod would refer to the Secret it names, so none
// may name a signing-key Secret; one in another namespace names another
// Secret.
func TestNoReferenceMayNameASigningKeySecret(t *testing.T) {
	serverSigning := func(kn *kubeneuronv1alpha1.KubeNeuron) string {
		return kn.Spec.TLS.ServerCASecretRef.Name + signingKeySuffix
	}
	clientSigning := func(kn *kubeneuronv1alpha1.KubeNeuron) string {
		return kn.Spec.TLS.ClientCASecretRef.Name + signingKeySuffix
	}
	for path, name := range map[string]func(*kubeneuronv1alpha1.KubeNeuron){
		"spec.tls.serverSecretRef": func(kn *kubeneuronv1alpha1.KubeNeuron) {
			kn.Spec.TLS.ServerSecretRef.Name = serverSigning(kn)
		},
		"spec.tls.clientSecretRef": func(kn *kubeneuronv1alpha1.KubeNeuron) {
			kn.Spec.TLS.ClientSecretRef.Name = clientSigning(kn)
		},
		"spec.tls.clientCASecretRef": func(kn *kubeneuronv1alpha1.KubeNeuron) {
			kn.Spec.TLS.ClientCASecretRef.Name = serverSigning(kn)
		},
		"spec.tls.publicServerSecretRef": func(kn *kubeneuronv1alpha1.KubeNeuron) {
			kn.Spec.TLS.PublicServerSecretRef = &kubeneuronv1alpha1.SecretReference{Name: clientSigning(kn)}
		},
		"spec.notifications.webhook": func(kn *kubeneuronv1alpha1.KubeNeuron) {
			kn.Spec.Notifications = &kubeneuronv1alpha1.NotificationsSpec{Webhook: &kubeneuronv1alpha1.SecretReference{Name: serverSigning(kn)}}
		},
		"spec.auth.users": func(kn *kubeneuronv1alpha1.KubeNeuron) {
			kn.Spec.Auth = &kubeneuronv1alpha1.AuthSpec{Users: &kubeneuronv1alpha1.SecretReference{Name: clientSigning(kn)}}
		},
		"spec.auth.oidc.clientSecretRef": func(kn *kubeneuronv1alpha1.KubeNeuron) {
			kn.Spec.Auth = &kubeneuronv1alpha1.AuthSpec{OIDC: &kubeneuronv1alpha1.OIDCSpec{
				ClientSecretRef: kubeneuronv1alpha1.SecretReference{Name: " " + serverSigning(kn)}}}
		},
		"spec.workflowStore.secretRef": func(kn *kubeneuronv1alpha1.KubeNeuron) {
			kn.Spec.WorkflowStore.SecretRef = &kubeneuronv1alpha1.SecretReference{Name: serverSigning(kn), Key: "dsn"}
		},
	} {
		installation := validTLSInstallation()
		name(installation)
		err := validateTLS(installation)
		if err == nil || !strings.HasPrefix(err.Error(), path+" names Secret") || !strings.Contains(err.Error(), "signing key") {
			t.Errorf("%s naming a signing-key Secret: error = %v", path, err)
		}
	}
	installation := validTLSInstallation()
	installation.Spec.Notifications = &kubeneuronv1alpha1.NotificationsSpec{
		Webhook: &kubeneuronv1alpha1.SecretReference{Name: serverSigning(installation), Namespace: "elsewhere"}}
	if err := validateTLS(installation); err != nil {
		t.Errorf("a reference to a Secret of that name in another namespace: error = %v", err)
	}
}

// pkiAPI is a fake API server with installation and objects on it. The
// installation's Secrets are owned by it, as the operator's are.
func pkiAPI(t *testing.T, installation *kubeneuronv1alpha1.KubeNeuron, funcs interceptor.Funcs, secrets ...*corev1.Secret) (client.WithWatch, *runtime.Scheme) {
	t.Helper()
	scheme := newOperatorScheme(t)
	objects := []client.Object{installation}
	for _, secret := range secrets {
		secret = secret.DeepCopy()
		if err := controllerutil.SetControllerReference(installation, secret, scheme); err != nil {
			t.Fatal(err)
		}
		objects = append(objects, secret)
	}
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&kubeneuronv1alpha1.KubeNeuron{}).
		WithObjects(objects...).
		WithInterceptorFuncs(funcs).
		Build()
	return api, scheme
}

func storedSecret(ctx context.Context, t *testing.T, api client.Reader, namespace, name string) *corev1.Secret {
	t.Helper()
	secret := &corev1.Secret{}
	err := api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret)
	switch {
	case err == nil:
		return secret
	case strings.Contains(err.Error(), "not found"):
		return nil
	}
	t.Fatal(err)
	return nil
}

// everyCAHasItsKey fails unless the key of each CA on api — the first
// certificate of its CA Secret, or of its signing-key Secret while the CA
// Secret is missing — is in one of the two.
func everyCAHasItsKey(ctx context.Context, t *testing.T, api client.Reader, installation *kubeneuronv1alpha1.KubeNeuron, after string) {
	t.Helper()
	names, _ := pkiSecretNames(installation)
	keys := pkiCAKeys(installation)
	for ca := range signingKeyRoles {
		bundle := storedSecret(ctx, t, api, installation.Spec.Namespace, names[ca])
		signing := storedSecret(ctx, t, api, installation.Spec.Namespace, names[ca]+signingKeySuffix)
		var certPEM []byte
		switch {
		case bundle != nil:
			certPEM = bundle.Data[keys[ca]]
		case signing != nil:
			certPEM = signing.Data[signingKeyCertificateKey]
		default:
			continue
		}
		found := false
		for _, secret := range []*corev1.Secret{signing, bundle} {
			if secret == nil {
				continue
			}
			if _, err := pki.LoadAuthority(pki.Material{CertPEM: certPEM, KeyPEM: secret.Data[caPrivateKeyKey]}); err == nil {
				found = true
			}
		}
		if !found {
			t.Fatalf("after %s no Secret holds the key of the CA in %s", after, names[ca])
		}
	}
}

// An operator can stop after any one of its writes. Failing each write in
// turn, then reconciling as a restarted operator would: after every write
// some Secret holds the key of each CA, the operator settles on the CA it
// had, and the key ends up in its signing-key Secret alone.
func TestEveryWriteLeavesTheKeyWhereTheOperatorFindsIt(t *testing.T) {
	now := time.Now()
	for _, start := range []string{"upgrade from rc.2", "new installation"} {
		t.Run(start, func(t *testing.T) {
			failed := 0
			for k := 1; ; k++ {
				ctx := context.Background()
				installation := operatorIssued(testKubeNeuron())
				installation.UID = "fleet-uid"
				var before []*corev1.Secret
				if start == "upgrade from rc.2" {
					for _, secret := range rc2Inputs(t, installation, now.Add(-time.Hour)) {
						before = append(before, secret)
					}
				}
				writes := 0
				firstCA := map[string]string{}
				write := func(ctx context.Context, c client.WithWatch, obj client.Object, do func() error) error {
					secret, ok := obj.(*corev1.Secret)
					if !ok {
						return do()
					}
					writes++
					if writes == k {
						return errors.New("the operator stopped here")
					}
					if err := do(); err != nil {
						return err
					}
					if strings.HasSuffix(secret.Name, signingKeySuffix) && firstCA[secret.Name] == "" {
						firstCA[secret.Name] = string(secret.Data[signingKeyCertificateKey])
					}
					everyCAHasItsKey(ctx, t, c, installation, fmt.Sprintf("write %d (%s)", writes, secret.Name))
					return nil
				}
				api, scheme := pkiAPI(t, installation, interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						return write(ctx, c, obj, func() error { return c.Create(ctx, obj, opts...) })
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						return write(ctx, c, obj, func() error { return c.Update(ctx, obj, opts...) })
					},
				}, before...)
				r := &KubeNeuronReconciler{Client: api, Scheme: scheme}
				current := &kubeneuronv1alpha1.KubeNeuron{}
				if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, current); err != nil {
					t.Fatal(err)
				}
				if _, err := r.ReconcilePKI(ctx, current, now); writes < k {
					if err != nil {
						t.Fatal(err)
					}
					break
				} else if err == nil {
					t.Fatalf("write %d failed and ReconcilePKI() reported no error", k)
				}
				failed++
				if _, err := r.ReconcilePKI(ctx, current, now); err != nil {
					t.Fatalf("after failed write %d: ReconcilePKI() error = %v", k, err)
				}
				settled := writes
				if _, err := r.ReconcilePKI(ctx, current, now); err != nil || writes != settled {
					t.Fatalf("after failed write %d the material does not settle: %v, %d more writes", k, err, writes-settled)
				}

				names, _ := pkiSecretNames(installation)
				for ca := range signingKeyRoles {
					bundle := storedSecret(ctx, t, api, installation.Spec.Namespace, names[ca])
					signing := storedSecret(ctx, t, api, installation.Spec.Namespace, names[ca]+signingKeySuffix)
					if bundle == nil || len(bundle.Data) != 1 || signing == nil {
						t.Fatalf("after failed write %d: %s must hold its bundle alone, beside %s-signing-key", k, names[ca], names[ca])
					}
					if _, err := pki.LoadAuthority(pki.Material{CertPEM: bundle.Data["ca.crt"], KeyPEM: signing.Data["ca.key"]}); err != nil {
						t.Fatalf("after failed write %d: the key in %s-signing-key is not the CA's: %v", k, names[ca], err)
					}
					if first := firstCA[names[ca]+signingKeySuffix]; first != "" && first != string(bundle.Data["ca.crt"]) {
						t.Fatalf("after failed write %d: %s holds another CA than the one whose key was written first", k, names[ca])
					}
				}
				for _, secret := range before {
					stored := storedSecret(ctx, t, api, installation.Spec.Namespace, secret.Name)
					for _, key := range []string{"ca.crt", "tls.crt"} {
						if string(stored.Data[key]) != string(secret.Data[key]) {
							t.Fatalf("after failed write %d: %s %s changed; the upgrade must reissue nothing", k, secret.Name, key)
						}
					}
				}
			}
			if failed == 0 {
				t.Fatal("no write was failed")
			}
		})
	}
}

// With issuer External, the operator says once that it kept the CA signing
// keys, and how to delete them. It learns of them from their metadata alone,
// and says nothing more once they are gone.
func TestSigningKeysRetainedWhileTheIssuerIsExternal(t *testing.T) {
	ctx := context.Background()
	installation := operatorIssued(testKubeNeuron())
	installation.UID = "fleet-uid"
	var reads []string
	api, scheme := pkiAPI(t, installation, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if strings.HasSuffix(key.Name, signingKeySuffix) {
				reads = append(reads, fmt.Sprintf("%T", obj))
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	recorder := record.NewFakeRecorder(100)
	r := &KubeNeuronReconciler{Client: api, Scheme: scheme, Recorder: recorder}
	reconcile := func(issuer kubeneuronv1alpha1.TLSIssuer) *metav1.Condition {
		t.Helper()
		current := &kubeneuronv1alpha1.KubeNeuron{}
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, current); err != nil {
			t.Fatal(err)
		}
		if current.Spec.TLS.Issuer != issuer {
			current.Spec.TLS.Issuer = issuer
			if err := api.Update(ctx, current); err != nil {
				t.Fatal(err)
			}
		}
		reads = nil
		if _, err := r.ReconcilePKI(ctx, current, time.Now()); err != nil {
			t.Fatalf("ReconcilePKI() with issuer %s: %v", issuer, err)
		}
		stored := &kubeneuronv1alpha1.KubeNeuron{}
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, stored); err != nil {
			t.Fatal(err)
		}
		return meta.FindStatusCondition(stored.Status.Conditions, signingKeysRetainedCondition)
	}
	events := func() []string {
		var out []string
		for {
			select {
			case event := <-recorder.Events:
				out = append(out, event)
			default:
				return out
			}
		}
	}
	deleteSecret := func(name string) {
		t.Helper()
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: installation.Spec.Namespace, Name: name}}
		if err := api.Delete(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}

	if condition := reconcile(kubeneuronv1alpha1.TLSIssuerOperator); condition != nil {
		t.Fatalf("issuing: %+v, want no %s", condition, signingKeysRetainedCondition)
	}
	events()

	both := "spec.tls.issuer is External, so the operator no longer uses the CA signing keys it kept in Secrets " +
		"fleet-controller-server-ca-signing-key and fleet-agent-client-ca-signing-key. It does not read or delete them; " +
		"they are deleted with the KubeNeuron resource. If you will not go back to issuer Operator with these CAs, run: " +
		"kubectl -n kube-neuron-system delete secret fleet-controller-server-ca-signing-key fleet-agent-client-ca-signing-key"
	condition := reconcile(kubeneuronv1alpha1.TLSIssuerExternal)
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != "IssuerExternal" || condition.Message != both {
		t.Fatalf("condition = %+v\nwant True, IssuerExternal, %q", condition, both)
	}
	if len(reads) != 2 || reads[0] != "*v1.PartialObjectMetadata" || reads[1] != "*v1.PartialObjectMetadata" {
		t.Fatalf("reads of the signing-key Secrets = %v, want their metadata alone", reads)
	}
	if got := events(); len(got) != 1 || got[0] != "Normal SigningKeysRetained "+both {
		t.Fatalf("events = %q, want one SigningKeysRetained and no warning about the CA Secrets without a key", got)
	}
	if reconcile(kubeneuronv1alpha1.TLSIssuerExternal) == nil || len(events()) != 0 {
		t.Fatal("the condition must stay, and the event must not repeat")
	}

	deleteSecret("fleet-controller-server-ca-signing-key")
	one := "spec.tls.issuer is External, so the operator no longer uses the CA signing key it kept in Secret " +
		"fleet-agent-client-ca-signing-key. It does not read or delete it; it is deleted with the KubeNeuron resource. " +
		"If you will not go back to issuer Operator with this CA, run: " +
		"kubectl -n kube-neuron-system delete secret fleet-agent-client-ca-signing-key"
	if condition := reconcile(kubeneuronv1alpha1.TLSIssuerExternal); condition == nil || condition.Message != one {
		t.Fatalf("condition = %+v\nwant %q", condition, one)
	}
	deleteSecret("fleet-agent-client-ca-signing-key")
	if condition := reconcile(kubeneuronv1alpha1.TLSIssuerExternal); condition != nil {
		t.Fatalf("both signing keys deleted: %+v, want the condition gone", condition)
	}

	// A Secret of that name the installation does not own is not its key.
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: installation.Spec.Namespace, Name: "fleet-agent-client-ca-signing-key"}}
	if err := api.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if condition := reconcile(kubeneuronv1alpha1.TLSIssuerExternal); condition != nil {
		t.Fatalf("a Secret the installation does not own: %+v, want no condition", condition)
	}
}

// Back to issuer Operator, the condition goes, and the operator signs with
// the keys it kept: the CAs stay the same.
func TestSigningKeysRetainedClearsWhenTheOperatorIssuesAgain(t *testing.T) {
	ctx := context.Background()
	installation := operatorIssued(testKubeNeuron())
	installation.UID = "fleet-uid"
	api, scheme := pkiAPI(t, installation, interceptor.Funcs{})
	r := &KubeNeuronReconciler{Client: api, Scheme: scheme}
	reconcile := func(issuer kubeneuronv1alpha1.TLSIssuer) *kubeneuronv1alpha1.KubeNeuron {
		t.Helper()
		current := &kubeneuronv1alpha1.KubeNeuron{}
		if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, current); err != nil {
			t.Fatal(err)
		}
		current.Spec.TLS.Issuer = issuer
		if err := api.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReconcilePKI(ctx, current, time.Now()); err != nil {
			t.Fatalf("ReconcilePKI() with issuer %s: %v", issuer, err)
		}
		return current
	}
	reconcile(kubeneuronv1alpha1.TLSIssuerOperator)
	issued := storedSecret(ctx, t, api, installation.Spec.Namespace, "fleet-agent-client-ca")
	if meta.FindStatusCondition(reconcile(kubeneuronv1alpha1.TLSIssuerExternal).Status.Conditions, signingKeysRetainedCondition) == nil {
		t.Fatal("issuer External with the signing keys kept: no condition")
	}
	if meta.FindStatusCondition(reconcile(kubeneuronv1alpha1.TLSIssuerOperator).Status.Conditions, signingKeysRetainedCondition) != nil {
		t.Fatal("issuer Operator again: the condition must go")
	}
	if again := storedSecret(ctx, t, api, installation.Spec.Namespace, "fleet-agent-client-ca"); again.ResourceVersion != issued.ResourceVersion {
		t.Fatal("issuer Operator again: the CA must be the one it had")
	}
}

// An installation switched to issuer External on v1.0.0-rc.2 still has the
// signing key of each CA the operator issued in the CA Secret that Pods refer
// to. The operator moves it as issuer Operator would, in the same two writes,
// and changes nothing else: the same certificates, so no workload rolls. It
// moves no key it did not leave there itself, and none into a Secret that is
// not the installation's; of those, it names the keys left in a CA Secret it
// issued for the installation. Only while it moves a key does it read a
// signing-key Secret in full.
func TestIssuerExternalMovesTheSigningKeyRC2KeptInACASecret(t *testing.T) {
	now := time.Now()
	other, err := pki.NewAuthority("another-ca", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, variant := range []struct {
		name string
		// prepare changes, for both CAs, the material as rc.2 left it.
		prepare func(ctx context.Context, t *testing.T, api client.Client, installation *kubeneuronv1alpha1.KubeNeuron, ca *corev1.Secret)
		writes  int
		// notMoved: the operator says it left a key in a CA Secret.
		notMoved bool
	}{
		{name: "as v1.0.0-rc.2 left it", writes: 4},
		{
			name: "after a move that stopped before the CA Secret",
			prepare: func(ctx context.Context, t *testing.T, api client.Client, installation *kubeneuronv1alpha1.KubeNeuron, ca *corev1.Secret) {
				authority, err := pki.LoadAuthority(pki.Material{CertPEM: ca.Data["ca.crt"], KeyPEM: ca.Data["ca.key"]})
				if err != nil {
					t.Fatal(err)
				}
				signing := signingKeySecret(installation, ca.Name+signingKeySuffix, authority)
				if err := controllerutil.SetControllerReference(installation, signing, api.Scheme()); err != nil {
					t.Fatal(err)
				}
				if err := api.Create(ctx, signing); err != nil {
					t.Fatal(err)
				}
			},
			writes: 2,
		},
		{
			name: "a CA Secret without the operator's label",
			prepare: func(ctx context.Context, t *testing.T, api client.Client, _ *kubeneuronv1alpha1.KubeNeuron, ca *corev1.Secret) {
				delete(ca.Labels, managedPKILabel)
				if err := api.Update(ctx, ca); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "a CA Secret the installation does not control",
			prepare: func(ctx context.Context, t *testing.T, api client.Client, _ *kubeneuronv1alpha1.KubeNeuron, ca *corev1.Secret) {
				ca.OwnerReferences = nil
				if err := api.Update(ctx, ca); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "a key that is not the CA's",
			prepare: func(ctx context.Context, t *testing.T, api client.Client, _ *kubeneuronv1alpha1.KubeNeuron, ca *corev1.Secret) {
				ca.Data["ca.key"] = other.KeyPEM
				if err := api.Update(ctx, ca); err != nil {
					t.Fatal(err)
				}
			},
			notMoved: true,
		},
		{
			name: "an empty ca.key",
			prepare: func(ctx context.Context, t *testing.T, api client.Client, _ *kubeneuronv1alpha1.KubeNeuron, ca *corev1.Secret) {
				ca.Data["ca.key"] = []byte{}
				if err := api.Update(ctx, ca); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "a signing-key Secret the installation does not control",
			prepare: func(ctx context.Context, t *testing.T, api client.Client, _ *kubeneuronv1alpha1.KubeNeuron, ca *corev1.Secret) {
				foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ca.Namespace, Name: ca.Name + signingKeySuffix}}
				if err := api.Create(ctx, foreign); err != nil {
					t.Fatal(err)
				}
			},
			notMoved: true,
		},
	} {
		t.Run(variant.name, func(t *testing.T) {
			ctx := context.Background()
			installation := operatorIssued(testKubeNeuron())
			installation.UID = "fleet-uid"
			rc2 := rc2Inputs(t, installation, now.Add(-time.Hour))
			installation.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerExternal
			var secrets []*corev1.Secret
			for _, secret := range rc2 {
				secrets = append(secrets, secret)
			}
			var reads, writes []string
			write := func(obj client.Object, do func() error) error {
				if _, ok := obj.(*corev1.Secret); ok {
					writes = append(writes, obj.GetName())
				}
				return do()
			}
			api, scheme := pkiAPI(t, installation, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if strings.HasSuffix(key.Name, signingKeySuffix) {
						reads = append(reads, fmt.Sprintf("%T", obj))
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					return write(obj, func() error { return c.Create(ctx, obj, opts...) })
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					return write(obj, func() error { return c.Update(ctx, obj, opts...) })
				},
			}, secrets...)
			names, _ := pkiSecretNames(installation)
			if variant.prepare != nil {
				for ca := range signingKeyRoles {
					variant.prepare(ctx, t, api, installation, storedSecret(ctx, t, api, installation.Spec.Namespace, names[ca]))
				}
			}
			before := map[string]*corev1.Secret{}
			for _, name := range []string{names[RoleServerCA], names[RoleClientCA], names[RoleServerCA] + signingKeySuffix,
				names[RoleClientCA] + signingKeySuffix, names[RoleServer], names[RoleClient]} {
				before[name] = storedSecret(ctx, t, api, installation.Spec.Namespace, name)
			}
			r := &KubeNeuronReconciler{Client: api, Scheme: scheme, Recorder: record.NewFakeRecorder(100)}
			current := &kubeneuronv1alpha1.KubeNeuron{}
			if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, current); err != nil {
				t.Fatal(err)
			}
			revision, err := r.tlsRevision(ctx, current, rc2, nil)
			if err != nil {
				t.Fatal(err)
			}
			reads, writes = nil, nil
			result, err := r.ReconcilePKI(ctx, current, now)
			if err != nil {
				t.Fatalf("ReconcilePKI() error = %v", err)
			}
			reconcileReads := slices.Clone(reads)
			if result.Revisions != revision || result.Rotated {
				t.Fatalf("result = %+v, want the revisions of the material as it was, %+v: no workload may roll", result, revision)
			}
			if len(writes) != variant.writes {
				t.Fatalf("writes = %v, want %d", writes, variant.writes)
			}
			moved := variant.writes > 0
			for ca := range signingKeyRoles {
				name := names[ca]
				was, bundle := before[name], storedSecret(ctx, t, api, installation.Spec.Namespace, name)
				signing := storedSecret(ctx, t, api, installation.Spec.Namespace, name+signingKeySuffix)
				if !moved {
					if bundle.ResourceVersion != was.ResourceVersion || !sameData(signing, before[name+signingKeySuffix]) {
						t.Fatalf("%s or %s-signing-key changed; the operator must not move a key it did not leave there", name, name)
					}
					continue
				}
				if len(bundle.Data) != 1 || string(bundle.Data["ca.crt"]) != string(was.Data["ca.crt"]) ||
					!maps.Equal(bundle.Labels, was.Labels) || !metav1.IsControlledBy(bundle, current) {
					t.Fatalf("%s must keep its labels, its owner and its bundle, and lose only the key: %+v", name, bundle)
				}
				if signing == nil || !isManagedPKI(signing) || !metav1.IsControlledBy(signing, current) || len(signing.Data) != 2 ||
					string(signing.Data["ca.crt"]) != string(was.Data["ca.crt"]) || string(signing.Data["ca.key"]) != string(was.Data["ca.key"]) {
					t.Fatalf("%s-signing-key must hold the CA and the key %s held, as the installation's", name, name)
				}
				if slices.Index(writes, name+signingKeySuffix) > slices.Index(writes, name) {
					t.Fatalf("writes = %v: the key leaves %s before it is in %s-signing-key", writes, name, name)
				}
			}
			for _, leaf := range []PKIRole{RoleServer, RoleClient} {
				if stored := storedSecret(ctx, t, api, installation.Spec.Namespace, names[leaf]); stored.ResourceVersion != before[names[leaf]].ResourceVersion {
					t.Fatalf("%s changed; the move must reissue nothing", names[leaf])
				}
			}
			stored := &kubeneuronv1alpha1.KubeNeuron{}
			if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, stored); err != nil {
				t.Fatal(err)
			}
			if condition := meta.FindStatusCondition(stored.Status.Conditions, signingKeysRetainedCondition); moved != (condition != nil) {
				t.Fatalf("condition %s = %+v, want it to name the signing-key Secrets once the keys are in them", signingKeysRetainedCondition, condition)
			}
			if condition := meta.FindStatusCondition(stored.Status.Conditions, signingKeyNotMovedCondition); variant.notMoved != (condition != nil) {
				t.Fatalf("condition %s = %+v, want it while a key is left in a CA Secret the operator issued for the installation, and only then",
					signingKeyNotMovedCondition, condition)
			}
			if !moved && slices.ContainsFunc(reconcileReads, func(read string) bool { return read != "*v1.PartialObjectMetadata" }) {
				t.Fatalf("reads of the signing-key Secrets = %v, want their metadata alone while no key is moved", reconcileReads)
			}

			reads, writes = nil, nil
			again, err := r.ReconcilePKI(ctx, current, now)
			if err != nil || again.Revisions != revision || len(writes) != 0 {
				t.Fatalf("again: %+v, %v, writes %v; want nothing left to write, and the same revisions", again, err, writes)
			}
			if slices.ContainsFunc(reads, func(read string) bool { return read != "*v1.PartialObjectMetadata" }) {
				t.Fatalf("again: reads of the signing-key Secrets = %v, want their metadata alone", reads)
			}
		})
	}
}

// With issuer External, the operator says once of each key it left in a CA
// Secret it issued, without blocking anything, which Pods let the kubelet
// read it and what to do about it. Once the Secret in the way is gone, the
// next reconcile moves the key. Once the key that is not the CA's is removed
// with the command it gives, nothing is left to say, and the CA needs no
// rotation.
func TestIssuerExternalSaysWhichSigningKeyItDidNotMove(t *testing.T) {
	now := time.Now()
	other, err := pki.NewAuthority("another-ca", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range []struct{ kind, serverCAReaders string }{
		{kind: "SQLite", serverCAReaders: "Agent Pods"},
		{kind: "Postgres", serverCAReaders: "Agent and controller Pods"},
	} {
		t.Run(store.kind, func(t *testing.T) {
			ctx := context.Background()
			installation := operatorIssued(testKubeNeuron())
			installation.UID = "fleet-uid"
			installation.Spec.WorkflowStore.Type = store.kind
			rc2 := rc2Inputs(t, installation, now.Add(-time.Hour))
			installation.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerExternal
			var secrets []*corev1.Secret
			for _, secret := range rc2 {
				secrets = append(secrets, secret)
			}
			var writes []string
			write := func(obj client.Object, do func() error) error {
				if _, ok := obj.(*corev1.Secret); ok {
					writes = append(writes, obj.GetName())
				}
				return do()
			}
			api, scheme := pkiAPI(t, installation, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					return write(obj, func() error { return c.Create(ctx, obj, opts...) })
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					return write(obj, func() error { return c.Update(ctx, obj, opts...) })
				},
			}, secrets...)
			namespace := installation.Spec.Namespace
			serverCA := storedSecret(ctx, t, api, namespace, "fleet-controller-server-ca")
			serverCA.Data["ca.key"] = other.KeyPEM
			if err := api.Update(ctx, serverCA); err != nil {
				t.Fatal(err)
			}
			foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "fleet-agent-client-ca-signing-key"}}
			if err := api.Create(ctx, foreign); err != nil {
				t.Fatal(err)
			}
			recorder := record.NewFakeRecorder(100)
			r := &KubeNeuronReconciler{Client: api, Scheme: scheme, Recorder: recorder}
			revision, err := r.tlsRevision(ctx, installation, rc2, nil)
			if err != nil {
				t.Fatal(err)
			}
			reconcile := func(step string) *metav1.Condition {
				t.Helper()
				current := &kubeneuronv1alpha1.KubeNeuron{}
				if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, current); err != nil {
					t.Fatal(err)
				}
				writes = nil
				result, err := r.ReconcilePKI(ctx, current, now)
				if err != nil {
					t.Fatalf("%s: ReconcilePKI() error = %v", step, err)
				}
				if result.Revisions != revision || result.Rotated {
					t.Fatalf("%s: result = %+v, want the revisions of the material as it was, %+v: no workload may roll", step, result, revision)
				}
				stored := &kubeneuronv1alpha1.KubeNeuron{}
				if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, stored); err != nil {
					t.Fatal(err)
				}
				return meta.FindStatusCondition(stored.Status.Conditions, signingKeyNotMovedCondition)
			}
			events := func() []string {
				var out []string
				for {
					select {
					case event := <-recorder.Events:
						out = append(out, event)
					default:
						return out
					}
				}
			}

			mismatched := "CA Secret fleet-controller-server-ca still holds a key in ca.key, and the operator did not move it: " +
				"the key does not match the CA certificate in this Secret. " + store.serverCAReaders + " refer to this Secret, " +
				"so the kubelet of their nodes can read the key. If you still need that key, first save it somewhere no Pod refers to. " +
				"Then remove it from this Secret: " +
				`kubectl -n kube-neuron-system patch secret fleet-controller-server-ca --type=json -p '[{"op":"remove","path":"/data/ca.key"}]'`
			inTheWay := "CA Secret fleet-agent-client-ca still holds its signing key in ca.key, and the operator did not move it: " +
				"Secret fleet-agent-client-ca-signing-key already exists and does not belong to this installation. " +
				"Controller Pods refer to the CA Secret, so the kubelet of their nodes can read the key. " +
				"If you need your Secret fleet-agent-client-ca-signing-key, re-create it under another name first. " +
				"Then delete Secret fleet-agent-client-ca-signing-key. The operator moves the key at its next reconcile."
			condition := reconcile("both keys left")
			if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != "IssuerExternal" ||
				condition.Message != mismatched+"\n"+inTheWay {
				t.Fatalf("condition = %+v\nwant True, IssuerExternal, %q", condition, mismatched+"\n"+inTheWay)
			}
			if len(writes) != 0 {
				t.Fatalf("writes = %v, want none: neither key can be moved", writes)
			}
			if got, want := events(), []string{"Warning SigningKeyNotMoved " + mismatched, "Warning SigningKeyNotMoved " + inTheWay}; !slices.Equal(got, want) {
				t.Fatalf("events = %q\nwant %q: one Warning for each key left, and no other", got, want)
			}
			if condition := reconcile("again"); condition == nil || condition.Message != mismatched+"\n"+inTheWay || len(writes) != 0 {
				t.Fatalf("again: %+v, writes %v; want the same condition and no write", condition, writes)
			}
			if got := events(); len(got) != 0 {
				t.Fatalf("again: events = %q, want none: the Warnings are not repeated", got)
			}

			if err := api.Delete(ctx, foreign); err != nil {
				t.Fatal(err)
			}
			if condition := reconcile("the Secret in the way deleted"); condition == nil || condition.Message != mismatched {
				t.Fatalf("the Secret in the way deleted: condition = %+v\nwant %q", condition, mismatched)
			}
			if want := []string{"fleet-agent-client-ca-signing-key", "fleet-agent-client-ca"}; !slices.Equal(writes, want) {
				t.Fatalf("the Secret in the way deleted: writes = %v, want %v: the next reconcile moves the key", writes, want)
			}
			signing := storedSecret(ctx, t, api, namespace, "fleet-agent-client-ca-signing-key")
			if signing == nil || !metav1.IsControlledBy(signing, installation) || string(signing.Data["ca.key"]) != string(rc2[RoleClientCA].Data["ca.key"]) {
				t.Fatal("the Secret in the way deleted: fleet-agent-client-ca-signing-key must hold the key fleet-agent-client-ca held, as the installation's")
			}
			if bundle := storedSecret(ctx, t, api, namespace, "fleet-agent-client-ca"); len(bundle.Data) != 1 || bundle.Data["ca.crt"] == nil {
				t.Fatalf("the Secret in the way deleted: fleet-agent-client-ca holds %d keys, want ca.crt alone", len(bundle.Data))
			}
			if got := events(); slices.ContainsFunc(got, func(event string) bool { return strings.HasPrefix(event, "Warning ") }) {
				t.Fatalf("the Secret in the way deleted: events = %q, want no Warning", got)
			}

			remove := client.RawPatch(types.JSONPatchType, []byte(`[{"op":"remove","path":"/data/ca.key"}]`))
			if err := api.Patch(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "fleet-controller-server-ca"}}, remove); err != nil {
				t.Fatal(err)
			}
			if condition := reconcile("the key that is not the CA's removed"); condition != nil {
				t.Fatalf("the key that is not the CA's removed: condition = %+v, want it gone", condition)
			}
			if len(writes) != 0 {
				t.Fatalf("the key that is not the CA's removed: writes = %v, want none", writes)
			}
			if got := events(); len(got) != 0 {
				t.Fatalf("the key that is not the CA's removed: events = %q, want none, and no TLSCARotationRequired", got)
			}
			if bundle := storedSecret(ctx, t, api, namespace, "fleet-controller-server-ca"); len(bundle.Data) != 1 ||
				string(bundle.Data["ca.crt"]) != string(rc2[RoleServerCA].Data["ca.crt"]) {
				t.Fatal("the key that is not the CA's removed: fleet-controller-server-ca must hold its CA certificate alone")
			}
		})
	}
}

// Back to issuer Operator, SigningKeyNotMoved goes: the operator moves a key
// it finds in a CA Secret, or says that the CA has lost it.
func TestIssuerOperatorClearsSigningKeyNotMoved(t *testing.T) {
	ctx := context.Background()
	installation := operatorIssued(testKubeNeuron())
	installation.UID = "fleet-uid"
	installation.Status.Conditions = []metav1.Condition{{
		Type: signingKeyNotMovedCondition, Status: metav1.ConditionTrue, Reason: "IssuerExternal",
		Message: "CA Secret fleet-agent-client-ca still holds a key in ca.key", LastTransitionTime: metav1.Now(),
	}}
	api, scheme := pkiAPI(t, installation, interceptor.Funcs{})
	r := &KubeNeuronReconciler{Client: api, Scheme: scheme}
	current := &kubeneuronv1alpha1.KubeNeuron{}
	if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, current); err != nil {
		t.Fatal(err)
	}
	if meta.FindStatusCondition(current.Status.Conditions, signingKeyNotMovedCondition) == nil {
		t.Fatal("the condition the test starts from is not stored")
	}
	if _, err := r.ReconcilePKI(ctx, current, time.Now()); err != nil {
		t.Fatalf("ReconcilePKI() error = %v", err)
	}
	stored := &kubeneuronv1alpha1.KubeNeuron{}
	if err := api.Get(ctx, client.ObjectKey{Name: installation.Name}, stored); err != nil {
		t.Fatal(err)
	}
	if condition := meta.FindStatusCondition(stored.Status.Conditions, signingKeyNotMovedCondition); condition != nil {
		t.Fatalf("issuer Operator: %+v, want the condition gone", condition)
	}
}

// sameData reports whether two Secrets, either of which may be missing, hold
// the same data.
func sameData(a, b *corev1.Secret) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.Data) != len(b.Data) {
		return false
	}
	for key, value := range a.Data {
		if string(b.Data[key]) != string(value) {
			return false
		}
	}
	return true
}
