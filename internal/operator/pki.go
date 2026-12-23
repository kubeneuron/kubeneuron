// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/pki"
)

// managedPKILabel marks the Secrets this operator issued and may therefore
// replace.
//
// Its absence is what protects material the operator did not create. A Secret
// filled in by cert-manager, by an organisation's own CA, or by the installer
// before this feature existed is never overwritten — it is only watched, and
// its impending expiry is reported. Renewal has to be opt-in by provenance,
// because silently replacing somebody else's certificate would be worse than
// letting it expire with warning.
const managedPKILabel = "kubeneuron.io/managed-pki"

// PKIRole names one of the four pieces of material an installation needs.
type PKIRole string

const (
	// RoleServer is the controller's serving certificate, and RoleServerCA the
	// authority agents verify it with.
	RoleServer   PKIRole = "controller-tls"
	RoleServerCA PKIRole = "controller-server-ca"
	// RoleClient is the agent fleet's client certificate, and RoleClientCA the
	// authority the controller verifies it with.
	RoleClient   PKIRole = "agent-tls"
	RoleClientCA PKIRole = "agent-client-ca"
	// RoleServerCASigningKey and RoleClientCASigningKey hold the signing keys
	// of the two authorities, beside their certificates. No workload
	// references them.
	RoleServerCASigningKey PKIRole = "controller-server-ca-signing-key"
	RoleClientCASigningKey PKIRole = "agent-client-ca-signing-key"
)

// signingKeyRoles pairs each authority with the Secret of its signing key.
var signingKeyRoles = map[PKIRole]PKIRole{
	RoleServerCA: RoleServerCASigningKey,
	RoleClientCA: RoleClientCASigningKey,
}

// signingKeySuffix names the Secret of an authority's signing key after the
// authority's own Secret: "<CA Secret>-signing-key".
//
// The key is not in the CA Secret, because agent and controller Pods
// reference that one to mount the bundle, and the node authorizer lets the
// kubelet of every node that runs such a Pod read the whole Secret. With the
// key, the kubelet of any agent node could sign a certificate the fleet
// trusts.
const signingKeySuffix = "-signing-key"

// signingKeyNames are the Secrets of the signing keys of the CAs in names.
func signingKeyNames(names map[PKIRole]string) map[PKIRole]string {
	out := make(map[PKIRole]string, len(signingKeyRoles))
	for ca, role := range signingKeyRoles {
		out[role] = names[ca] + signingKeySuffix
	}
	return out
}

// PKIPlan is what the operator should do about an installation's TLS material.
type PKIPlan struct {
	// Secrets are the objects to create or update.
	Secrets []*corev1.Secret
	// Warnings are about certificates the operator does not renew, and that are
	// close to their expiry or that it cannot read.
	Warnings []string
	// Unsigned says, per leaf Secret the operator does not manage, that the CA
	// the operator issued did not sign it, and what to do.
	Unsigned []unsignedLeaf
	// Rotated is true when any managed certificate was reissued, which the
	// caller uses to roll the workloads that mounted the old one.
	Rotated bool
}

// PKIReconcileResult describes the material the runtime must load. Revision is
// a digest of only the Secret keys mounted by workloads; it is safe to put on a
// Pod template and forces processes that cache TLS at startup to roll.
type PKIReconcileResult struct {
	Revisions TLSRevisions
	Rotated   bool
	// Unsigned names the leaf Secrets that TLSMaterialValid=False is about.
	Unsigned []string
}

// TLSRevisions carries one digest per managed workload, each hashing exactly
// the TLS Secret data THAT workload mounts. A single union digest would roll
// the controller when only the agents' trust changed (and vice versa),
// breaking the rotation protocol's scope guarantee: expanding server trust
// must roll only its consumers.
type TLSRevisions struct {
	// Controller covers the serving leaf, the client CA it verifies agents
	// against, and the optional public serving secret.
	Controller string
	// Agent covers the client leaf and the server CA the agents trust.
	Agent string
}

// CARotationRequiredError keeps CA replacement explicit. Replacing a trust
// root in place creates a mixed fleet that cannot mutually authenticate, so
// the operator stops instead and says what to do.
type CARotationRequiredError struct {
	Secret string
	Reason string
	// Advice is what to do about it. Without one, the condition points at
	// "Issuing new CAs" in docs/operations.md.
	Advice string
}

func (e *CARotationRequiredError) Error() string {
	message := fmt.Sprintf("managed CA Secret %s requires manual rotation: %s", e.Secret, e.Reason)
	if e.Advice != "" {
		message += ". " + e.Advice
	}
	return message
}

// signingKeyLost is the error for a managed CA whose signing key the operator
// cannot find: it does not make a new CA in its place, which would cut off
// every agent that trusts the old one.
func signingKeyLost(bundle, reason string) *CARotationRequiredError {
	signing := bundle + signingKeySuffix
	return &CARotationRequiredError{
		Secret: bundle,
		Reason: reason,
		Advice: "Nothing else in this installation converges until the key is back or new CAs are issued. " +
			"The controller and agents keep working on their current certificates until those expire. " +
			fmt.Sprintf("If you have a copy of Secret %s, restore it; ", signing) +
			`otherwise issue new CAs as docs/operations.md describes in "Issuing new CAs".`,
	}
}

// caUnreadable is the error for a CA Secret the operator issued whose
// certificate it cannot read. The controller and the agents read that
// certificate once, when they start.
func caUnreadable(bundle string) *CARotationRequiredError {
	return &CARotationRequiredError{
		Secret: bundle,
		Reason: "the CA certificate in this Secret cannot be read",
		Advice: "Nothing else in this installation converges until it can be read again or new CAs are issued. " +
			"Pods that are already running keep working; a Pod that restarts may not start or connect until the Secret can be read again. " +
			fmt.Sprintf("If you have a copy of Secret %s, restore it; ", bundle) +
			`otherwise see "Issuing new CAs" in docs/operations.md, which also says when the operator can restore this Secret by itself.`,
	}
}

