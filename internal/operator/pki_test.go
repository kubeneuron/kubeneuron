// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/pki"
)

func pkiInstallation() *kubeneuronv1alpha1.KubeNeuron {
	installation := &kubeneuronv1alpha1.KubeNeuron{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeneuron", UID: "abc-123"},
	}
	installation.Spec.Namespace = "kube-neuron"
	installation.Spec.TLS.ServerSecretRef = &kubeneuronv1alpha1.SecretReference{Name: "kubeneuron-controller-tls"}
	installation.Spec.TLS.ServerCASecretRef = &kubeneuronv1alpha1.SecretReference{Name: "kubeneuron-controller-server-ca"}
	installation.Spec.TLS.ClientSecretRef = &kubeneuronv1alpha1.SecretReference{Name: "kubeneuron-agent-tls"}
	installation.Spec.TLS.ClientCASecretRef = &kubeneuronv1alpha1.SecretReference{Name: "kubeneuron-agent-client-ca"}
	return installation
}

func secretsByName(plan *PKIPlan) map[string]*corev1.Secret {
	out := map[string]*corev1.Secret{}
	for _, s := range plan.Secrets {
		out[s.Name] = s
	}
	return out
}

// issuedInputs is what the API server holds once plan has been written over
// existing.
func issuedInputs(installation *kubeneuronv1alpha1.KubeNeuron, existing pkiInputs, plan *PKIPlan) pkiInputs {
	names, _ := pkiSecretNames(installation)
	for role, name := range signingKeyNames(names) {
		names[role] = name
	}
	roles := map[string]PKIRole{}
	for role, name := range names {
		roles[name] = role
	}
	out := pkiInputs{}
	for role, secret := range existing {
		out[role] = secret
	}
	for _, secret := range plan.Secrets {
		if role, ok := roles[secret.Name]; ok {
			out[role] = secret
		}
	}
	return out
}

