// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// legacyCandidateYAML is the configuration of testdata/candidate-v1.json, a
// candidate the v1 compiler stored before the runtime profile and the policy
// types had JSON keys: its profiles and policies are stored under their Go
// field names, in its normalized text and beside it, and the recovery
// settings under their camelCase keys.
const legacyCandidateYAML = `apiVersion: kubeneuron.io/v1alpha1
kind: CandidateConfiguration
accelerator_profiles:
  - name: nvidia-a100
    node_selector: {pool: a100}
    vendor: nvidia
    profile_digest: sha256:1111111111111111111111111111111111111111111111111111111111111111
    driver_version: "550.54.15"
    runtime_version: dcgm-3.3.5
    profile_uid: profile-uid
    profile_generation: 3
    max_report_age: 5m
    allowed_actions:
      - action: reset-device
        scopes: [physical-device]
        require_verified_unpartitioned_topology: true
policies:
  - name: auto-dbe
    match: {class: ecc-dbe, vendor: nvidia}
    playbook: drain-and-reset
    params: {threshold: "2"}
    mode: automatic
    automatic:
      node_selector: {pool: a100}
      pool_label: pool
      max_concurrent_nodes: 2
      max_concurrent_nodes_per_pool: 1
      node_cooldown: 6h
      max_unhealthy_percent: 25
      min_unhealthy_nodes: 3
      qualified_profiles: [nvidia-a100]
      enabled_by: alice
      enabled_at: 2026-11-15T09:00:00Z
      acknowledgement: I understand that automatic mode drains and replaces nodes without asking
    replacement: {strategy: remove-first, successor_timeout: 20m}
    recycle: {enabled: true}
`

func legacyCandidateProfiles() []config.AcceleratorRuntimeProfile {
	return []config.AcceleratorRuntimeProfile{{
		Name: "nvidia-a100", NodeSelector: map[string]string{"pool": "a100"}, Vendor: types.AcceleratorVendorNVIDIA,
		ProfileDigest: "sha256:" + strings.Repeat("1", 64), DriverVersion: "550.54.15", RuntimeVersion: "dcgm-3.3.5",
		ProfileUID: "profile-uid", ProfileGeneration: 3, MaxReportAge: config.Duration(5 * time.Minute),
		AllowedActions: []config.AcceleratorActionPolicy{{
			Action: types.AcceleratorActionResetDevice, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice},
			RequireVerifiedUnpartitionedTopology: true,
		}},
	}}
}

func legacyCandidatePolicies() []config.Policy {
	return []config.Policy{{
		Name: "auto-dbe", Match: config.Match{Class: types.ClassECCDBE, Vendor: types.AcceleratorVendorNVIDIA},
		Playbook: "drain-and-reset", Params: map[string]string{"threshold": "2"}, Mode: recoverymode.Automatic,
		Automatic: &recoverymode.Settings{
			NodeSelector: map[string]string{"pool": "a100"}, PoolLabel: "pool", MaxConcurrentNodes: 2, MaxConcurrentNodesPerPool: 1,
			NodeCooldown: 6 * time.Hour, MaxUnhealthyPercent: 25, MinUnhealthyNodes: 3, QualifiedProfiles: []string{"nvidia-a100"},
			EnabledBy: "alice", EnabledAt: time.Date(2026, time.November, 15, 9, 0, 0, 0, time.UTC), Acknowledgement: recoverymode.Acknowledgement,
		},
		Replacement: config.Replacement{Strategy: recoverymode.RemoveFirst, SuccessorTimeout: 20 * time.Minute},
		Recycle:     config.Recycle{Enabled: true},
	}}
}

