// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/pki"
)

// mountedWhole are the volumes by which a Pod may take a Secret whole, and
// why: the owner makes that Secret for this one use, and the Pod uses each
// key of it, so its node can read nothing of it that the Pod does not have.
var mountedWhole = map[string]string{
	"auth-users": "spec.auth.users: each key is a user of the panel, " +
		"whose password hash the controller reads at a sign-in",
	"notifications-webhook": "spec.notifications.webhook: the url, and the token when there is one; " +
		"the controller reads a token file that is not there as no token",
}

// writes are the verbs by which a workload is made or given another Pod
// template.
var writes = []string{"create", "update", "patch"}

// secretGrants are the grants by which a service account gets the data of a
// Secret: reading it; making a Pod that mounts it, itself or through a
// workload; or acting as another service account.
var secretGrants = []struct {
	group, resource string
	verbs           []string // any verb, if none
}{
	{"", "secrets", nil},
	{"", "pods", []string{"create"}},
	{"", "pods/ephemeralcontainers", []string{"update", "patch"}},
	{"", "replicationcontrollers", writes},
	{"apps", "deployments", writes},
	{"apps", "daemonsets", writes},
	{"apps", "statefulsets", writes},
	{"apps", "replicasets", writes},
	{"batch", "jobs", writes},
	{"batch", "cronjobs", writes},
	{"", "serviceaccounts/token", []string{"create"}},
	{"", "serviceaccounts", []string{"impersonate"}},
	{"", "users", []string{"impersonate"}},
	{"", "groups", []string{"impersonate"}},
}

// secretUse is what a Pod takes from one Secret.
type secretUse struct {
	keys map[string]bool
	// all is set when the Pod takes every key by a volume of mountedWhole.
	all bool
	// whole are the other ways the Pod takes every key.
	whole []string
}

// podSecretUses are the Secrets spec refers to, by name, and what it takes
// from each, and the volumes of a kind that might refer to a Secret in a way
// this does not know.
func podSecretUses(spec corev1.PodSpec) (map[string]*secretUse, []string) {
	uses := map[string]*secretUse{}
	var unknown []string
	use := func(name string) *secretUse {
		if uses[name] == nil {
			uses[name] = &secretUse{keys: map[string]bool{}}
		}
		return uses[name]
	}
	take := func(name, by string, items []corev1.KeyToPath, all bool) {
		secret := use(name)
		switch {
		case len(items) > 0:
			for _, item := range items {
				secret.keys[item.Key] = true
			}
		case all:
			secret.all = true
		default:
			secret.whole = append(secret.whole, by)
		}
	}
	for _, volume := range spec.Volumes {
		source := volume.VolumeSource
		switch {
		case source.Secret != nil:
			take(source.Secret.SecretName, "volume "+volume.Name, source.Secret.Items, mountedWhole[volume.Name] != "")
		case source.Projected != nil:
			for _, projection := range source.Projected.Sources {
				switch {
				case projection.Secret != nil:
					take(projection.Secret.Name, "projected volume "+volume.Name, projection.Secret.Items, false)
				case projection.ConfigMap == nil && projection.DownwardAPI == nil &&
					projection.ServiceAccountToken == nil && projection.ClusterTrustBundle == nil:
					unknown = append(unknown, "projected volume "+volume.Name)
				}
			}
		case source.ConfigMap != nil, source.EmptyDir != nil, source.HostPath != nil,
			source.PersistentVolumeClaim != nil, source.DownwardAPI != nil, source.Ephemeral != nil:
		default:
			unknown = append(unknown, "volume "+volume.Name)
		}
	}
	containers := slices.Concat(spec.InitContainers, spec.Containers)
	for _, ephemeral := range spec.EphemeralContainers {
		containers = append(containers, corev1.Container{Name: ephemeral.Name, Env: ephemeral.Env, EnvFrom: ephemeral.EnvFrom})
	}
	for _, container := range containers {
		for _, env := range container.Env {
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
				use(env.ValueFrom.SecretKeyRef.Name).keys[env.ValueFrom.SecretKeyRef.Key] = true
			}
		}
		for _, from := range container.EnvFrom {
			if from.SecretRef != nil {
				take(from.SecretRef.Name, "envFrom of container "+container.Name, nil, false)
			}
		}
	}
	for _, pull := range spec.ImagePullSecrets {
		take(pull.Name, "imagePullSecrets", nil, false)
	}
	return uses, unknown
}