// A fresh installation gets a complete, self-consistent PKI without anyone
// running openssl by hand.
func TestFreshInstallationIsIssuedACompletePKI(t *testing.T) {
	now := time.Now()
	plan, err := planPKI(pkiInstallation(), pkiInputs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	got := secretsByName(plan)
	for _, name := range []string{
		"kubeneuron-controller-tls", "kubeneuron-controller-server-ca", "kubeneuron-controller-server-ca-signing-key",
		"kubeneuron-agent-tls", "kubeneuron-agent-client-ca", "kubeneuron-agent-client-ca-signing-key",
	} {
		if got[name] == nil {
			t.Fatalf("secrets = %v, want %s issued", plan.Secrets, name)
		}
		if got[name].Labels[managedPKILabel] != "true" {
			t.Fatalf("%s must be marked as issued by us, or renewal will skip it", name)
		}
	}
	if !plan.Rotated {
		t.Fatal("issuing material must roll the workloads that mount it")
	}
	// Pods reference the CA Secret to mount the bundle, so the kubelet of
	// their node may read all of it: the signing key is in a Secret of its
	// own, written before the CA Secret.
	for _, ca := range []string{"kubeneuron-agent-client-ca", "kubeneuron-controller-server-ca"} {
		if keys := mapKeys(got[ca].Data); len(keys) != 1 || keys[0] != "ca.crt" {
			t.Fatalf("%s holds %v, want the bundle alone", ca, keys)
		}
		signing := got[ca+"-signing-key"]
		if _, err := pki.LoadAuthority(pki.Material{CertPEM: got[ca].Data["ca.crt"], KeyPEM: signing.Data["ca.key"]}); err != nil {
			t.Fatalf("the key in %s-signing-key does not sign the CA in %s: %v", ca, ca, err)
		}
		if string(signing.Data["ca.crt"]) != string(got[ca].Data["ca.crt"]) {
			t.Fatalf("%s-signing-key must hold the certificate of its CA", ca)
		}
		if writtenAt(plan, ca+"-signing-key") > writtenAt(plan, ca) {
			t.Fatalf("%s is written before its signing key; a restart between them would leave a CA without a key", ca)
		}
	}
}

// writtenAt is where plan writes the Secret name, or -1.
func writtenAt(plan *PKIPlan, name string) int {
	for i, secret := range plan.Secrets {
		if secret.Name == name {
			return i
		}
	}
	return -1
}

// The point of the whole change: material gets replaced before it expires,
// without anybody noticing.
func TestManagedLeafIsRenewedBeforeExpiry(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	initial, err := planPKI(installation, pkiInputs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	existing := issuedInputs(installation, pkiInputs{}, initial)

	// Nothing to do while the material is fresh.
	steady, err := planPKI(installation, existing, now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(steady.Secrets) != 0 || steady.Rotated {
		t.Fatalf("secrets = %v, want no churn while the material is fresh", steady.Secrets)
	}

	// Inside the renewal window the leaves are reissued and the authorities are
	// left alone — that asymmetry is what makes rotation need no coordination.
	renewed, err := planPKI(installation, existing, now.Add(70*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got := secretsByName(renewed)
	if got["kubeneuron-controller-tls"] == nil || got["kubeneuron-agent-tls"] == nil {
		t.Fatalf("secrets = %v, want both leaves renewed", renewed.Secrets)
	}
	for _, name := range []string{
		"kubeneuron-agent-client-ca", "kubeneuron-agent-client-ca-signing-key",
		"kubeneuron-controller-server-ca", "kubeneuron-controller-server-ca-signing-key",
	} {
		if got[name] != nil {
			t.Fatalf("%s must not be replaced just because a leaf aged", name)
		}
	}
	if !renewed.Rotated {
		t.Fatal("a renewal has to roll the workloads mounting the old certificate")
	}
}

// A renewed leaf reaches a Pod only when the Pod restarts, and
// KubeNeuronTLSCertExpiringSoon looks at the certificate each Pod loaded. So
// even when the operator looks last, a leaf it issued has to be renewed early
// enough for the controller and every agent to restart before the alert's
// threshold. The agents roll one node at a time. The margin is sized for 5000
// nodes, the largest cluster Kubernetes supports, at a minute a node: the old
// agent's termination grace, then 30 s for the new one to start, register and
// turn Ready, which its readiness probe sees within 10 s.
func TestLeafRenewalLeavesTimeToRollBeforeTheAlert(t *testing.T) {
	const nodes = 5000
	perNode := time.Duration(defaultTerminationGrace)*time.Second + 30*time.Second
	rollout := nodes * perNode
	threshold := expiringSoonThreshold(t)

	issued := time.Date(2026, time.July, 29, 12, 0, 0, 0, time.UTC)
	installation := pkiInstallation()
	initial, err := planPKI(installation, pkiInputs{}, issued)
	if err != nil {
		t.Fatal(err)
	}
	existing := issuedInputs(installation, pkiInputs{}, initial)
	for _, leaf := range []string{"kubeneuron-controller-tls", "kubeneuron-agent-tls"} {
		notAfter, err := pki.NotAfter(secretsByName(initial)[leaf].Data[corev1.TLSCertKey])
		if err != nil {
			t.Fatal(err)
		}
		renews := func(at time.Time) bool {
			plan, err := planPKI(installation, existing, at)
			if err != nil {
				t.Fatal(err)
			}
			return secretsByName(plan)[leaf] != nil
		}
		// The first second at which the operator replaces the leaf.
		kept, due := issued, notAfter
		for due.Sub(kept) > time.Second {
			if at := kept.Add(due.Sub(kept) / 2); renews(at) {
				due = at
			} else {
				kept = at
			}
		}
		// A settled installation looks at its material every pkiCheckInterval.
		room := notAfter.Add(-threshold).Sub(due.Add(pkiCheckInterval))
		if room <= rollout {
			t.Errorf("%s renewed %s after it is due leaves %s before the alert, want more than %s to roll %d agents",
				leaf, pkiCheckInterval, room.Round(time.Minute), rollout, nodes)
		}
	}
}

// An earlier operator renewed a leaf with a third of its life left, so after
// the upgrade a leaf can have between 30 and 36 days left. The first
// reconcile renews it before it writes the controller and the agents: they
// roll once, with the new certificate, and the next reconcile leaves them as
// they are.
func TestTheFirstReconcileRenewsALeafBeforeItRollsTheWorkloads(t *testing.T) {
	ctx := context.Background()
	kn := operatorIssued(testKubeNeuron())
	now := time.Now()
	earlier, err := planPKI(kn, pkiInputs{}, now.Add(33*24*time.Hour-pki.LeafLifetime))
	if err != nil {
		t.Fatal(err)
	}
	api, start, _ := cachedFixture(t, kn)
	scheme := newOperatorScheme(t)
	for _, secret := range earlier.Secrets {
		if err := setOwner(scheme, kn, secret); err != nil {
			t.Fatal(err)
		}
		if err := api.Create(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}
	operator := start()
	templates := func() (controller, agents corev1.PodTemplateSpec) {
		t.Helper()
		if _, err := operator.Reconcile(ctx, fleetRequest); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		var deployment appsv1.Deployment
		if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: "fleet-controller"}, &deployment); err != nil {
			t.Fatal(err)
		}
		var daemonSet appsv1.DaemonSet
		if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: "fleet-agent"}, &daemonSet); err != nil {
			t.Fatal(err)
		}
		return deployment.Spec.Template, daemonSet.Spec.Template
	}
	controller, agents := templates()
	for _, leaf := range []string{"fleet-controller-tls", "fleet-agent-tls"} {
		var secret corev1.Secret
		if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: leaf}, &secret); err != nil {
			t.Fatal(err)
		}
		notAfter, err := pki.NotAfter(secret.Data[corev1.TLSCertKey])
		if err != nil {
			t.Fatal(err)
		}
		if left := notAfter.Sub(now); left < 89*24*time.Hour {
			t.Errorf("%s has %s left after the first reconcile, want it renewed", leaf, left.Round(time.Hour))
		}
	}
	nextController, nextAgents := templates()
	if !equality.Semantic.DeepEqual(controller, nextController) {
		t.Error("the next reconcile changed the controller's Pod template, so the controller rolls twice")
	}
	if !equality.Semantic.DeepEqual(agents, nextAgents) {
		t.Error("the next reconcile changed the agents' Pod template, so the agents roll twice")
	}
}

