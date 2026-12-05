// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// The custom role in docs/cloud-azure.md grants the actions the permissions
// check requires, and the cluster read that finds the node resource group,
// no more and no less.
func TestGuideRoleListsTheActionsTheReplacementUses(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/cloud-azure.md")
	if err != nil {
		t.Fatal(err)
	}
	_, block, ok := strings.Cut(string(raw), "```json\n")
	if !ok {
		t.Fatal("docs/cloud-azure.md has no JSON role")
	}
	block, _, _ = strings.Cut(block, "```")
	var role struct{ Actions []string }
	if err := json.Unmarshal([]byte(block), &role); err != nil {
		t.Fatalf("docs/cloud-azure.md role: %v", err)
	}
	want := append(slices.Clone(replaceActions), "Microsoft.ContainerService/managedClusters/read")
	slices.Sort(role.Actions)
	slices.Sort(want)
	if !slices.Equal(role.Actions, want) {
		t.Fatalf("docs/cloud-azure.md role = %v, the replacement uses %v", role.Actions, want)
	}
}