var podSpecType = reflect.TypeFor[corev1.PodSpec]()

// eachPodSpec calls visit with each Pod spec in value, however deep.
func eachPodSpec(value reflect.Value, visit func(corev1.PodSpec)) {
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !value.IsNil() {
			eachPodSpec(value.Elem(), visit)
		}
	case reflect.Struct:
		if value.Type() == podSpecType {
			visit(value.Interface().(corev1.PodSpec))
			return
		}
		for i := range value.NumField() {
			if value.Type().Field(i).IsExported() {
				eachPodSpec(value.Field(i), visit)
			}
		}
	case reflect.Slice, reflect.Array:
		if value.Type().Elem().Kind() == reflect.Uint8 {
			return
		}
		for i := range value.Len() {
			eachPodSpec(value.Index(i), visit)
		}
	case reflect.Map:
		for entry := value.MapRange(); entry.Next(); {
			eachPodSpec(entry.Value(), visit)
		}
	}
}

// podSpecs are the Pod specs of every object on api, of whatever kind the
// scheme knows: a Pod, or the template of a workload, by the kind,
// namespace and name of the object.
func podSpecs(ctx context.Context, t *testing.T, api client.Reader, scheme *runtime.Scheme) map[string][]corev1.PodSpec {
	t.Helper()
	specs := map[string][]corev1.PodSpec{}
	for gvk := range scheme.AllKnownTypes() {
		kind, isList := strings.CutSuffix(gvk.Kind, "List")
		if !isList || kind == "" || gvk.Version == runtime.APIVersionInternal {
			continue
		}
		object, err := scheme.New(gvk)
		list, ok := object.(client.ObjectList)
		if err != nil || !ok {
			continue
		}
		if err := api.List(ctx, list); err != nil {
			t.Fatalf("listing %s: %v", gvk, err)
		}
		items, err := meta.ExtractList(list)
		if err != nil {
			t.Fatalf("listing %s: %v", gvk, err)
		}
		for _, item := range items {
			object, ok := item.(client.Object)
			if !ok {
				continue
			}
			at := fmt.Sprintf("%s %s/%s", kind, object.GetNamespace(), object.GetName())
			eachPodSpec(reflect.ValueOf(item), func(spec corev1.PodSpec) {
				specs[at] = append(specs[at], spec)
			})
		}
	}
	return specs
}

// onlyCertificates reports whether value is PEM CERTIFICATE blocks and
// nothing else.
func onlyCertificates(value []byte) bool {
	rest := bytes.TrimSpace(value)
	if len(rest) == 0 {
		return false
	}
	for len(rest) > 0 {
		if !bytes.HasPrefix(rest, []byte("-----BEGIN ")) {
			return false
		}
		block, next := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) > 0 {
			return false
		}
		rest = bytes.TrimSpace(next)
	}
	return true
}

// caKeys are the public keys of the CA certificates in secrets, by the
// Secret and the key each is in.
func caKeys(secrets map[string]*corev1.Secret) map[string]crypto.PublicKey {
	keys := map[string]crypto.PublicKey{}
	for at, secret := range secrets {
		for key, value := range secret.Data {
			for block, rest := pem.Decode(value); block != nil; block, rest = pem.Decode(rest) {
				if block.Type != "CERTIFICATE" {
					continue
				}
				if cert, err := x509.ParseCertificate(block.Bytes); err == nil && cert.IsCA {
					keys[fmt.Sprintf("Secret %s, key %s", at, key)] = cert.PublicKey
				}
			}
		}
	}
	return keys
}