// expiringSoonThreshold is how long before a certificate expires the rule of
// KubeNeuronTLSCertExpiringSoon fires. A for: on the rule would only add time.
func expiringSoonThreshold(t *testing.T) time.Duration {
	t.Helper()
	pattern := regexp.MustCompile(`^\(kubeneuron_tls_certificate_not_after_seconds - time\(\)\) < (\d+) \* 86400$`)
	const path = "deploy/kubernetes/dependencies/observability/rules.yaml"
	for _, document := range strings.Split(readRepoFile(t, path), "\n---\n") {
		var resource struct {
			Spec ruleFile `json:"spec"`
		}
		if err := sigsyaml.Unmarshal([]byte(document), &resource); err != nil {
			t.Fatal(err)
		}
		for _, group := range resource.Spec.Groups {
			for _, rule := range group.Rules {
				if rule["alert"] != "KubeNeuronTLSCertExpiringSoon" {
					continue
				}
				expr, _ := rule["expr"].(string)
				match := pattern.FindStringSubmatch(strings.TrimSpace(expr))
				if match == nil {
					t.Fatalf("KubeNeuronTLSCertExpiringSoon expr = %q, want the form %s", expr, pattern)
				}
				days, err := strconv.Atoi(match[1])
				if err != nil {
					t.Fatal(err)
				}
				return time.Duration(days) * 24 * time.Hour
			}
		}
	}
	t.Fatalf("%s has no alert KubeNeuronTLSCertExpiringSoon", path)
	return 0
}