// caExpiring is the error for a CA the operator issued that is close to its
// expiry or past it. The operator does not replace it in place: until the new
// CA reaches them, agents could not report to the controller.
func caExpiring(bundle string, notAfter, now time.Time) *CARotationRequiredError {
	reason := "the CA certificate expires on " + notAfter.UTC().Format(time.DateOnly)
	if !now.Before(notAfter) {
		reason = "the CA certificate expired on " + notAfter.UTC().Format(time.DateOnly)
	}
	return &CARotationRequiredError{
		Secret: bundle,
		Reason: reason,
		Advice: "Nothing else in this installation converges until new CAs are issued. " +
			"The operator does not replace a CA by itself, because agents cannot report to the controller while the new one rolls out. " +
			`Issue new CAs as docs/operations.md describes in "Issuing new CAs".`,
	}
}

// pkiInputs is the existing material, keyed by role. A missing entry means the
// Secret does not exist yet.
type pkiInputs map[PKIRole]*corev1.Secret

// ReconcilePKI issues and renews an installation's TLS material.
//
// It returns the revision the caller stamps on workloads mounting this material.
// A pod holding TLS in memory does not notice a Secret update underneath it.
func (r *KubeNeuronReconciler) ReconcilePKI(
	ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, now time.Time,
) (PKIReconcileResult, error) {
	names, complete := pkiSecretNames(installation)
	if !complete {
		return PKIReconcileResult{}, r.setLeavesNotSigned(ctx, installation, nil)
	}
	existing := pkiInputs{}
	if err := r.readPKISecrets(ctx, installation, names, existing); err != nil {
		return PKIReconcileResult{}, err
	}
	if installation.Spec.TLS.Issuer != kubeneuronv1alpha1.TLSIssuerOperator {
		return r.reconcileUnissuedPKI(ctx, installation, names, existing, now)
	}
	// Only an operator that issues the material reads the signing keys.
	if err := r.readPKISecrets(ctx, installation, signingKeyNames(names), existing); err != nil {
		return PKIReconcileResult{}, err
	}
	if err := r.setSigningKeysRetained(ctx, installation, nil); err != nil {
		return PKIReconcileResult{}, err
	}
	if err := r.setSigningKeyNotMoved(ctx, installation, nil); err != nil {
		return PKIReconcileResult{}, err
	}
	plan, err := planPKI(installation, existing, now)
	if err != nil {
		var rotation *CARotationRequiredError
		if errors.As(err, &rotation) {
			r.event(installation, corev1.EventTypeWarning, "TLSCARotationRequired", rotation.Error())
		}
		return PKIReconcileResult{}, err
	}
	if err := r.setLeavesNotSigned(ctx, installation, plan.Unsigned); err != nil {
		return PKIReconcileResult{}, err
	}
	r.sendExpiryWarnings(installation, plan.Warnings, now)
	for _, wanted := range plan.Secrets {
		if err := r.ensurePKISecret(ctx, installation, wanted); err != nil {
			return PKIReconcileResult{}, err
		}
	}
	if plan.Rotated {
		r.event(installation, corev1.EventTypeNormal, "TLSMaterialIssued",
			"TLS material issued or renewed; rolling the workloads that mount it")
	}
	revision, err := r.tlsRevision(ctx, installation, existing, plan.Secrets)
	if err != nil {
		return PKIReconcileResult{}, err
	}
	result := PKIReconcileResult{Revisions: revision, Rotated: plan.Rotated}
	for _, leaf := range plan.Unsigned {
		result.Unsigned = append(result.Unsigned, leaf.Secret)
	}
	return result, nil
}

// expiryWarningEvery is how long the operator does not repeat a
// TLSMaterialExpiring Event that says the same. It is below the hour for which
// an API server keeps an Event by default, so kubectl get events shows the
// warning for as long as it holds.
const expiryWarningEvery = 50 * time.Minute

// maxExpiryWarnings bounds the sent warnings the operator remembers. An
// installation has at most four at a time.
const maxExpiryWarnings = 1024

// expiryWarning is one warning about one installation. The message names the
// Secret and the date, so a renewed certificate that comes close to its expiry
// is a new warning.
type expiryWarning struct {
	installation types.UID
	message      string
}

// sendExpiryWarnings sends each warning as a TLSMaterialExpiring Event, at most
// once in expiryWarningEvery. The reconcile runs every few minutes, and the
// client library limits the Events of one object, whatever their reason: a
// warning in each pass could keep back the others. It limits no other Event.
func (r *KubeNeuronReconciler) sendExpiryWarnings(installation *kubeneuronv1alpha1.KubeNeuron, warnings []string, now time.Time) {
	for _, message := range warnings {
		if r.expiryWarningDue(expiryWarning{installation: installation.UID, message: message}, now) {
			r.event(installation, corev1.EventTypeWarning, "TLSMaterialExpiring", message)
		}
	}
}

// expiryWarningDue reports whether warning is to be sent now, and remembers it
// if so. When there is no room it forgets the oldest one, which is then sent
// again early: a warning is never kept back for lack of room.
func (r *KubeNeuronReconciler) expiryWarningDue(warning expiryWarning, now time.Time) bool {
	r.expiryWarningsMu.Lock()
	defer r.expiryWarningsMu.Unlock()
	// Before zero, the clock was set back since.
	if since := now.Sub(r.expiryWarnings[warning]); since >= 0 && since < expiryWarningEvery {
		return false
	}
	maps.DeleteFunc(r.expiryWarnings, func(_ expiryWarning, sent time.Time) bool {
		return now.Sub(sent) >= expiryWarningEvery
	})
	if len(r.expiryWarnings) >= maxExpiryWarnings {
		var oldest expiryWarning
		var at time.Time
		for other, sent := range r.expiryWarnings {
			if at.IsZero() || sent.Before(at) {
				oldest, at = other, sent
			}
		}
		delete(r.expiryWarnings, oldest)
	}
	if r.expiryWarnings == nil {
		r.expiryWarnings = map[expiryWarning]time.Time{}
	}
	r.expiryWarnings[warning] = now
	return true
}

// readPKISecrets reads the Secrets in names into existing. A Secret that does
// not exist is left out.
func (r *KubeNeuronReconciler) readPKISecrets(
	ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, names map[PKIRole]string, existing pkiInputs,
) error {
	for role, name := range names {
		secret := &corev1.Secret{}
		err := r.Get(ctx, client.ObjectKey{Namespace: installation.Spec.Namespace, Name: name}, secret)
		switch {
		case err == nil:
			existing[role] = secret
		case apierrors.IsNotFound(err):
			// Absent: issue it, if the operator issues this material.
		default:
			return fmt.Errorf("reading TLS secret %s: %w", name, err)
		}
	}
	return nil
}

