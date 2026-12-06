// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// SignInActive says whether the sign-in spec.auth configures is served: it is
// False and names spec.notifications.operatorAPIToken when that token is not
// set, and absent without spec.auth. The configuration publishes either way.
func TestSignInActiveNamesTheMissingOperatorAPIToken(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	users := &kubeneuronv1alpha1.AuthSpec{Users: &kubeneuronv1alpha1.SecretReference{Name: "users"}}
	both := &kubeneuronv1alpha1.AuthSpec{Users: users.Users, OIDC: &kubeneuronv1alpha1.OIDCSpec{
		IssuerURL: "https://issuer.example", ClientID: "c", RedirectURL: "https://kn.example/cb"}}
	token := &kubeneuronv1alpha1.NotificationsSpec{OperatorAPIToken: &kubeneuronv1alpha1.SecretReference{Name: "api"}}
	for name, tc := range map[string]struct {
		auth          *kubeneuronv1alpha1.AuthSpec
		notifications *kubeneuronv1alpha1.NotificationsSpec
		status        metav1.ConditionStatus
		reason, words string
	}{
		"no auth":                 {nil, nil, "", "", ""},
		"auth without the users":  {&kubeneuronv1alpha1.AuthSpec{}, token, "", "", ""},
		"password with the token": {users, token, metav1.ConditionTrue, "OperatorAPIEnabled", "password sign-in"},
		"password, no token":      {users, nil, metav1.ConditionFalse, "OperatorAPITokenMissing", "spec.notifications.operatorAPIToken"},
		"both, no token":          {both, nil, metav1.ConditionFalse, "OperatorAPITokenMissing", "password and single sign-on sign-in"},
	} {
		root := testKubeNeuron()
		root.Spec.Auth, root.Spec.Notifications = tc.auth, tc.notifications
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(root).WithObjects(root).Build()
		r := &KubeNeuronReconciler{Client: c, Scheme: scheme}
		var installation kubeneuronv1alpha1.KubeNeuron
		if err := c.Get(ctx, client.ObjectKeyFromObject(root), &installation); err != nil {
			t.Fatal(err)
		}
		if err := r.updateStatus(ctx, &installation, &Snapshot{Digest: "d"}, nil, true, ""); err != nil {
			t.Fatal(err)
		}
		signIn := meta.FindStatusCondition(installation.Status.Conditions, "SignInActive")
		if tc.status == "" {
			if signIn != nil {
				t.Fatalf("%s: condition %+v, want none", name, signIn)
			}
			continue
		}
		if signIn == nil || signIn.Status != tc.status || signIn.Reason != tc.reason || !strings.Contains(signIn.Message, tc.words) {
			t.Fatalf("%s: condition %+v, want %s/%s with %q", name, signIn, tc.status, tc.reason, tc.words)
		}
		if ready := meta.FindStatusCondition(installation.Status.Conditions, "Ready"); ready == nil || ready.Status != metav1.ConditionTrue {
			t.Fatalf("%s: Ready %+v, want True", name, ready)
		}
	}
}