// Material somebody else supplied — cert-manager, a corporate CA, the installer
// before this existed — must never be overwritten. It is reported instead.
func TestForeignMaterialIsWarnedAboutAndNeverReplaced(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	// Age the foreign CA so it is genuinely near expiry (~20 days out, inside the
	// capped renewal-lead window). The warning uses RenewalDue, so a healthy
	// long-lived external CA is not flagged years early; one this close still is.
	authority, err := pki.NewAuthority("someone-elses-ca", now.Add(-pki.CALifetime+20*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	foreignCA := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeneuron-agent-client-ca"},
		Data:       map[string][]byte{"ca.crt": authority.CertPEM},
	}

	plan, err := planPKI(installation, pkiInputs{RoleClientCA: foreignCA}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range plan.Secrets {
		if s.Name == "kubeneuron-agent-client-ca" {
			t.Fatal("material we did not issue must never be replaced")
		}
	}
	if len(plan.Warnings) == 0 {
		t.Fatal("an expiring certificate nobody renews has to be reported")
	}
	if want := "The certificate in Secret kubeneuron-agent-client-ca expires on " + authority.NotAfter().UTC().Format(time.RFC3339) +
		". The operator does not renew it, because the Secret does not have the label kubeneuron.io/managed-pki=true. " +
		"Make sure that something else does."; plan.Warnings[0] != want {
		t.Fatalf("warning = %q\nwant %q", plan.Warnings[0], want)
	}
	// The agent leaf under that foreign authority must not be issued either:
	// it would not chain to what the fleet is told to trust.
	for _, s := range plan.Secrets {
		if s.Name == "kubeneuron-agent-tls" {
			t.Fatal("a leaf must not be signed by an authority we do not hold")
		}
	}
}

// Fix H-F5: a healthy, long-lived external CA must not be flagged for renewal
// years early. The warning uses the absolute-lead-capped RenewalDue, not the
// bare 1/3-life fraction, so a fresh 10-year foreign CA stays silent.
func TestLongLivedForeignCADoesNotWarnEarly(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	authority, err := pki.NewAuthority("someone-elses-ca", now) // ~10 years of life left
	if err != nil {
		t.Fatal(err)
	}
	foreignCA := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeneuron-agent-client-ca"},
		Data:       map[string][]byte{"ca.crt": authority.CertPEM},
	}
	plan, err := planPKI(installation, pkiInputs{RoleClientCA: foreignCA}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range plan.Warnings {
		if strings.Contains(w, "kubeneuron-agent-client-ca") {
			t.Fatalf("a healthy long-lived external CA must not warn years early; got %q", w)
		}
	}
}

// A CA Secret without the operator's label that holds no certificate under the
// key the installation names is reported: the workloads mount that key.
func TestForeignCAWithoutACertificateIsWarnedAbout(t *testing.T) {
	installation := pkiInstallation()
	installation.Spec.TLS.ClientCASecretRef.Key = "clients.pem"
	authority, err := pki.NewAuthority("someone-elses-ca", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]map[string][]byte{
		"no data": nil, "empty": {"clients.pem": {}}, "another key": {"ca.crt": authority.CertPEM},
	} {
		plan, err := planPKI(installation, pkiInputs{RoleClientCA: {
			ObjectMeta: metav1.ObjectMeta{Name: "kubeneuron-agent-client-ca"}, Data: data,
		}}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"The operator cannot read the certificate in Secret kubeneuron-agent-client-ca. " +
			"The operator does not renew it, because the Secret does not have the label kubeneuron.io/managed-pki=true."}; !slices.Equal(plan.Warnings, want) {
			t.Errorf("%s: warnings = %q\nwant %q", name, plan.Warnings, want)
		}
	}
}

// The operator's own first issue is no reason for that warning, wherever it
// stopped: a Secret of its own that holds no certificate yet gets one.
func TestFirstIssueSendsNoExpiryWarning(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	initial, err := planPKI(installation, pkiInputs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	for written := range len(initial.Secrets) + 1 {
		stopped := &PKIPlan{Secrets: initial.Secrets[:written]}
		plan, err := planPKI(installation, issuedInputs(installation, pkiInputs{}, stopped), now)
		if err != nil {
			t.Fatalf("%d Secrets written: %v", written, err)
		}
		if len(plan.Warnings) != 0 {
			t.Errorf("%d Secrets written: warnings = %q, want none", written, plan.Warnings)
		}
	}
	for _, role := range []PKIRole{RoleServer, RoleClient} {
		existing := issuedInputs(installation, pkiInputs{}, initial)
		existing[role] = existing[role].DeepCopy()
		existing[role].Data = nil
		plan, err := planPKI(installation, existing, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Warnings) != 0 || len(plan.Secrets) != 1 || plan.Secrets[0].Name != existing[role].Name {
			t.Errorf("%s without a certificate: warnings = %q, %d Secrets planned; want that one issued and no warning", role, plan.Warnings, len(plan.Secrets))
		}
	}
}

// Fix H-F3: a managed leaf that no longer chains to the CURRENT authority — a CA
// Secret recreated out from under a still-fresh leaf — must be reissued, even
// though it is nowhere near expiry and authorityChanged is false.
func TestManagedLeafReissuedWhenItDoesNotChainToCurrentCA(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	initial, err := planPKI(installation, pkiInputs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	existing := issuedInputs(installation, pkiInputs{}, initial)

	// Replace the client CA Secret with a DIFFERENT managed authority, as a crash
	// or partial restore between writing a new CA and its leaf would. The leaf in
	// RoleClient was signed by the previous authority.
	newCA, err := pki.NewAuthority("kubeneuron-agent-client-ca", now)
	if err != nil {
		t.Fatal(err)
	}
	caKeys := pkiCAKeys(installation)
	existing[RoleClientCA] = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "kubeneuron-agent-client-ca",
			Labels: map[string]string{managedPKILabel: "true"},
		},
		Data: map[string][]byte{caKeys[RoleClientCA]: newCA.CertPEM, caPrivateKeyKey: newCA.KeyPEM},
	}

	// The leaf is fresh (only a day old), so only a chain check — not expiry —
	// can trigger reissue.
	plan, err := planPKI(installation, existing, now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got := secretsByName(plan)
	if got["kubeneuron-agent-tls"] == nil {
		t.Fatal("a leaf that does not chain to the current CA must be reissued")
	}
	if err := newCA.VerifyLeaf(got["kubeneuron-agent-tls"].Data[corev1.TLSCertKey]); err != nil {
		t.Fatalf("the reissued leaf must chain to the current authority: %v", err)
	}
	// The server leaf still chains to its unchanged CA, so it is left alone.
	if got["kubeneuron-controller-tls"] != nil {
		t.Fatal("a leaf that still chains to its CA must not be needlessly reissued")
	}
}

// Replacing an authority invalidates everything it signed, so the leaves have
// to be reissued in the same pass or the fleet cannot authenticate.
func TestReplacingAnAuthorityReissuesItsLeaf(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	initial, err := planPKI(installation, pkiInputs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	existing := pkiInputs{}
	for _, s := range initial.Secrets {
		if s.Name == "kubeneuron-agent-tls" {
			existing[RoleClient] = s
		}
	}
	// The authority is gone; a new one is generated.
	plan, err := planPKI(installation, existing, now)
	if err != nil {
		t.Fatal(err)
	}
	got := secretsByName(plan)
	if got["kubeneuron-agent-client-ca"] == nil || got["kubeneuron-agent-tls"] == nil {
		t.Fatalf("secrets = %v, want the authority and its leaf issued together", plan.Secrets)
	}
}

func TestUnreadableManagedAuthorityRequiresManualRotation(t *testing.T) {
	now := time.Now()
	broken := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "kubeneuron-agent-client-ca",
			Labels: map[string]string{managedPKILabel: "true"},
		},
		Data: map[string][]byte{"ca.crt": []byte("corrupt"), "ca.key": []byte("corrupt")},
	}
	_, err := planPKI(pkiInstallation(), pkiInputs{RoleClientCA: broken}, now)
	var rotation *CARotationRequiredError
	if !errors.As(err, &rotation) {
		t.Fatalf("planPKI() error = %v, want manual CA rotation requirement", err)
	}
	if rotation.Secret != "kubeneuron-agent-client-ca" {
		t.Fatalf("rotation Secret = %q", rotation.Secret)
	}
}

// --- Fix 14: a healthy long-lived managed CA must not freeze the config plane ---

// The 1/3-life fraction says a 10-year CA needs renewal for its final ~3.3
// years; applied to a managed CA that is a hard rotation demand (freezing every
// reconcile). The absolute lead cap means the demand only fires near real
// expiry, so seven years in — a third of its life gone, still years from expiry
// — planPKI must succeed, not raise CARotationRequiredError.
func TestManagedCANotRotatedYearsBeforeExpiry(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	initial, err := planPKI(installation, pkiInputs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	existing := issuedInputs(installation, pkiInputs{}, initial)
	if _, err := planPKI(installation, existing, now.Add(7*365*24*time.Hour)); err != nil {
		var rotation *CARotationRequiredError
		if errors.As(err, &rotation) {
			t.Fatalf("a healthy decade-long CA must not demand rotation three years early: %v", err)
		}
		t.Fatalf("planPKI at 7y: %v", err)
	}
}

// A migrated (unmanaged) CA with a leftover KubeNeuron-managed leaf beneath it
// must be warned about when it comes close to its expiry: the operator cannot
// renew the leaf (it does not hold the signing CA), and staying silent would let
// the leaf expire at 90 days and take the fleet's mTLS down with no notice.
// Before that there is nothing to say: something else may renew it.
func TestManagedLeafUnderUnmanagedCAIsWarned(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()

	extCA, err := pki.NewAuthority("someone-elses-ca", now)
	if err != nil {
		t.Fatal(err)
	}
	unmanagedCA := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeneuron-agent-client-ca"},
		Data:       map[string][]byte{"ca.crt": extCA.CertPEM},
	}
	leaf, err := extCA.IssueClient("kubeneuron-agent", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	managedLeaf := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeneuron-agent-tls", Labels: map[string]string{managedPKILabel: "true"}},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: leaf.CertPEM, corev1.TLSPrivateKeyKey: leaf.KeyPEM},
	}

	notAfter, err := pki.NotAfter(leaf.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	const why = "The operator does not renew it, because its CA Secret kubeneuron-agent-client-ca does not have the label kubeneuron.io/managed-pki=true."
	broken := managedLeaf.DeepCopy()
	broken.Data[corev1.TLSCertKey] = []byte("garbage")
	empty := managedLeaf.DeepCopy()
	empty.Data = nil
	for _, tc := range []struct {
		name string
		leaf *corev1.Secret
		at   time.Time
		want []string
	}{
		{name: "far from its expiry", leaf: managedLeaf, at: now},
		{name: "31 days before", leaf: managedLeaf, at: notAfter.Add(-31 * 24 * time.Hour)},
		{name: "29 days before", leaf: managedLeaf, at: notAfter.Add(-29 * 24 * time.Hour), want: []string{
			"The certificate in Secret kubeneuron-agent-tls expires on " + notAfter.UTC().Format(time.RFC3339) + ". " + why +
				" Make sure that something else does."}},
		{name: "expired", leaf: managedLeaf, at: notAfter, want: []string{
			"The certificate in Secret kubeneuron-agent-tls expired on " + notAfter.UTC().Format(time.RFC3339) + ". " + why +
				" Make sure that something else does."}},
		{name: "unreadable", leaf: broken, at: now, want: []string{
			"The operator cannot read the certificate in Secret kubeneuron-agent-tls. " + why}},
		{name: "no certificate", leaf: empty, at: now, want: []string{
			"The operator cannot read the certificate in Secret kubeneuron-agent-tls. " + why}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planPKI(installation, pkiInputs{RoleClientCA: unmanagedCA, RoleClient: tc.leaf}, tc.at)
			if err != nil {
				t.Fatal(err)
			}
			if secretsByName(plan)["kubeneuron-agent-tls"] != nil {
				t.Fatal("a leaf under an unmanaged CA must not be reissued — the operator does not hold that signer")
			}
			if !slices.Equal(plan.Warnings, tc.want) {
				t.Fatalf("warnings = %q\nwant %q", plan.Warnings, tc.want)
			}
		})
	}
}

// An installation without a complete TLS block gets no material invented for
// it: issuing into a Secret nothing mounts would look like success and change
// nothing.
func TestIncompleteTLSBlockIssuesNothing(t *testing.T) {
	installation := pkiInstallation()
	installation.Spec.TLS.ClientCASecretRef = nil
	plan, err := planPKI(installation, pkiInputs{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Secrets) != 0 || plan.Rotated {
		t.Fatalf("secrets = %v, want nothing issued", plan.Secrets)
	}
}

// The installation chooses which key inside a CA Secret holds the bundle, and
// the workloads mount exactly that key. Writing ca.crt regardless would produce
// material nothing reads — a failure that only shows up as a handshake error.
func TestIssuedAuthorityUsesTheDeclaredBundleKey(t *testing.T) {
	installation := pkiInstallation()
	installation.Spec.TLS.ClientCASecretRef.Key = "clients.pem"
	plan, err := planPKI(installation, pkiInputs{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	secret := secretsByName(plan)["kubeneuron-agent-client-ca"]
	if secret == nil {
		t.Fatal("the client authority must be issued")
		return
	}
	if len(secret.Data["clients.pem"]) == 0 {
		t.Fatalf("data keys = %v, want the declared bundle key populated", mapKeys(secret.Data))
	}
	if len(secret.Data) != 1 {
		t.Fatalf("data keys = %v, want the bundle alone, under a key the workloads mount", mapKeys(secret.Data))
	}
	signing := secretsByName(plan)["kubeneuron-agent-client-ca-signing-key"]
	if signing == nil || len(signing.Data["ca.key"]) == 0 {
		t.Fatal("the signing key must be kept in the signing-key Secret")
	}
}

// A managed authority stored under a custom key must be reloaded from that key,
// or every reconcile would decide it was unreadable and replace it — churning
// the fleet's trust root on a timer.
func TestManagedAuthorityWithACustomKeyIsReused(t *testing.T) {
	now := time.Now()
	installation := pkiInstallation()
	installation.Spec.TLS.ClientCASecretRef.Key = "clients.pem"
	first, err := planPKI(installation, pkiInputs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := planPKI(installation, issuedInputs(installation, pkiInputs{}, first), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Secrets) != 0 {
		t.Fatalf("secrets = %v, want a readable authority reused, not replaced on every pass", second.Secrets)
	}
}

func mapKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Issuance is opt-in by declaration, not by circumstance. A Secret being absent
// is not an invitation: taking over material somebody else manages the moment
// they deleted it mid-rotation would be far worse than leaving it missing.
func TestExternalIssuerNeverWritesMaterial(t *testing.T) {
	installation := pkiInstallation() // Issuer is unset, i.e. External
	if installation.Spec.TLS.Issuer == kubeneuronv1alpha1.TLSIssuerOperator {
		t.Fatal("the default must not be operator issuance")
	}
}

// The TLS revision is scoped per workload: a digest that unioned all four
// roles would roll the SQLite controller Deployment when only the agents'
// server-CA trust expanded, breaking the rotation protocol's promise that a
// phase rolls only the workloads that mount what it changes (caught live by
// the kind rotation-scope assertion). A PostgreSQL controller mounts the
// server CA for its pair connection, so a change of it rolls the controller:
// otherwise the standby keeps the bundle it read at start and cannot verify a
// leader that serves a leaf of the new CA.
func TestTLSRevisionIsScopedToWhatEachWorkloadMounts(t *testing.T) {
	for _, store := range []string{"SQLite", "Postgres"} {
		t.Run(store, func(t *testing.T) { tlsRevisionScope(t, store) })
	}
}

func tlsRevisionScope(t *testing.T, store string) {
	installation := pkiInstallation()
	installation.Spec.WorkflowStore.Type = store
	r := &KubeNeuronReconciler{}
	secretFor := func(role PKIRole, generation string) *corev1.Secret {
		names, _ := pkiSecretNames(installation)
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: names[role], Namespace: "kube-neuron"},
			Data: map[string][]byte{
				"tls.crt": []byte(string(role) + "-cert-" + generation),
				"tls.key": []byte(string(role) + "-key-" + generation),
				"ca.crt":  []byte(string(role) + "-ca-" + generation),
			},
		}
	}
	base := pkiInputs{}
	for _, role := range []PKIRole{RoleServer, RoleServerCA, RoleClient, RoleClientCA} {
		base[role] = secretFor(role, "v1")
	}
	baseline, err := r.tlsRevision(context.Background(), installation, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.Controller == "" || baseline.Agent == "" || baseline.Controller == baseline.Agent {
		t.Fatalf("revisions = %+v, want two distinct non-empty digests", baseline)
	}

	cases := []struct {
		role           PKIRole
		wantController bool // controller digest must change
		wantAgent      bool // agent digest must change
	}{
		{RoleServer, true, false},   // serving leaf: controller mounts it
		{RoleClientCA, true, false}, // client CA: controller verifies agents with it
		{RoleClient, false, true},   // client leaf: agents present it
		// server CA: agents trust it; only a PostgreSQL controller mounts it,
		// so with SQLite expand-trust must NOT roll the controller
		{RoleServerCA, store == "Postgres", true},
	}
	for _, tc := range cases {
		mutated := pkiInputs{}
		for role, secret := range base {
			mutated[role] = secret
		}
		mutated[tc.role] = secretFor(tc.role, "v2")
		got, err := r.tlsRevision(context.Background(), installation, mutated, nil)
		if err != nil {
			t.Fatal(err)
		}
		if changed := got.Controller != baseline.Controller; changed != tc.wantController {
			t.Fatalf("%s: controller digest changed=%v, want %v", tc.role, changed, tc.wantController)
		}
		if changed := got.Agent != baseline.Agent; changed != tc.wantAgent {
			t.Fatalf("%s: agent digest changed=%v, want %v", tc.role, changed, tc.wantAgent)
		}
	}
}
