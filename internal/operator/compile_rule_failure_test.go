// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"testing"

	v1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestConfigurationValidReportsRuleFailures(t *testing.T) {
	type fixture struct {
		installation *v1.KubeNeuron
		book         *v1.GPUPlaybook
		policy       *v1.GPURemediationPolicy
		mappings     []v1.GPUSignalMapping
	}
	mapping := func(name string, code int32) v1.GPUSignalMapping {
		return v1.GPUSignalMapping{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1.GPUSignalMappingSpec{
				KubeNeuronRef: "fleet", Source: "xid", XIDCodes: []int32{code},
				Class: "ecc-dbe", Severity: "warning",
			},
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*fixture)
		want   string
	}{
		{
			name: "reserved step parameter",
			change: func(f *fixture) {
				f.book.Spec.Steps[0].Name = "inspect"
				f.book.Spec.Steps[0].Params = map[string]string{"kubeneuron.detail": "example"}
			},
			want: `playbook "observe": step "inspect": params.kubeneuron.detail: names starting with "kubeneuron." are reserved for KubeNeuron's audit records`,
		},
		{
			name:   "policy action",
			change: func(f *fixture) { f.policy.Spec.Match.Class = "cloud-interruption" },
			want:   `policy "observe": a cloud-interruption policy can only warn jobs and cordon the node, not "notify.observe" in playbook "observe"`,
		},
		{
			name:   "missing escalation",
			change: func(f *fixture) { f.book.Spec.OnFailure = &v1.PlaybookFailure{PlaybookRef: "missing"} },
			want:   `playbook "observe" escalates to unknown playbook "missing"`,
		},
		{
			name:   "automatic without settings",
			change: func(f *fixture) { f.policy.Spec.Mode = "Automatic" },
			want:   `policy "observe": mode "automatic" requires the automatic settings`,
		},
		{
			name:   "successor zone",
			change: func(f *fixture) { f.policy.Spec.Replacement = &v1.ReplacementSpec{SuccessorZone: "invalid"} },
			want:   `policy "observe": unknown replacement successor zone "invalid"`,
		},
		{
			name:   "successor timeout",
			change: func(f *fixture) { f.policy.Spec.Replacement = &v1.ReplacementSpec{SuccessorTimeout: "1s"} },
			want:   `policy "observe": replacement successor_timeout 1s must be between 5m0s and 2h0m0s`,
		},
		{
			name:   "interruption lead",
			change: func(f *fixture) { f.policy.Spec.Interruption = &v1.InterruptionSpec{Lead: "2h"} },
			want:   `policy "observe": interruption lead 2h0m0s must be between 1m0s and 1h0m0s`,
		},
		{
			name:   "manual baseline too long",
			change: func(f *fixture) { f.installation.Spec.ManualRecoveryBaseline = "721h" },
			want:   `compiled policies: manual_recovery_baseline must be a positive duration of at most 720h`,
		},
		{
			name:   "invalid XID",
			change: func(f *fixture) { f.mappings = []v1.GPUSignalMapping{mapping("first", -1)} },
			want:   `signal override "first": XID codes must be positive`,
		},
		{
			name:   "duplicate XID",
			change: func(f *fixture) { f.mappings = []v1.GPUSignalMapping{mapping("first", 55), mapping("second", 55)} },
			want:   `signal override "second": XID 55 is already overridden`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			scheme := newOperatorScheme(t)
			inst := testKubeNeuron()
			book, policy := reconcileConfiguration(inst)
			f := fixture{installation: inst, book: book, policy: policy}
			tc.change(&f)
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: inst.Spec.Namespace}}
			builder := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(inst, book, policy, &v1.GPUSignalMapping{}).
				WithObjects(inst, namespace, book, policy)
			for i := range f.mappings {
				builder.WithObjects(&f.mappings[i])
			}
			c := builder.Build()
			r := &KubeNeuronReconciler{Client: c, Scheme: scheme}
			key := client.ObjectKeyFromObject(inst)
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(ctx, key, inst); err != nil {
				t.Fatal(err)
			}
			valid := meta.FindStatusCondition(inst.Status.Conditions, "ConfigurationValid")
			if valid == nil || valid.Status != metav1.ConditionFalse || valid.Message != tc.want {
				t.Errorf("ConfigurationValid = %#v, want False with %q", valid, tc.want)
			}
		})
	}
}