// reconcileUnissuedPKI is ReconcilePKI for material someone else owns: it
// reports what is aging, and writes only to move a signing key out of a CA
// Secret the operator issued.
func (r *KubeNeuronReconciler) reconcileUnissuedPKI(
	ctx context.Context,
	installation *kubeneuronv1alpha1.KubeNeuron,
	names map[PKIRole]string,
	existing pkiInputs,
	now time.Time,
) (PKIReconcileResult, error) {
	unmoved, err := r.moveLegacySigningKeys(ctx, installation, names, existing)
	if err != nil {
		return PKIReconcileResult{}, err
	}
	if err := r.setSigningKeyNotMoved(ctx, installation, unmoved); err != nil {
		return PKIReconcileResult{}, err
	}
	// Whether someone else's CA signed someone else's leaf is not the
	// operator's to judge.
	if err := r.setLeavesNotSigned(ctx, installation, nil); err != nil {
		return PKIReconcileResult{}, err
	}
	retained, err := r.retainedSigningKeys(ctx, installation, names)
	if err != nil {
		return PKIReconcileResult{}, err
	}
	if err := r.setSigningKeysRetained(ctx, installation, retained); err != nil {
		return PKIReconcileResult{}, err
	}
	// A CA the operator issued before the switch to External is reported like
	// any other: it must not stop the reconcile, as it does while the operator
	// issues the material.
	r.sendExpiryWarnings(installation, planUnissued(installation, existing, now).Warnings, now)
	revision, err := r.tlsRevision(ctx, installation, existing, nil)
	if err != nil {
		return PKIReconcileResult{}, err
	}
	return PKIReconcileResult{Revisions: revision}, nil
}

// moveLegacySigningKeys moves the signing key of a CA the operator issued out
// of its CA Secret, where v1.0.0-rc.2 and earlier kept it, although the
// installation has since switched to issuer External: Pods still refer to
// that Secret, so the kubelet of every node that runs one could read the key.
// It moves only a key that matches the first certificate of a CA Secret the
// operator labelled and this installation controls, in the two writes issuer
// Operator makes, and leaves the rest of that Secret as it is. Only while it
// moves a key does it read a signing-key Secret in full. It returns what to do
// about each key it left in such a CA Secret.
func (r *KubeNeuronReconciler) moveLegacySigningKeys(
	ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, names map[PKIRole]string, existing pkiInputs,
) ([]string, error) {
	keys := pkiCAKeys(installation)
	var unmoved []string
	for _, role := range []PKIRole{RoleServerCA, RoleClientCA} {
		secret := existing[role]
		if !isManagedPKI(secret) || !metav1.IsControlledBy(secret, installation) ||
			keys[role] == caPrivateKeyKey || len(secret.Data[caPrivateKeyKey]) == 0 {
			continue
		}
		signingName := names[role] + signingKeySuffix
		writes, err := planLegacySigningKeyMove(installation, signingName, keys[role], secret)
		switch {
		case errors.Is(err, pki.ErrKeyMismatch):
			unmoved = append(unmoved, mismatchedKeyMessage(installation, role, secret.Name))
			continue
		case err != nil:
			// The CA certificate is unreadable, which planUnissued reports.
			continue
		}
		signing := &metav1.PartialObjectMetadata{}
		signing.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
		err = r.Get(ctx, client.ObjectKeyFromObject(writes[0]), signing)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return nil, fmt.Errorf("reading the metadata of Secret %s: %w", writes[0].Name, err)
		case !metav1.IsControlledBy(signing, installation):
			// Not the installation's: there is nowhere to move the key.
			unmoved = append(unmoved, foreignSigningKeyMessage(installation, role, secret.Name, signingName))
			continue
		}
		for _, wanted := range writes {
			if err := r.ensurePKISecret(ctx, installation, wanted); err != nil {
				return nil, err
			}
		}
		existing[role] = writes[1]
	}
	return unmoved, nil
}

// planLegacySigningKeyMove is what moving the signing key out of a CA Secret
// writes, in order: the signing-key Secret, then the CA Secret without the
// key. It fails with pki.ErrKeyMismatch when the key is not the one of the
// first certificate in the CA Secret.
func planLegacySigningKeyMove(
	installation *kubeneuronv1alpha1.KubeNeuron, signingName, certKey string, secret *corev1.Secret,
) ([]*corev1.Secret, error) {
	authority, err := pki.LoadAuthority(pki.Material{CertPEM: secret.Data[certKey], KeyPEM: secret.Data[caPrivateKeyKey]})
	if err != nil {
		return nil, err
	}
	stripped := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secret.Name, Namespace: secret.Namespace, Labels: copyStringMap(secret.Labels)},
		Type:       secret.Type,
		Data:       make(map[string][]byte, len(secret.Data)),
	}
	for key, value := range secret.Data {
		if key != caPrivateKeyKey {
			stripped.Data[key] = value
		}
	}
	return []*corev1.Secret{signingKeySecret(installation, signingName, authority), stripped}, nil
}

// signingKeyNotMovedCondition says that a CA Secret the operator issued for an
// installation that has since switched to issuer External still holds a key
// in ca.key, which the operator did not move: the kubelet of each node that
// runs a Pod referring to that Secret can read the key. It does not affect
// Ready.
const signingKeyNotMovedCondition = "SigningKeyNotMoved"