// signs is where the CA certificate is whose private key value holds, or ""
// if it holds none.
func signs(value []byte, cas map[string]crypto.PublicKey) string {
	for block, rest := pem.Decode(value); block != nil; block, rest = pem.Decode(rest) {
		var key any
		var err error
		switch block.Type {
		case "PRIVATE KEY":
			key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
		case "EC PRIVATE KEY":
			key, err = x509.ParseECPrivateKey(block.Bytes)
		case "RSA PRIVATE KEY":
			key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
		default:
			continue
		}
		signer, ok := key.(crypto.Signer)
		if err != nil || !ok {
			continue
		}
		for _, at := range slices.Sorted(maps.Keys(cas)) {
			if public, ok := cas[at].(interface{ Equal(crypto.PublicKey) bool }); ok && public.Equal(signer.Public()) {
				return at
			}
		}
	}
	return ""
}

// grants reports whether rule allows one of verbs, or any verb if there are
// none, on resource of group, as the API server matches it.
func grants(rule rbacv1.PolicyRule, group, resource string, verbs []string) bool {
	matches := func(values []string, wanted ...string) bool {
		for _, value := range values {
			if value == "*" || slices.Contains(wanted, value) {
				return true
			}
		}
		return false
	}
	resources := []string{resource}
	if _, subresource, ok := strings.Cut(resource, "/"); ok {
		resources = append(resources, "*/"+subresource)
	}
	if !matches(rule.APIGroups, group) || !matches(rule.Resources, resources...) {
		return false
	}
	if len(verbs) == 0 {
		return len(rule.Verbs) > 0
	}
	return matches(rule.Verbs, verbs...)
}

