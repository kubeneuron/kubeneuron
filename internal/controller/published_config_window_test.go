// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// A maintenance window is read from the loaded configuration. While the
// operator has published another one, a request the window holds says so
// instead: a window just published still reads as closed for an Extended
// health check, and one just removed still reads as open for the node's
// readiness. Once the published configuration is the loaded one, when it
// cannot be read, and without an operator, the window's own reason stays.
func TestWindowDecisionsSayThePublishedConfigurationIsNotLoaded(t *testing.T) {
	open := []config.MaintenanceWindow{{Name: "service", StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour)}}
	for _, tc := range []struct {
		name      string
		windows   []config.MaintenanceWindow
		profile   operations.HealthCheckProfile // "" asks for the node's readiness
		published string                        // "" is an installation without an operator
		forbidden bool
		loaded    string // "" is a loaded configuration whose source_digest is missing
		want      decision.ReasonCode
	}{
		{"window just published, Extended", nil, operations.HealthCheckExtended, "digest-new", false, "digest-old", decision.ReasonConfigurationNotLoaded},
		{"window just removed, readiness", open, "", "digest-new", false, "digest-old", decision.ReasonConfigurationNotLoaded},
		{"loaded, Extended", nil, operations.HealthCheckExtended, "digest-old", false, "digest-old", decision.ReasonMaintenanceWindowClosed},
		{"loaded, readiness", open, "", "digest-old", false, "digest-old", decision.ReasonMaintenanceWindowOpen},
		{"read fails, Extended", nil, operations.HealthCheckExtended, "digest-new", true, "digest-old", decision.ReasonMaintenanceWindowClosed},
		{"read fails, readiness", open, "", "digest-new", true, "digest-old", decision.ReasonMaintenanceWindowOpen},
		{"no operator, Extended", nil, operations.HealthCheckExtended, "", false, "digest-old", decision.ReasonMaintenanceWindowClosed},
		{"no operator, readiness", open, "", "", false, "digest-old", decision.ReasonMaintenanceWindowOpen},
		{"source_digest missing, Extended", nil, operations.HealthCheckExtended, "digest-new", false, "", decision.ReasonConfigurationNotLoaded},
		{"source_digest missing, readiness", open, "", "digest-new", false, "", decision.ReasonConfigurationNotLoaded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHealthCheckNode(t, time.Now().UTC(), true)
			if tc.published != "" {
				kube := fake.NewSimpleClientset()
				publishDigest(t, kube, tc.published)
				if tc.forbidden {
					kube.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, apierrors.NewForbidden(corev1.Resource("configmaps"), "kn-runtime", errors.New(dependencyText))
					})
				}
				f.c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
			}
			loadDigest(t, f.c, tc.loaded)
			f.c.SetMaintenanceWindows(tc.windows)
			var got decision.Result
			if tc.profile == "" {
				readiness, err := f.c.Operations().NodeReadiness(t.Context(), "gpu-a")
				if err != nil {
					t.Fatal(err)
				}
				got = readiness.Decision
			} else {
				run, _, err := f.c.Operations().CreateHealthCheck(t.Context(), "alice", operations.HealthCheckRequest{
					Node: "gpu-a", Profile: tc.profile, Reason: "check", IdempotencyKey: "published",
					ElevatedAuthorizationGranted: true, DisruptionBudgetApproved: true,
				})
				if err != nil || run.State != "blocked" || run.ActionID != "" {
					t.Fatalf("run = %+v, %v; want blocked with nothing queued", run, err)
				}
				got = run.Decision
			}
			if got.State != decision.StateBlocked || !slices.Equal(got.ReasonCodes, []decision.ReasonCode{tc.want}) {
				t.Fatalf("= %s %v, want Blocked %s", got.State, got.ReasonCodes, tc.want)
			}
			if tc.want == decision.ReasonConfigurationNotLoaded && !strings.Contains(got.Explanation, "published.config_digest") {
				t.Errorf("explanation = %q", got.Explanation)
			}
		})
	}
}
