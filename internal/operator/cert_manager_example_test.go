// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"os"
	"regexp"
	"slices"
	"testing"
)

// TestCertManagerExampleKeepsOffTheOperatorsSecrets holds the example in
// deploy/cert-manager to Secrets the operator does not write. Its
// Certificates are applied while spec.tls still names the Secrets install.sh
// chose, which the operator issues: a shared name makes the operator and
// cert-manager replace each other's certificate without end.
func TestCertManagerExampleKeepsOffTheOperatorsSecrets(t *testing.T) {
	names := func(file, pattern string) []string {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, match := range regexp.MustCompile(pattern).FindAllStringSubmatch(string(data), -1) {
			found = append(found, match[1])
		}
		return found
	}
	const (
		example = "../../deploy/cert-manager/kubeneuron-pki.yaml"
		readme  = "../../deploy/cert-manager/README.md"
	)
	issued := names(installScript, `(?:server|serverCA|client|clientCA)SecretRef: *\{name: \$NAME(-[a-z-]+)\}`)
	if len(issued) != 4 {
		t.Fatalf("install.sh: found %q, want the four spec.tls Secrets", issued)
	}
	for _, name := range slices.Clone(issued) {
		issued = append(issued, name+"-signing-key")
	}
	written := names(example, `(?m)^  secretName: \$\{NAME\}(-[a-z-]+)$`)
	if len(written) != 2 {
		t.Fatalf("%s: found %q, want the two leaf Secrets", example, written)
	}
	for _, name := range written {
		if slices.Contains(issued, name) {
			t.Errorf("%s writes <name>%s, a Secret the operator issues", example, name)
		}
	}
	leaves := names(readme, `(?:server|client)SecretRef: *\{name: \$\{NAME\}(-[a-z-]+)\}`)
	if !slices.Equal(leaves, written) {
		t.Errorf("%s names the leaf Secrets %q in spec.tls, the example writes %q", readme, leaves, written)
	}
	waits := names(readme, `certificate/\$\{NAME\}(-[a-z-]+)`)
	if !slices.Equal(waits, names(example, `(?m)^  name: \$\{NAME\}(-[a-z-]+-tls)$`)) {
		t.Errorf("%s waits for the Certificates %q, which the example does not make", readme, waits)
	}
}