// covers reports whether subject, of a binding in namespace bound (none for
// a cluster binding), is the service account account, as namespace/name, or
// a group it is in.
func covers(subject rbacv1.Subject, bound, account string) bool {
	namespace, name, _ := strings.Cut(account, "/")
	switch subject.Kind {
	case rbacv1.ServiceAccountKind:
		in := subject.Namespace
		if in == "" {
			in = bound
		}
		return in == namespace && subject.Name == name
	case rbacv1.UserKind:
		return subject.Name == "system:serviceaccount:"+namespace+":"+name
	case rbacv1.GroupKind:
		return slices.Contains([]string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"}, subject.Name)
	}
	return false
}

// exposure is what the kubelet of a node could read through the Pods on api
// beyond what they use, one problem a line; and where the Pod specs it
// looked at are. The kubelet may read, whole, every Secret that a Pod on its
// node refers to, not only the keys the Pod takes. So a Pod may take a Secret
// whole only by a volume of mountedWhole; it may take some keys of a Secret
// only if every other key holds certificates alone; and it may not refer to
// a Secret that holds ca.key, or the private key of a CA certificate in any
// Secret. Nor may the service account of a Pod get the data of a Secret by a
// grant of secretGrants.
func exposure(ctx context.Context, t *testing.T, api client.Reader, scheme *runtime.Scheme) ([]string, []string) {
	t.Helper()
	var secretList corev1.SecretList
	if err := api.List(ctx, &secretList); err != nil {
		t.Fatal(err)
	}
	secrets := map[string]*corev1.Secret{}
	for i := range secretList.Items {
		secret := &secretList.Items[i]
		secrets[secret.Namespace+"/"+secret.Name] = secret
	}
	cas := caKeys(secrets)
	problems := map[string]bool{}
	problem := func(format string, args ...any) { problems[fmt.Sprintf(format, args...)] = true }
	specs := podSpecs(ctx, t, api, scheme)
	accounts := map[string]bool{}
	for _, at := range slices.Sorted(maps.Keys(specs)) {
		_, object, _ := strings.Cut(at, " ")
		namespace, _, _ := strings.Cut(object, "/")
		for _, spec := range specs[at] {
			account := spec.ServiceAccountName
			if account == "" {
				account = spec.DeprecatedServiceAccount
			}
			if account == "" {
				account = "default"
			}
			accounts[namespace+"/"+account] = true
			uses, unknown := podSecretUses(spec)
			for _, volume := range unknown {
				problem("%s has %s, of a kind the guard does not know, which may refer to a Secret", at, volume)
			}
			for _, name := range slices.Sorted(maps.Keys(uses)) {
				use := uses[name]
				for _, by := range use.whole {
					problem("%s takes Secret %s whole by %s; take only the keys it uses, "+
						"or add the volume to mountedWhole with the reason", at, name, by)
				}
				secret := secrets[namespace+"/"+name]
				if secret == nil {
					problem("%s refers to Secret %s, which is not there, so the guard cannot see its keys", at, name)
					continue
				}
				if _, held := secret.Data[caPrivateKeyKey]; held {
					problem("%s refers to Secret %s, which holds %s", at, name, caPrivateKeyKey)
				}
				for _, key := range slices.Sorted(maps.Keys(secret.Data)) {
					if ca := signs(secret.Data[key], cas); ca != "" {
						problem("%s refers to Secret %s, whose key %s is the signing key of the CA in %s", at, name, key, ca)
					}
					if !use.all && len(use.whole) == 0 && !use.keys[key] && !onlyCertificates(secret.Data[key]) {
						problem("%s refers to Secret %s, so its node can read key %s, which the Pod does not use", at, name, key)
					}
				}
			}
		}
	}

	type binding struct {
		at, namespace string
		subjects      []rbacv1.Subject
		role          rbacv1.RoleRef
	}
	var bindings []binding
	var roleBindings rbacv1.RoleBindingList
	var clusterRoleBindings rbacv1.ClusterRoleBindingList
	if err := api.List(ctx, &roleBindings); err != nil {
		t.Fatal(err)
	}
	if err := api.List(ctx, &clusterRoleBindings); err != nil {
		t.Fatal(err)
	}
	for _, b := range roleBindings.Items {
		bindings = append(bindings, binding{"RoleBinding " + b.Namespace + "/" + b.Name, b.Namespace, b.Subjects, b.RoleRef})
	}
	for _, b := range clusterRoleBindings.Items {
		bindings = append(bindings, binding{"ClusterRoleBinding " + b.Name, "", b.Subjects, b.RoleRef})
	}
	for _, b := range bindings {
		for _, account := range slices.Sorted(maps.Keys(accounts)) {
			if !slices.ContainsFunc(b.subjects, func(s rbacv1.Subject) bool { return covers(s, b.namespace, account) }) {
				continue
			}
			var rules []rbacv1.PolicyRule
			var err error
			if b.role.Kind == "Role" {
				var role rbacv1.Role
				err = api.Get(ctx, client.ObjectKey{Namespace: b.namespace, Name: b.role.Name}, &role)
				rules = role.Rules
			} else {
				var role rbacv1.ClusterRole
				err = api.Get(ctx, client.ObjectKey{Name: b.role.Name}, &role)
				rules = role.Rules
			}
			if err != nil {
				problem("%s binds service account %s to %s %s, which the guard cannot read (%v), so it cannot see what it grants",
					b.at, account, b.role.Kind, b.role.Name, err)
				continue
			}
			for _, rule := range rules {
				for _, grant := range secretGrants {
					if grants(rule, grant.group, grant.resource, grant.verbs) {
						problem("%s binds service account %s to %s %s, whose rule %v %v of groups %q reaches the data of Secrets",
							b.at, account, b.role.Kind, b.role.Name, rule.Verbs, rule.Resources, rule.APIGroups)
					}
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(problems)), slices.Sorted(maps.Keys(specs))
}

// No variant of an installation lets the node of one of its Pods read what
// that Pod does not use: the material of another role, or a CA's signing
// key, above all.
func TestNoPodLetsItsNodeReadMoreThanItUses(t *testing.T) {
	now := time.Now()
	const namespace = "kube-neuron-system"
	secret := func(name string, data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Data: data}
	}
	value := []byte("not a credential")
	// The Secrets testKubeNeuron refers to, beside its TLS material.
	owned := func() []client.Object {
		return []client.Object{
			secret("fleet-api-token", map[string][]byte{"token": value}),
			secret("fleet-webhook-token", map[string][]byte{"token": value}),
		}
	}
	authority := func(name string) *pki.Authority {
		t.Helper()
		ca, err := pki.NewAuthority(name, now)
		if err != nil {
			t.Fatal(err)
		}
		return ca
	}
	server := func(ca *pki.Authority, name string) pki.Material {
		t.Helper()
		leaf, err := ca.IssueServer(name, []string{name}, now)
		if err != nil {
			t.Fatal(err)
		}
		return leaf
	}
	keyPair := func(name string, leaf pki.Material, ca *pki.Authority) *corev1.Secret {
		pair := secret(name, map[string][]byte{corev1.TLSCertKey: leaf.CertPEM, corev1.TLSPrivateKeyKey: leaf.KeyPEM, "ca.crt": ca.CertPEM})
		pair.Type = corev1.SecretTypeTLS
		return pair
	}
	controller := "Deployment " + namespace + "/fleet-controller"
	agent := "DaemonSet " + namespace + "/fleet-agent"
	// rc2 is an installation as v1.0.0-rc.2 issued it, with the issuer it has
	// at the upgrade.
	rc2 := func(t *testing.T, issuer kubeneuronv1alpha1.TLSIssuer) (*kubeneuronv1alpha1.KubeNeuron, []client.Object) {
		kn := operatorIssued(testKubeNeuron())
		kn.UID = "fleet-uid"
		scheme := newOperatorScheme(t)
		objects := owned()
		for _, secret := range rc2Inputs(t, kn, now) {
			secret = secret.DeepCopy()
			if err := controllerutil.SetControllerReference(kn, secret, scheme); err != nil {
				t.Fatal(err)
			}
			objects = append(objects, secret)
		}
		kn.Spec.TLS.Issuer = issuer
		return kn, objects
	}

	for _, variant := range []struct {
		name string
		spec func(t *testing.T) (*kubeneuronv1alpha1.KubeNeuron, []client.Object)
		// then changes the installation after the operator has made it.
		then func(ctx context.Context, t *testing.T, api client.Client)
		pods []string
	}{
		{
			name: "default",
			spec: func(*testing.T) (*kubeneuronv1alpha1.KubeNeuron, []client.Object) {
				return operatorIssued(testKubeNeuron()), owned()
			},
			pods: []string{controller, agent},
		},
		{
			name: "upgrade from v1.0.0-rc.2",
			spec: func(t *testing.T) (*kubeneuronv1alpha1.KubeNeuron, []client.Object) {
				return rc2(t, kubeneuronv1alpha1.TLSIssuerOperator)
			},
			pods: []string{controller, agent},
		},
		{
			name: "upgrade from v1.0.0-rc.2 after a switch to issuer External",
			spec: func(t *testing.T) (*kubeneuronv1alpha1.KubeNeuron, []client.Object) {
				return rc2(t, kubeneuronv1alpha1.TLSIssuerExternal)
			},
			pods: []string{controller, agent},
		},
		{
			name: "PostgreSQL",
			spec: func(*testing.T) (*kubeneuronv1alpha1.KubeNeuron, []client.Object) {
				kn := operatorIssued(testKubeNeuron())
				kn.Spec.WorkflowStore = kubeneuronv1alpha1.WorkflowStoreSpec{Type: "Postgres",
					SecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-postgres-dsn"}}
				return kn, append(owned(), secret("fleet-postgres-dsn", map[string][]byte{"dsn": value}))
			},
			pods: []string{controller, agent},
		},
		{
			name: "managed observability, Grafana, a public listener, every notification and sign-in",
			spec: func(t *testing.T) (*kubeneuronv1alpha1.KubeNeuron, []client.Object) {
				kn := operatorIssued(managedObservability(testKubeNeuron()))
				kn.Spec.Observability.Grafana = &kubeneuronv1alpha1.GrafanaSpec{Mode: kubeneuronv1alpha1.IntegrationModeManaged}
				kn.Spec.TLS.PublicServerSecretRef = &kubeneuronv1alpha1.SecretReference{Name: "fleet-public-tls"}
				kn.Spec.Notifications.Slack = &kubeneuronv1alpha1.SecretReference{Name: "fleet-slack"}
				kn.Spec.Notifications.PagerDuty = &kubeneuronv1alpha1.SecretReference{Name: "fleet-pagerduty"}
				kn.Spec.Notifications.Webhook = &kubeneuronv1alpha1.SecretReference{Name: "fleet-webhook"}
				kn.Spec.Auth = &kubeneuronv1alpha1.AuthSpec{
					Users: &kubeneuronv1alpha1.SecretReference{Name: "fleet-panel-users"},
					OIDC: &kubeneuronv1alpha1.OIDCSpec{
						IssuerURL:       "https://sso.example.com/realms/prod",
						ClientID:        "kubeneuron-panel",
						ClientSecretRef: kubeneuronv1alpha1.SecretReference{Name: "fleet-oidc"},
						RedirectURL:     "https://panel.example.com/api/v1/auth/oidc/callback",
					},
				}
				public := authority("fleet-public-ca")
				return kn, append(owned(),
					keyPair("fleet-public-tls", server(public, "fleet.example.com"), public),
					secret("fleet-slack", map[string][]byte{"webhook-url": value}),
					secret("fleet-pagerduty", map[string][]byte{"routing-key": value}),
					secret("fleet-webhook", map[string][]byte{"url": value, "token": value}),
					secret("fleet-panel-users", map[string][]byte{"first": value, "second": value}),
					secret("fleet-oidc", map[string][]byte{"client-secret": value}))
			},
			pods: []string{controller, agent,
				"Deployment " + namespace + "/fleet-otel-collector", "Deployment " + namespace + "/fleet-metrics-store",
				"Deployment " + namespace + "/fleet-metrics-rules", "Deployment " + namespace + "/fleet-grafana"},
		},
		{
			name: "execution Enabled",
			spec: func(*testing.T) (*kubeneuronv1alpha1.KubeNeuron, []client.Object) {
				kn := operatorIssued(testKubeNeuron())
				kn.Spec.Safety.ExecutionMode = kubeneuronv1alpha1.ExecutionModeEnabled
				kn.Spec.Safety.DestructiveExecution = &kubeneuronv1alpha1.DestructiveExecutionSpec{
					NodeSelector:    map[string]string{"kubeneuron.io/destructive": "true"},
					Acknowledgement: destructiveExecutionAcknowledgement,
				}
				return kn, owned()
			},
			pods: []string{controller, agent},
		},
		{
			name: "issuer External after the operator issued the material",
			spec: func(*testing.T) (*kubeneuronv1alpha1.KubeNeuron, []client.Object) {
				return operatorIssued(testKubeNeuron()), owned()
			},
			then: func(ctx context.Context, t *testing.T, api client.Client) {
				var kn kubeneuronv1alpha1.KubeNeuron
				if err := api.Get(ctx, fleetRequest.NamespacedName, &kn); err != nil {
					t.Fatal(err)
				}
				kn.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerExternal
				if err := api.Update(ctx, &kn); err != nil {
					t.Fatal(err)
				}
			},
			pods: []string{controller, agent},
		},
		{
			name: "issuer External as deploy/cert-manager/README.md sets it up",
			spec: func(t *testing.T) (*kubeneuronv1alpha1.KubeNeuron, []client.Object) {
				kn := testKubeNeuron()
				kn.Spec.TLS = kubeneuronv1alpha1.TLSSpec{
					Issuer:            kubeneuronv1alpha1.TLSIssuerExternal,
					ServerSecretRef:   &kubeneuronv1alpha1.SecretReference{Name: "fleet-cert-manager-controller-tls"},
					ServerCASecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-server-ca-bundle"},
					ClientSecretRef:   &kubeneuronv1alpha1.SecretReference{Name: "fleet-cert-manager-agent-tls"},
					ClientCASecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-client-ca-bundle"},
				}
				serverCA, clientCA := authority("kubeneuron-server-ca-fleet"), authority("kubeneuron-client-ca-fleet")
				identity := &url.URL{Scheme: "spiffe", Host: "kubeneuron.io", Path: "/installation/fleet-uid/agent"}
				agentLeaf, err := clientCA.IssueClient("", identity, now)
				if err != nil {
					t.Fatal(err)
				}
				// cert-manager keeps a CA as a key pair, with itself as ca.crt.
				issuer := func(name string, ca *pki.Authority) *corev1.Secret {
					return keyPair(name, ca.Material, ca)
				}
				return kn, append(owned(),
					issuer("kubeneuron-server-ca", serverCA),
					issuer("kubeneuron-client-ca", clientCA),
					keyPair("fleet-cert-manager-controller-tls", server(serverCA, "fleet-controller."+namespace+".svc"), serverCA),
					keyPair("fleet-cert-manager-agent-tls", agentLeaf, clientCA),
					secret("fleet-server-ca-bundle", map[string][]byte{"ca.crt": serverCA.CertPEM}),
					secret("fleet-client-ca-bundle", map[string][]byte{"ca.crt": clientCA.CertPEM}))
			},
			pods: []string{controller, agent},
		},
	} {
		t.Run(variant.name, func(t *testing.T) {
			ctx := context.Background()
			kn, objects := variant.spec(t)
			// The install manifest makes the controller's cluster roles.
			for _, role := range staticControllerClusterRoles(t) {
				objects = append(objects, role)
			}
			api, start, _ := cachedFixture(t, kn, objects...)
			operator := start()
			reconcile := func() {
				t.Helper()
				for range 2 {
					if _, err := operator.Reconcile(ctx, fleetRequest); err != nil {
						t.Fatalf("Reconcile() error = %v", err)
					}
				}
			}
			reconcile()
			if variant.then != nil {
				variant.then(ctx, t, api)
				reconcile()
			}
			problems, seen := exposure(ctx, t, api, operator.Scheme)
			for _, pod := range variant.pods {
				if !slices.Contains(seen, pod) {
					t.Errorf("no Pod spec of %s among %v, so the guard did not look at it", pod, seen)
				}
			}
			if len(problems) > 0 {
				t.Errorf("the node of a Pod can read more than the Pod uses:\n%s", strings.Join(problems, "\n"))
			}
		})
	}
}

// The guard finds each way by which a node could read more than its Pods
// use, and lets pass what a Pod uses whole, or certificates it does not use.
func TestTheSecretGuardFindsWhatANodeCouldRead(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ca, err := pki.NewAuthority("guard-ca", now)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.IssueServer("guard", []string{"guard.example"}, now)
	if err != nil {
		t.Fatal(err)
	}
	const namespace = "guard"
	secret := func(name string, data map[string][]byte) client.Object {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Data: data}
	}
	items := func(keys ...string) []corev1.KeyToPath {
		var items []corev1.KeyToPath
		for _, key := range keys {
			items = append(items, corev1.KeyToPath{Key: key, Path: key})
		}
		return items
	}
	volume := func(name, secret string, keys ...string) corev1.Volume {
		return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret, Items: items(keys...)}}}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: namespace}, Spec: corev1.PodSpec{
		ServiceAccountName: "workload",
		Volumes: []corev1.Volume{
			volume("old-ca", "rc2-ca", "ca.crt"),
			volume("other-role", "other-role-tls", "ca.crt"),
			volume("issuer", "issuer-ca", "ca.crt"),
			volume("gone", "missing", "token"),
			volume("everything", "settings"),
			volume("auth-users", "panel-users"),
			{Name: "driver", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{Driver: "secrets.example",
				NodePublishSecretRef: &corev1.LocalObjectReference{Name: "driver-credentials"}}}},
		},
		Containers: []corev1.Container{{Name: "main", EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}}}}}},
	}}
	rule := func(resource string, verbs ...string) []rbacv1.PolicyRule {
		return []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{resource}, Verbs: verbs}}
	}
	objects := []client.Object{pod,
		secret("rc2-ca", map[string][]byte{"ca.crt": ca.CertPEM, caPrivateKeyKey: ca.KeyPEM}),
		secret("other-role-tls", map[string][]byte{"tls.crt": leaf.CertPEM, "tls.key": leaf.KeyPEM, "ca.crt": ca.CertPEM}),
		secret("issuer-ca", map[string][]byte{"tls.crt": ca.CertPEM, "tls.key": ca.KeyPEM, "ca.crt": ca.CertPEM}),
		secret("settings", map[string][]byte{"setting": []byte("on")}),
		secret("panel-users", map[string][]byte{"first": []byte("not a credential")}),
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: namespace}, Rules: rule("secrets", "get")},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: namespace},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "workload"}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "reader"}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "maker"}, Rules: rule("*", "create")},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "maker"},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, Name: "system:serviceaccounts:" + namespace}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "maker"}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "absent"},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "system:serviceaccount:" + namespace + ":workload"}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "absent"}},
	}
	scheme := newOperatorScheme(t)
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	problems, seen := exposure(ctx, t, api, scheme)
	if !slices.Equal(seen, []string{"Pod guard/workload"}) {
		t.Errorf("Pod specs seen: %v", seen)
	}
	at := "Pod guard/workload "
	for _, want := range []string{
		at + "refers to Secret rc2-ca, which holds ca.key",
		at + "refers to Secret rc2-ca, whose key ca.key is the signing key of the CA in Secret guard/issuer-ca, key ca.crt",
		at + "refers to Secret rc2-ca, so its node can read key ca.key, which the Pod does not use",
		at + "refers to Secret other-role-tls, so its node can read key tls.key, which the Pod does not use",
		at + "refers to Secret issuer-ca, whose key tls.key is the signing key of the CA in Secret guard/issuer-ca, key ca.crt",
		at + "refers to Secret missing, which is not there, so the guard cannot see its keys",
		at + "takes Secret settings whole by volume everything; take only the keys it uses, or add the volume to mountedWhole with the reason",
		at + "takes Secret settings whole by envFrom of container main; take only the keys it uses, or add the volume to mountedWhole with the reason",
		at + "has volume driver, of a kind the guard does not know, which may refer to a Secret",
		`RoleBinding guard/reader binds service account guard/workload to Role reader, whose rule [get] [secrets] of groups [""] reaches the data of Secrets`,
		`ClusterRoleBinding maker binds service account guard/workload to ClusterRole maker, whose rule [create] [*] of groups [""] reaches the data of Secrets`,
	} {
		if !slices.Contains(problems, want) {
			t.Errorf("the guard did not find: %s", want)
		}
	}
	if !slices.ContainsFunc(problems, func(p string) bool {
		return strings.HasPrefix(p, "ClusterRoleBinding absent binds service account guard/workload to ClusterRole absent, which the guard cannot read")
	}) {
		t.Error("the guard did not find the binding to a role that is not there")
	}
	for _, problem := range problems {
		if strings.Contains(problem, "panel-users") || strings.Contains(problem, "can read key tls.crt") || strings.Contains(problem, "can read key ca.crt") {
			t.Errorf("the guard found what a node may read: %s", problem)
		}
	}
	t.Logf("found:\n%s", strings.Join(problems, "\n"))
}