// setSigningKeyNotMoved sets SigningKeyNotMoved to what to do about the keys
// left in CA Secrets, one per line, with a Warning Event for each line it did
// not hold before, and removes it when no key is left.
func (r *KubeNeuronReconciler) setSigningKeyNotMoved(
	ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, unmoved []string,
) error {
	current := meta.FindStatusCondition(installation.Status.Conditions, signingKeyNotMovedCondition)
	before := installation.DeepCopy()
	if len(unmoved) == 0 {
		if current == nil {
			return nil
		}
		meta.RemoveStatusCondition(&installation.Status.Conditions, signingKeyNotMovedCondition)
		if err := r.Status().Patch(ctx, installation, client.MergeFrom(before)); err != nil {
			return fmt.Errorf("clear condition %s: %w", signingKeyNotMovedCondition, err)
		}
		return nil
	}
	message := strings.Join(unmoved, "\n")
	if current != nil && current.Message == message && current.ObservedGeneration == installation.Generation {
		return nil
	}
	var said []string
	if current != nil {
		said = strings.Split(current.Message, "\n")
	}
	meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
		Type:               signingKeyNotMovedCondition,
		Status:             metav1.ConditionTrue,
		Reason:             "IssuerExternal",
		Message:            message,
		ObservedGeneration: installation.Generation,
	})
	if err := r.Status().Patch(ctx, installation, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("set condition %s: %w", signingKeyNotMovedCondition, err)
	}
	for _, line := range unmoved {
		if !slices.Contains(said, line) {
			r.event(installation, corev1.EventTypeWarning, signingKeyNotMovedCondition, line)
		}
	}
	return nil
}

// unsignedLeaf is a leaf Secret the operator does not manage and the CA it
// issued did not sign.
type unsignedLeaf struct {
	Secret string
	// Message says so, and what to do. It holds nothing of the certificate.
	Message string
}

// leafNotSignedReason is the reason of TLSMaterialValid=False while the
// operator issues the CAs and a leaf Secret it does not manage holds no
// certificate of theirs, for example one that cert-manager wrote, or one kept
// from before an uninstall. The operator never replaces such a Secret, and the
// agents and the controller do not accept the certificate, so nothing connects
// until somebody deletes the Secret. Unlike CARotationRequired it does not
// stop the reconcile.
const leafNotSignedReason = "LeafNotSignedByCA"

// setLeavesNotSigned sets TLSMaterialValid=False to what to do about the
// leaves, one per line, with a Warning Event for each line it did not hold
// before, and removes it when none is left. A condition of another reason is
// not its own to remove: see setTLSMaterialCondition.
func (r *KubeNeuronReconciler) setLeavesNotSigned(
	ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, leaves []unsignedLeaf,
) error {
	current := meta.FindStatusCondition(installation.Status.Conditions, tlsMaterialValidCondition)
	if current != nil && current.Reason != leafNotSignedReason {
		current = nil
	}
	before := installation.DeepCopy()
	if len(leaves) == 0 {
		if current == nil {
			return nil
		}
		meta.RemoveStatusCondition(&installation.Status.Conditions, tlsMaterialValidCondition)
		if err := r.Status().Patch(ctx, installation, client.MergeFrom(before)); err != nil {
			return fmt.Errorf("clear condition %s: %w", tlsMaterialValidCondition, err)
		}
		return nil
	}
	var lines, said []string
	for _, leaf := range leaves {
		lines = append(lines, leaf.Message)
	}
	message := strings.Join(lines, "\n")
	if current != nil {
		if current.Message == message && current.ObservedGeneration == installation.Generation {
			return nil
		}
		said = strings.Split(current.Message, "\n")
	}
	meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
		Type:               tlsMaterialValidCondition,
		Status:             metav1.ConditionFalse,
		Reason:             leafNotSignedReason,
		Message:            message,
		ObservedGeneration: installation.Generation,
	})
	if err := r.Status().Patch(ctx, installation, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("set condition %s: %w", tlsMaterialValidCondition, err)
	}
	for _, line := range lines {
		if !slices.Contains(said, line) {
			r.event(installation, corev1.EventTypeWarning, leafNotSignedReason, line)
		}
	}
	return nil
}

// checkUnmanagedLeaf adds to the plan what to do about the certificate in
// secret, which the operator does not manage, unless a CA of the bundle that
// the other side trusts signed it.
func checkUnmanagedLeaf(plan *PKIPlan, secret *corev1.Secret, name, caName string, bundle []byte, namespace string) {
	signed, err := pki.SignedBy(secret.Data[corev1.TLSCertKey], bundle)
	if signed {
		return
	}
	problem := fmt.Sprintf("The CA in Secret %s did not sign the certificate in Secret %s", caName, name)
	if err != nil {
		problem = fmt.Sprintf("Secret %s holds no readable certificate in %s", name, corev1.TLSCertKey)
	}
	plan.Unsigned = append(plan.Unsigned, unsignedLeaf{Secret: name, Message: fmt.Sprintf(
		"%s, so agents cannot connect with it. "+
			"The operator does not replace a Secret without the label %s=true. "+
			"For the operator to issue this one, delete the cert-manager Certificate that writes it, if any, "+
			"then run: kubectl -n %s delete secret %s. "+
			"To use your own CA, set spec.tls.issuer to External and name its Secrets in spec.tls.",
		problem, managedPKILabel, namespace, name)})
}

// mismatchedKeyMessage is what to do about a key in the CA Secret bundle that
// is not the key of its CA certificate.
func mismatchedKeyMessage(installation *kubeneuronv1alpha1.KubeNeuron, role PKIRole, bundle string) string {
	return fmt.Sprintf("CA Secret %s still holds a key in ca.key, and the operator did not move it: "+
		"the key does not match the CA certificate in this Secret. "+
		"%s refer to this Secret, so the kubelet of their nodes can read the key. "+
		"If you still need that key, first save it somewhere no Pod refers to. Then remove it from this Secret: "+
		`kubectl -n %s patch secret %s --type=json -p '[{"op":"remove","path":"/data/ca.key"}]'`,
		bundle, caSecretReaders(installation, role), installation.Spec.Namespace, bundle)
}

// foreignSigningKeyMessage is what to do about the signing key in the CA
// Secret bundle when a Secret the installation does not control already has
// the name of its signing-key Secret.
func foreignSigningKeyMessage(installation *kubeneuronv1alpha1.KubeNeuron, role PKIRole, bundle, signing string) string {
	return fmt.Sprintf("CA Secret %s still holds its signing key in ca.key, and the operator did not move it: "+
		"Secret %s already exists and does not belong to this installation. "+
		"%s refer to the CA Secret, so the kubelet of their nodes can read the key. "+
		"If you need your Secret %s, re-create it under another name first. "+
		"Then delete Secret %s. The operator moves the key at its next reconcile.",
		bundle, signing, caSecretReaders(installation, role), signing, signing)
}

