// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const (
	grantsPolicyFile  = "../../config/admission/operator_grants_policy.yaml"
	grantsPolicyChart = "../../deploy/helm/kubeneuron/templates/operator-grants-policy.yaml"
)

// grantsPolicy is the text of config/admission/operator_grants_policy.yaml
// from its first object on.
func grantsPolicy(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(grantsPolicyFile)
	if err != nil {
		t.Fatal(err)
	}
	_, objects, found := strings.Cut(string(data), "\napiVersion: ")
	if !found {
		t.Fatalf("%s has no object", grantsPolicyFile)
	}
	return "apiVersion: " + objects
}

// TestInstallScriptGrantsPolicyMatchesConfig pins the policy install.sh
// applies: a piped installation has no checkout to read it from.
func TestInstallScriptGrantsPolicyMatchesConfig(t *testing.T) {
	script, err := os.ReadFile(installScript)
	if err != nil {
		t.Fatal(err)
	}
	heredoc := regexp.MustCompile(`(?s)\n\s*cat <<'POLICY'\n(.*?)\nPOLICY\n`).FindAllSubmatch(script, -1)
	if len(heredoc) != 1 {
		t.Fatalf("found %d operator grants policies in %s, want 1", len(heredoc), installScript)
	}
	if got, want := string(heredoc[0][1])+"\n", grantsPolicy(t); got != want {
		t.Errorf("the policy in %s differs from %s:\n%s", installScript, grantsPolicyFile, got)
	}
}

// TestHelmGrantsPolicyMatchesConfig pins the chart's policy. It differs only
// in the labels and in the operator's ServiceAccount, which has the names of
// the release. CI also renders the chart and compares the objects.
func TestHelmGrantsPolicyMatchesConfig(t *testing.T) {
	data, err := os.ReadFile(grantsPolicyChart)
	if err != nil {
		t.Fatal(err)
	}
	want := grantsPolicy(t)
	for _, r := range []struct {
		old, new string
		count    int
	}{
		{
			"    app.kubernetes.io/name: kube-neuron\n    app.kubernetes.io/component: operator\n",
			"    {{- include \"kubeneuron.labels\" . | nindent 4 }}\n", 2,
		},
		{
			"system:serviceaccount:kube-neuron:kubeneuron-operator",
			"system:serviceaccount:{{ .Release.Namespace }}:{{ .Values.serviceAccount.name }}", 1,
		},
	} {
		if got := strings.Count(want, r.old); got != r.count {
			t.Fatalf("%s has %q %d times, want %d", grantsPolicyFile, r.old, got, r.count)
		}
		want = strings.ReplaceAll(want, r.old, r.new)
	}
	_, objects, _ := strings.Cut(string(data), "\napiVersion: ")
	if got := "apiVersion: " + objects; got != want+"{{- end }}\n" {
		t.Errorf("%s differs from %s:\n%s", grantsPolicyChart, grantsPolicyFile, got)
	}
}