// storeLegacyCandidate stores testdata/candidate-v1.json as the controller
// that uploaded it did, and returns its payload.
func storeLegacyCandidate(t *testing.T, st *sqlite.Store) []byte {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join("testdata", "candidate-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored CandidateConfiguration
	if err := json.Unmarshal(payload, &stored); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateOperationalResource(context.Background(), &types.OperationalResource{
		Kind: types.ResourceCandidateConfiguration, ID: stored.ID, State: "uploaded", Actor: stored.Actor,
		ConfigDigest: stored.NormalizedDigest, Payload: payload, CreatedAt: stored.CreatedAt, UpdatedAt: stored.CreatedAt,
		ExpiresAt: &stored.ExpiresAt, Version: 1,
	}); err != nil {
		t.Fatal(err)
	}
	return payload
}

// A candidate uploaded before the keys were renamed reads, lists, previews
// and is revoked as the same configuration uploaded today. It keeps its
// normalized text, the digest of that text and the compiler version that
// wrote it; uploading the same file again gives the current compiler's text
// and another digest.
func TestACandidateStoredWithTheOldKeysReadsAsTheSameConfiguration(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	ctx := context.Background()
	payload := storeLegacyCandidate(t, st)
	var fixture struct {
		ID               string          `json:"id"`
		NormalizedDigest string          `json:"normalized_digest"`
		Normalized       json.RawMessage `json:"normalized"`
	}
	if err := json.Unmarshal(payload, &fixture); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(fixture.Normalized, []byte(`"DriverVersion":"550.54.15"`)) || !bytes.Contains(payload, []byte(`"nodeCooldown":21600000000000`)) {
		t.Fatal("testdata/candidate-v1.json is not a candidate stored with the old keys")
	}
	unchanged := func(name string, candidate *CandidateConfiguration) {
		t.Helper()
		if !reflect.DeepEqual(candidate.Profiles, legacyCandidateProfiles()) {
			t.Errorf("%s: profiles read as %+v", name, candidate.Profiles)
		}
		if !reflect.DeepEqual(candidate.Policies, legacyCandidatePolicies()) {
			t.Errorf("%s: policies read as %+v", name, candidate.Policies)
		}
		if !bytes.Equal(candidate.Normalized, fixture.Normalized) || candidate.NormalizedDigest != fixture.NormalizedDigest ||
			digestBytes(candidate.Normalized) != candidate.NormalizedDigest || candidate.CompilerVersion != "v1" {
			t.Errorf("%s: normalized text, digest or compiler changed: %s %s %s", name, candidate.NormalizedDigest, candidate.CompilerVersion, candidate.Normalized)
		}
	}

	got, err := mgr.GetCandidate(ctx, fixture.ID)
	if err != nil {
		t.Fatal(err)
	}
	unchanged("get", got)
	// A list leaves out a candidate from its expiry on, by the manager's
	// clock. The fixture keeps the expiry the earlier version wrote, and the
	// manager's clock is before it.
	if !now.Before(got.ExpiresAt) {
		t.Fatalf("the manager's clock %s is not before the candidate's expiry %s", now, got.ExpiresAt)
	}
	listed, err := mgr.ListCandidates(ctx, OperationalListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || !reflect.DeepEqual(listed[0], got) {
		t.Fatalf("list = %+v, want the candidate that get returns", listed)
	}

	fresh := uploadPreviewCandidate(t, mgr, "fresh", legacyCandidateYAML)
	if !reflect.DeepEqual(fresh.Profiles, legacyCandidateProfiles()) || !reflect.DeepEqual(fresh.Policies, legacyCandidatePolicies()) {
		t.Fatalf("the same file uploaded today reads as %+v %+v", fresh.Profiles, fresh.Policies)
	}
	if fresh.CompilerVersion != CompilerVersion || CompilerVersion == "v1" || fresh.NormalizedDigest == fixture.NormalizedDigest {
		t.Errorf("the same file uploaded today: compiler %s, digest %s", fresh.CompilerVersion, fresh.NormalizedDigest)
	}
	var old, current candidateBundle
	if err := json.Unmarshal(got.Normalized, &old); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fresh.Normalized, &current); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(old, current) {
		t.Errorf("the v1 normalized text reads as\n%+v\nthe current one as\n%+v", old, current)
	}

	oldPreview, _, err := mgr.CreatePreview(ctx, "alice", fixture.ID, "preview-old")
	if err != nil {
		t.Fatal(err)
	}
	freshPreview, _, err := mgr.CreatePreview(ctx, "alice", fresh.ID, "preview-fresh")
	if err != nil {
		t.Fatal(err)
	}
	oldBucket, oldDelta := singleDelta(t, oldPreview)
	freshBucket, freshDelta := singleDelta(t, freshPreview)
	if oldPreview.CandidateDigest != fixture.NormalizedDigest || oldDelta.After.ConfigDigest != fixture.NormalizedDigest ||
		freshDelta.After.ConfigDigest != fresh.NormalizedDigest {
		t.Errorf("preview digests: %s %s %s", oldPreview.CandidateDigest, oldDelta.After.ConfigDigest, freshDelta.After.ConfigDigest)
	}
	if oldDelta.RuntimeContractImpact == nil || oldDelta.RuntimeContractImpact.CandidateProfileGeneration != 3 {
		t.Fatalf("the preview did not read the candidate profile: %+v", oldDelta.RuntimeContractImpact)
	}
	oldDelta.After.ConfigDigest, freshDelta.After.ConfigDigest = "", ""
	if oldBucket != freshBucket || !reflect.DeepEqual(oldDelta, freshDelta) {
		t.Errorf("the preview of the stored candidate is %s %+v, of the same file uploaded today %s %+v", oldBucket, oldDelta, freshBucket, freshDelta)
	}

	revoked, _, err := mgr.RevokeCandidate(ctx, "alice", fixture.ID, "superseded", "revoke-old", 1)
	if err != nil {
		t.Fatal(err)
	}
	if revoked.State != "revoked" {
		t.Errorf("revoked candidate state = %s", revoked.State)
	}
	unchanged("revoke", revoked)
	again, err := mgr.GetCandidate(ctx, fixture.ID)
	if err != nil {
		t.Fatal(err)
	}
	unchanged("get after revoke", again)
}