// caSecretReaders names the Pods of the installation that refer to the CA
// Secret of role: the controller verifies agents against the client CA, and
// the agents, and with PostgreSQL each controller of the pair, verify the
// controller against the server CA.
func caSecretReaders(installation *kubeneuronv1alpha1.KubeNeuron, role PKIRole) string {
	switch {
	case role == RoleClientCA:
		return "Controller Pods"
	case installation.Spec.WorkflowStore.Type == "Postgres":
		return "Agent and controller Pods"
	default:
		return "Agent Pods"
	}
}

// signingKeysRetainedCondition says that an installation which no longer has
// the operator issue its material still has the signing keys of the CAs the
// operator issued for it. It does not affect Ready.
const signingKeysRetainedCondition = "SigningKeysRetained"

// retainedSigningKeys names the signing-key Secrets this installation owns. It
// reads their metadata alone: the API server returns no data for it, so an
// operator that does not issue the material never reads the keys.
func (r *KubeNeuronReconciler) retainedSigningKeys(
	ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, names map[PKIRole]string,
) ([]string, error) {
	signing := signingKeyNames(names)
	var retained []string
	for _, role := range []PKIRole{RoleServerCASigningKey, RoleClientCASigningKey} {
		object := &metav1.PartialObjectMetadata{}
		object.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
		err := r.Get(ctx, client.ObjectKey{Namespace: installation.Spec.Namespace, Name: signing[role]}, object)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading the metadata of Secret %s: %w", signing[role], err)
		}
		if metav1.IsControlledBy(object, installation) {
			retained = append(retained, signing[role])
		}
	}
	return retained, nil
}

// setSigningKeysRetained sets SigningKeysRetained when retained names a
// Secret, with an Event when it first does, and removes it otherwise. The
// status is written here, because the paths that call ReconcilePKI before a
// failure write status only for that failure.
func (r *KubeNeuronReconciler) setSigningKeysRetained(
	ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, retained []string,
) error {
	current := meta.FindStatusCondition(installation.Status.Conditions, signingKeysRetainedCondition)
	before := installation.DeepCopy()
	if len(retained) == 0 {
		if current == nil {
			return nil
		}
		meta.RemoveStatusCondition(&installation.Status.Conditions, signingKeysRetainedCondition)
		if err := r.Status().Patch(ctx, installation, client.MergeFrom(before)); err != nil {
			return fmt.Errorf("clear condition %s: %w", signingKeysRetainedCondition, err)
		}
		return nil
	}
	message := signingKeysRetainedMessage(installation.Spec.Namespace, retained)
	if current != nil && current.Message == message && current.ObservedGeneration == installation.Generation {
		return nil
	}
	meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
		Type:               signingKeysRetainedCondition,
		Status:             metav1.ConditionTrue,
		Reason:             "IssuerExternal",
		Message:            message,
		ObservedGeneration: installation.Generation,
	})
	if err := r.Status().Patch(ctx, installation, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("set condition %s: %w", signingKeysRetainedCondition, err)
	}
	if current == nil {
		r.event(installation, corev1.EventTypeNormal, signingKeysRetainedCondition, message)
	}
	return nil
}

func signingKeysRetainedMessage(namespace string, retained []string) string {
	if len(retained) == 1 {
		return fmt.Sprintf("spec.tls.issuer is External, so the operator no longer uses the CA signing key "+
			"it kept in Secret %s. It does not read or delete it; it is deleted with the KubeNeuron resource. "+
			"If you will not go back to issuer Operator with this CA, run: kubectl -n %s delete secret %s",
			retained[0], namespace, retained[0])
	}
	return fmt.Sprintf("spec.tls.issuer is External, so the operator no longer uses the CA signing keys "+
		"it kept in Secrets %s. It does not read or delete them; they are deleted with the KubeNeuron resource. "+
		"If you will not go back to issuer Operator with these CAs, run: kubectl -n %s delete secret %s",
		strings.Join(retained, " and "), namespace, strings.Join(retained, " "))
}

// tlsRevision hashes, PER WORKLOAD, exactly the Secret data that workload
// mounts. It includes external material as well: cert-manager updates also
// require a pod restart because Go loads these files once at process startup.
// The controller and agent digests are deliberately separate — one union
// digest would roll the SQLite controller Deployment when only the agents'
// server-CA trust expanded, which the rotation protocol (and its integration
// assertion) forbids: a phase rolls only the workloads that mount what it
// changes. A PostgreSQL controller mounts the server CA too.
func (r *KubeNeuronReconciler) tlsRevision(
	ctx context.Context,
	installation *kubeneuronv1alpha1.KubeNeuron,
	existing pkiInputs,
	wanted []*corev1.Secret,
) (TLSRevisions, error) {
	names, complete := pkiSecretNames(installation)
	if !complete {
		return TLSRevisions{}, nil
	}
	replacements := make(map[string]*corev1.Secret, len(wanted))
	for _, secret := range wanted {
		replacements[secret.Name] = secret
	}
	selectSecret := func(role PKIRole) *corev1.Secret {
		if replacement := replacements[names[role]]; replacement != nil {
			return replacement
		}
		return existing[role]
	}
	controllerHash := sha256.New()
	agentHash := sha256.New()
	// Which digest a role feeds follows the volume mounts in resources.go:
	// the controller serves with RoleServer and verifies agents against
	// RoleClientCA; the agent presents RoleClient and trusts RoleServerCA.
	hashFor := map[PKIRole]hash.Hash{
		RoleServer:   controllerHash,
		RoleClientCA: controllerHash,
		RoleClient:   agentHash,
		RoleServerCA: agentHash,
	}
	write := func(h hash.Hash, role, key string, data []byte) {
		_, _ = h.Write([]byte(role))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(key))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	caKeys := pkiCAKeys(installation)
	for _, role := range []PKIRole{RoleServer, RoleServerCA, RoleClient, RoleClientCA} {
		h := hashFor[role]
		secret := selectSecret(role)
		if secret == nil {
			write(h, string(role), "missing", nil)
			continue
		}
		if role == RoleServer || role == RoleClient {
			write(h, string(role), corev1.TLSCertKey, secret.Data[corev1.TLSCertKey])
			write(h, string(role), corev1.TLSPrivateKeyKey, secret.Data[corev1.TLSPrivateKeyKey])
			continue
		}
		write(h, string(role), caKeys[role], secret.Data[caKeys[role]])
	}
	// With a PostgreSQL store the controller also mounts the server-CA
	// bundle: the standby verifies the leader's serving certificate with it
	// on its pair connection, and reads it once at start. A change of the
	// server CA then rolls the controller as well as the agents.
	if installation.Spec.WorkflowStore.Type == "Postgres" {
		if secret := selectSecret(RoleServerCA); secret == nil {
			write(controllerHash, "pair-"+string(RoleServerCA), "missing", nil)
		} else {
			write(controllerHash, "pair-"+string(RoleServerCA), caKeys[RoleServerCA], secret.Data[caKeys[RoleServerCA]])
		}
	}
	// The public serving secret is mounted by the controller only.
	if ref := installation.Spec.TLS.PublicServerSecretRef; ref != nil && ref.Name != "" {
		secret := replacements[ref.Name]
		if secret == nil {
			secret = &corev1.Secret{}
			err := r.Get(ctx, client.ObjectKey{Namespace: installation.Spec.Namespace, Name: ref.Name}, secret)
			if apierrors.IsNotFound(err) {
				secret = nil
			} else if err != nil {
				return TLSRevisions{}, fmt.Errorf("reading public TLS secret %s: %w", ref.Name, err)
			}
		}
		if secret == nil {
			write(controllerHash, "public", "missing", nil)
		} else {
			write(controllerHash, "public", corev1.TLSCertKey, secret.Data[corev1.TLSCertKey])
			write(controllerHash, "public", corev1.TLSPrivateKeyKey, secret.Data[corev1.TLSPrivateKeyKey])
		}
	}
	return TLSRevisions{
		Controller: hex.EncodeToString(controllerHash.Sum(nil)),
		Agent:      hex.EncodeToString(agentHash.Sum(nil)),
	}, nil
}

