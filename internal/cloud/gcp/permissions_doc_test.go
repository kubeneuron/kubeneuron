// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// The custom role in docs/cloud-gcp.md grants what the permissions check
// requires on a fixed-size pool, no more and no less.
func TestGuideRoleListsThePermissionsTheCheckRequires(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/cloud-gcp.md")
	if err != nil {
		t.Fatal(err)
	}
	_, role, ok := strings.Cut(string(raw), "includedPermissions:\n")
	if !ok {
		t.Fatal("docs/cloud-gcp.md has no includedPermissions list")
	}
	var documented []string
	for line := range strings.Lines(role) {
		item, ok := strings.CutPrefix(strings.TrimSpace(line), "- ")
		if !ok {
			break
		}
		documented = append(documented, strings.Fields(item)[0])
	}
	want := slices.Clone(fixedPoolPermissions)
	slices.Sort(documented)
	slices.Sort(want)
	if !slices.Equal(documented, want) {
		t.Fatalf("docs/cloud-gcp.md role = %v, the permissions check requires %v", documented, want)
	}
}