func (r *KubeNeuronReconciler) ensurePKISecret(
	ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted *corev1.Secret,
) error {
	actual := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: wanted.Name, Namespace: wanted.Namespace}}
	_, err := r.createOrUpdate(ctx, actual, func() error {
		if err := ensureControlledBy(installation, actual, "Secret"); err != nil {
			return err
		}
		actual.Labels = copyStringMap(wanted.Labels)
		actual.Type = wanted.Type
		actual.Data = wanted.Data
		return setOwner(r.Scheme, installation, actual)
	})
	if err != nil {
		return fmt.Errorf("reconcile TLS secret %s: %w", wanted.Name, err)
	}
	return nil
}

// planPKI decides what to issue, what to renew, and what to warn about.
//
// The split by provenance is the whole design. Material this operator issued is
// renewed automatically well before it expires; material somebody else supplied
// is never touched, only reported. Before this existed nothing renewed anything
// at all, and an installation simply stopped being able to authenticate about a
// year after it was created.
func planPKI(installation *kubeneuronv1alpha1.KubeNeuron, existing pkiInputs, now time.Time) (*PKIPlan, error) {
	plan := &PKIPlan{}
	names, ok := pkiSecretNames(installation)
	if !ok {
		// Without a complete TLS block the operator does not know which Secrets
		// the workloads will mount, and guessing would issue material nothing
		// reads. Validation reports the missing references separately.
		return plan, nil
	}

	// The authority has to be settled first: leaves are only worth issuing once
	// there is a signer whose certificate the fleet already trusts.
	keys := pkiCAKeys(installation)
	serverCA, serverCAIssued, err := authorityFor(installation, existing, names, keys, RoleServerCA, plan, now)
	if err != nil {
		return nil, err
	}
	clientCA, clientCAIssued, err := authorityFor(installation, existing, names, keys, RoleClientCA, plan, now)
	if err != nil {
		return nil, err
	}

	controllerDNS := fmt.Sprintf("%s-controller.%s.svc", installation.Name, installation.Spec.Namespace)
	identity, err := url.Parse(fmt.Sprintf("spiffe://kubeneuron.io/installation/%s/agent", installation.UID))
	if err != nil {
		return nil, fmt.Errorf("operator: building agent identity: %w", err)
	}

	if serverCA != nil {
		leaf, reissued, err := leafFor(installation, existing, names, RoleServer, serverCA, serverCAIssued, plan, now, func() (pki.Material, error) {
			return serverCA.IssueServer(controllerDNS, []string{controllerDNS}, now)
		})
		if err != nil {
			return nil, err
		}
		if reissued {
			plan.Secrets = append(plan.Secrets, tlsSecret(installation, names[RoleServer], leaf))
			plan.Rotated = true
		}
	} else {
		warnLeafUnderUnmanagedCA(existing, names, RoleServer, plan, now)
	}
	if clientCA != nil {
		leaf, reissued, err := leafFor(installation, existing, names, RoleClient, clientCA, clientCAIssued, plan, now, func() (pki.Material, error) {
			return clientCA.IssueClient(installation.Name+"-agent", identity, now)
		})
		if err != nil {
			return nil, err
		}
		if reissued {
			plan.Secrets = append(plan.Secrets, tlsSecret(installation, names[RoleClient], leaf))
			plan.Rotated = true
		}
	} else {
		warnLeafUnderUnmanagedCA(existing, names, RoleClient, plan, now)
	}
	return plan, nil
}

// warnLeafUnderUnmanagedCA reports the leaf under a CA that the operator does
// not manage. authorityFor returns a nil authority for such a CA, so planPKI
// skips the leaf beneath it, whoever issued it: the operator does not hold that
// CA's signing key.
func warnLeafUnderUnmanagedCA(existing pkiInputs, names map[PKIRole]string, role PKIRole, plan *PKIPlan, now time.Time) {
	secret, present := existing[role]
	if !present {
		return
	}
	why := withoutManagedLabel
	if isManagedPKI(secret) {
		why = fmt.Sprintf("its CA Secret %s does not have the label %s=true", names[leafAuthorities[role]], managedPKILabel)
	}
	warnNotRenewed(plan, names[role], secret.Data[corev1.TLSCertKey], why, now)
}

// authorityFor loads or creates the signer for a role. A nil authority means
// somebody else owns this material and the operator must keep its hands off.
//
// The signing key of a CA the operator issued lives in a Secret of its own,
// which no Pod references. When the key is still in the CA Secret, as an
// earlier version kept it, it is moved in two writes, in this order: the
// signing-key Secret first, and only then the CA Secret without it. An operator
// stopped between the two finds the key in both and finishes the second.
func authorityFor(
	installation *kubeneuronv1alpha1.KubeNeuron,
	existing pkiInputs,
	names map[PKIRole]string,
	keys map[PKIRole]string,
	role PKIRole,
	plan *PKIPlan,
	now time.Time,
) (*pki.Authority, bool, error) {
	// The installation chooses which key inside the Secret holds the bundle, and
	// the workloads mount exactly that key. Writing a different one would
	// produce material nothing reads.
	certKey := keys[role]
	signingName := names[role] + signingKeySuffix
	secret, present := existing[role]
	signing := existing[signingKeyRoles[role]]
	if present && !isManagedPKI(secret) {
		warnNotRenewed(plan, names[role], secret.Data[certKey], withoutManagedLabel, now)
		return nil, false, nil
	}
	if !present && signing == nil {
		authority, err := pki.NewAuthority(names[role], now)
		if err != nil {
			return nil, false, err
		}
		// The key first: an operator stopped before the CA Secret is written
		// restores that from it, instead of making yet another CA.
		plan.Secrets = append(plan.Secrets,
			signingKeySecret(installation, signingName, authority),
			caSecret(installation, names[role], certKey, authority.CertificatePEM()))
		plan.Rotated = true
		return authority, true, nil
	}

	var bundle, legacyKey []byte
	if present {
		bundle = secret.Data[certKey]
		if certKey != caPrivateKeyKey {
			legacyKey = secret.Data[caPrivateKeyKey]
		}
	} else {
		// The CA Secret is gone and its signing key is not: the CA is the one
		// beside the key, which the fleet still trusts. Restore the CA Secret
		// with it rather than make a new CA that every agent would reject.
		bundle = signing.Data[signingKeyCertificateKey]
	}
	authority, err := loadAuthority(bundle, signing, legacyKey)
	switch {
	case err == nil:
	case errors.Is(err, pki.ErrKeyMismatch) && present:
		return nil, false, signingKeyLost(names[role], fmt.Sprintf(
			"its signing key is missing, or does not match the CA, in both Secret %s and Secret %s", signingName, names[role]))
	case errors.Is(err, pki.ErrKeyMismatch):
		return nil, false, signingKeyLost(names[role], fmt.Sprintf(
			"the Secret is missing, and the signing key in Secret %s does not match the CA there", signingName))
	case present:
		return nil, false, caUnreadable(names[role])
	default:
		return nil, false, signingKeyLost(names[role], fmt.Sprintf(
			"the Secret is missing, and Secret %s holds no readable CA", signingName))
	}
	// Use the absolute-lead-capped predicate, not the bare 1/3-life fraction:
	// a healthy 10-year CA has less than a third of its life left for its final
	// ~3.3 years, and demanding rotation that early turns every reconcile into a
	// hard failure that freezes the config plane. RenewalDue only fires within
	// maxRenewalLead of real expiry.
	if pki.RenewalDue(authority.CertPEM, now) {
		return nil, false, caExpiring(names[role], authority.NotAfter(), now)
	}
	if wanted := signingKeySecret(installation, signingName, authority); !sameSecret(signing, wanted) {
		plan.Secrets = append(plan.Secrets, wanted)
	}
	if !present {
		plan.Secrets = append(plan.Secrets, caSecret(installation, names[role], certKey, authority.CertificatePEM()))
	} else if _, keyInBundle := secret.Data[caPrivateKeyKey]; keyInBundle && certKey != caPrivateKeyKey {
		plan.Secrets = append(plan.Secrets, caSecret(installation, names[role], certKey, bundle))
	}
	return authority, false, nil
}

// loadAuthority loads the CA whose certificate is the first of bundle, with
// the key that matches it: the one in its signing-key Secret, or else the one
// an earlier version kept in the CA Secret. The error is pki.ErrKeyMismatch
// when the certificate is a readable CA and neither key is its own.
func loadAuthority(bundle []byte, signing *corev1.Secret, legacyKey []byte) (*pki.Authority, error) {
	var candidates [][]byte
	if signing != nil {
		candidates = append(candidates, signing.Data[caPrivateKeyKey])
	}
	if legacyKey != nil {
		candidates = append(candidates, legacyKey)
	}
	if len(candidates) == 0 {
		// Still tells an unreadable certificate from a missing key.
		candidates = append(candidates, nil)
	}
	var err error
	for _, key := range candidates {
		var authority *pki.Authority
		authority, err = pki.LoadAuthority(pki.Material{CertPEM: bundle, KeyPEM: key})
		if err == nil || !errors.Is(err, pki.ErrKeyMismatch) {
			return authority, err
		}
	}
	return nil, err
}

// planUnissued is planPKI for an installation whose material someone else
// owns: it only warns. It reads no signing key, and the label says nothing
// here: cert-manager can keep a certificate in a Secret the operator made.
func planUnissued(installation *kubeneuronv1alpha1.KubeNeuron, existing pkiInputs, now time.Time) *PKIPlan {
	plan := &PKIPlan{}
	names, ok := pkiSecretNames(installation)
	if !ok {
		return plan
	}
	keys := pkiCAKeys(installation)
	keys[RoleServer], keys[RoleClient] = corev1.TLSCertKey, corev1.TLSCertKey
	for _, role := range []PKIRole{RoleServerCA, RoleClientCA, RoleServer, RoleClient} {
		if secret, present := existing[role]; present {
			warnNotRenewed(plan, names[role], secret.Data[keys[role]], "spec.tls.issuer is External", now)
		}
	}
	return plan
}

// withoutManagedLabel is why the operator does not renew a certificate while
// it issues the material of the installation.
const withoutManagedLabel = "the Secret does not have the label " + managedPKILabel + "=true"

// warnNotRenewed warns about a certificate that the operator does not renew,
// once it is close to expiry, or when it cannot be read. Whether something else
// renews it, as cert-manager does, the operator does not know.
//
// It uses the absolute-lead-capped predicate, not the bare 1/3-life fraction:
// an externally supplied 10-year CA has less than a third of its life left for
// its final ~3.3 years, and NeedsRenewal would warn for years before it actually
// matters. RenewalDue only fires near real expiry.
func warnNotRenewed(plan *PKIPlan, name string, certPEM []byte, why string, now time.Time) {
	if len(certPEM) == 0 {
		return
	}
	notAfter, err := pki.NotAfter(certPEM)
	if err != nil {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf(
			"The operator cannot read the certificate in Secret %s. The operator does not renew it, because %s.", name, why))
		return
	}
	if !pki.RenewalDue(certPEM, now) {
		return
	}
	expires := "expires"
	if !now.Before(notAfter) {
		expires = "expired"
	}
	plan.Warnings = append(plan.Warnings, fmt.Sprintf(
		"The certificate in Secret %s %s on %s. The operator does not renew it, because %s. Make sure that something else does.",
		name, expires, notAfter.UTC().Format(time.RFC3339), why))
}

// leafAuthorities pairs each leaf with the CA the other side verifies it with.
var leafAuthorities = map[PKIRole]PKIRole{
	RoleServer: RoleServerCA,
	RoleClient: RoleClientCA,
}

// leafFor decides whether a leaf must be reissued.
func leafFor(
	installation *kubeneuronv1alpha1.KubeNeuron,
	existing pkiInputs,
	names map[PKIRole]string,
	role PKIRole,
	authority *pki.Authority,
	authorityChanged bool,
	plan *PKIPlan,
	now time.Time,
	issue func() (pki.Material, error),
) (pki.Material, bool, error) {
	secret, present := existing[role]
	if present && !isManagedPKI(secret) {
		// checkUnmanagedLeaf reports a certificate that cannot be read.
		if _, err := pki.NotAfter(secret.Data[corev1.TLSCertKey]); err == nil {
			warnNotRenewed(plan, names[role], secret.Data[corev1.TLSCertKey], withoutManagedLabel, now)
		}
		checkUnmanagedLeaf(plan, secret, names[role], names[leafAuthorities[role]], authority.CertPEM, installation.Spec.Namespace)
		return pki.Material{}, false, nil
	}
	if present && !authorityChanged && !pki.NeedsRenewal(secret.Data[corev1.TLSCertKey], now) {
		// The leaf is managed, current, and issued under the same reconcile's
		// authority — but "same reconcile" is not the same as "chains to the CA
		// the fleet trusts now". A crash between writing a new CA Secret and its
		// leaf, or a CA Secret recreated by a partial restore, can leave a
		// still-valid leaf signed by the OLD authority that authorityChanged never
		// catches. Verify provenance against the currently-loaded CA and reissue on
		// mismatch, rather than trust a leaf the controller no longer accepts.
		if authority == nil || authority.VerifyLeaf(secret.Data[corev1.TLSCertKey]) == nil {
			return pki.Material{}, false, nil
		}
	}
	material, err := issue()
	if err != nil {
		return pki.Material{}, false, err
	}
	return material, true, nil
}

func isManagedPKI(secret *corev1.Secret) bool {
	return secret != nil && secret.Labels[managedPKILabel] == "true"
}

// pkiSecretNames mirrors the names the installation's TLS block references, so
// the operator issues into exactly the Secrets the workloads mount.
func pkiSecretNames(installation *kubeneuronv1alpha1.KubeNeuron) (map[PKIRole]string, bool) {
	tls := installation.Spec.TLS
	refs := map[PKIRole]*kubeneuronv1alpha1.SecretReference{
		RoleServer:   tls.ServerSecretRef,
		RoleServerCA: tls.ServerCASecretRef,
		RoleClient:   tls.ClientSecretRef,
		RoleClientCA: tls.ClientCASecretRef,
	}
	names := make(map[PKIRole]string, len(refs))
	for role, ref := range refs {
		if ref == nil || ref.Name == "" {
			return nil, false
		}
		names[role] = ref.Name
	}
	return names, true
}

// caPrivateKeyKey holds an authority's signing key in its signing-key Secret.
// An earlier version kept it in the CA Secret, where the operator still looks
// for it, to move it.
const caPrivateKeyKey = "ca.key"

// signingKeyCertificateKey holds, beside the signing key, the certificate of
// the authority it belongs to.
const signingKeyCertificateKey = "ca.crt"

// pkiCAKeys reports which key inside each CA Secret holds the bundle.
func pkiCAKeys(installation *kubeneuronv1alpha1.KubeNeuron) map[PKIRole]string {
	return map[PKIRole]string{
		RoleServerCA: caSecretKey(installation.Spec.TLS.ServerCASecretRef),
		RoleClientCA: caSecretKey(installation.Spec.TLS.ClientCASecretRef),
	}
}

// caSecret holds the certificates of an authority, under the key the workloads
// mount, and nothing else. Agent and controller Pods reference it, and the
// node authorizer lets the kubelet of a node running one read all of it.
func caSecret(installation *kubeneuronv1alpha1.KubeNeuron, name, certKey string, bundle []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: installation.Spec.Namespace,
			Labels:    map[string]string{managedPKILabel: "true"},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{certKey: bundle},
	}
}

// signingKeySecret holds the signing key of an authority, with its certificate
// to restore the CA Secret from. No workload references it.
func signingKeySecret(installation *kubeneuronv1alpha1.KubeNeuron, name string, authority *pki.Authority) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: installation.Spec.Namespace,
			Labels:    map[string]string{managedPKILabel: "true"},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			signingKeyCertificateKey: authority.CertificatePEM(),
			caPrivateKeyKey:          authority.KeyPEM,
		},
	}
}

// sameSecret reports whether actual already holds what writing wanted would
// leave in it.
func sameSecret(actual, wanted *corev1.Secret) bool {
	if actual == nil || !isManagedPKI(actual) || actual.Type != wanted.Type || len(actual.Data) != len(wanted.Data) {
		return false
	}
	for key, value := range wanted.Data {
		if got, ok := actual.Data[key]; !ok || !bytes.Equal(got, value) {
			return false
		}
	}
	return true
}

func tlsSecret(installation *kubeneuronv1alpha1.KubeNeuron, name string, material pki.Material) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: installation.Spec.Namespace,
			Labels:    map[string]string{managedPKILabel: "true"},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       material.CertPEM,
			corev1.TLSPrivateKeyKey: material.KeyPEM,
		},
	}
}
