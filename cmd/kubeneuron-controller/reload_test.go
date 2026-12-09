// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type failingNodeConfigStore struct {
	store.Store
	err error
}

func TestRunRejectsUnsupportedBareMetalBeforeOpeningState(t *testing.T) {
	err := run(
		slog.New(slog.NewTextHandler(io.Discard, nil)), ":0", agentServerConfig{}, runtimeConfigPaths{},
		"", "baremetal", "", "", false, humanAuth{}, "", false, notifyFiles{},
		false, 0, 0, "", "", "sqlite", "", electionConfig{}, "", "",
	)
	if err == nil || !strings.Contains(err.Error(), "baremetal is not supported") {
		t.Fatalf("baremetal startup error = %v, want a clear unsupported-platform error", err)
	}
}

func TestAlertmanagerWebhookRequiresExplicitInsecureOptIn(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	request := func(api *httpapi.Server) int {
		rec := httptest.NewRecorder()
		api.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
			"/api/v1/webhooks/alertmanager", strings.NewReader(`{"alerts":[]}`)))
		return rec.Code
	}

	secure := httpapi.New(nil)
	if err := configureAlertmanagerWebhook(secure, "", false, log); err != nil {
		t.Fatal(err)
	}
	if got := request(secure); got != http.StatusUnauthorized {
		t.Fatalf("webhook without token or opt-in = %d, want 401", got)
	}

	development := httpapi.New(nil)
	if err := configureAlertmanagerWebhook(development, "", true, log); err != nil {
		t.Fatal(err)
	}
	if got := request(development); got != http.StatusAccepted {
		t.Fatalf("explicit insecure webhook = %d, want 202", got)
	}
	if err := configureAlertmanagerWebhook(httpapi.New(nil), "/token", true, log); err == nil {
		t.Fatal("token file plus insecure opt-in must be rejected")
	}
}

func (s failingNodeConfigStore) ApplyNodeConfigPauses(context.Context, []string) error {
	return s.err
}

// The reloader decides whether to re-apply by hashing the mounted files. It
// must see a content change, must ignore a rewrite that changes nothing, and
// must treat a configured-but-absent optional file as a stable empty rather
// than churning on every poll.
func TestRuntimeConfigDigestDetectsChange(t *testing.T) {
	dir := t.TempDir()
	policies := filepath.Join(dir, "policies.yaml")
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(policies, "safety: {}\n")
	write(filepath.Join(playbooks, "a.yaml"), "name: a\n")

	paths := runtimeConfigPaths{
		policies:  policies,
		playbooks: playbooks,
		windows:   filepath.Join(dir, "windows.yaml"), // absent, optional
	}

	d1, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatal(err)
	}

	// An absent optional file must not make the digest move.
	d2, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatal(err)
	}
	if d1 != d2 {
		t.Fatal("digest must be stable when nothing changed, including an absent optional file")
	}

	// A changed policy file must move the digest.
	write(policies, "safety: {dry_run: true}\n")
	d3, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatal(err)
	}
	if d3 == d1 {
		t.Fatal("digest must change when a config file changes")
	}

	// An added playbook must move the digest too.
	write(filepath.Join(playbooks, "b.yaml"), "name: b\n")
	d4, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatal(err)
	}
	if d4 == d3 {
		t.Fatal("digest must change when a playbook is added")
	}

	// A ConfigMap directory mount is not a plain directory: the kubelet keeps
	// its atomic-update machinery beside the real files as dot-prefixed dirs
	// and symlinks (..data -> ..2026_..._timestamp). Hashing those tried to
	// read a directory and errored, which on a live cluster made the reloader
	// skip forever. The digest must ignore them and stay computable.
	tsDir := filepath.Join(playbooks, "..2026_07_30_17_43_08.111")
	if err := os.MkdirAll(tsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tsDir, "a.yaml"), []byte("name: a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tsDir, filepath.Join(playbooks, "..data")); err != nil {
		t.Fatal(err)
	}
	d5, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatalf("digest must stay computable over a ConfigMap-style directory: %v", err)
	}
	if d5 != d4 {
		t.Fatal("the kubelet's internal ..data/..timestamp entries must not affect the digest")
	}
}

// Applying node pause state is the only runtime-reload operation that can
// fail after every file has parsed. It must happen before installing any live
// settings, otherwise a transient database failure exposes a half-new config.
func TestApplyRuntimeConfigKeepsProfilesWhenNodeConfigStoreFails(t *testing.T) {
	ctx := context.Background()
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", Labels: map[string]string{"accelerator": "nvidia-h100"}}); err != nil {
		t.Fatal(err)
	}
	storeFailure := errors.New("database unavailable")
	ctrl := controller.New(
		failingNodeConfigStore{Store: st, err: storeFailure},
		nil, nil, nil, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	old := config.AcceleratorRuntimeProfile{
		Name:              "old-profile",
		NodeSelector:      map[string]string{"accelerator": "nvidia-h100"},
		Vendor:            types.AcceleratorVendorNVIDIA,
		ProfileDigest:     "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DriverVersion:     "550.54.15",
		RuntimeVersion:    "dcgm-3.3.0",
		ProfileUID:        "profile-old",
		ProfileGeneration: 1,
		MaxReportAge:      config.Duration(time.Minute),
	}
	if err := ctrl.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{old}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "policies.yaml")
	if err := os.WriteFile(policies, []byte(`
policies:
  - match: {class: xid-app}
    playbook: observe
accelerator_profiles:
  - name: new-profile
    node_selector: {accelerator: nvidia-h100}
    vendor: nvidia
    profile_digest: sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
    driver_version: "550.54.15"
    runtime_version: dcgm-3.3.0
    profile_uid: profile-new
    profile_generation: 2
    max_report_age: 1m
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"), []byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err = applyRuntimeConfig(ctx, ctrl, httpapi.New(ctrl), runtimeConfigPaths{policies: policies, playbooks: playbooks}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !errors.Is(err, storeFailure) {
		t.Fatalf("apply runtime config = %v, want node-config store failure", err)
	}
	profile, err := ctrl.AcceleratorObservationProfile(ctx, "node-a", "", types.AcceleratorVendorNVIDIA)
	if err != nil {
		t.Fatal(err)
	}
	if profile == nil || profile.ProfileDigest != old.ProfileDigest {
		t.Fatalf("profile after failed reload = %#v, want old profile %q", profile, old.ProfileDigest)
	}
}

// R12 (review M2): the digest markers feed the CHANGE detector, and a
// playbooks-only edit must therefore reload. Two markers that disagree mean
// the ConfigMaps are mid-sync: publish no identity rather than one that
// describes half of what is loaded.
func TestConfigDigestMarkersDriveReloadAndDisagreementPublishesNothing(t *testing.T) {
	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "runtime.yaml")
	if err := os.WriteFile(policies,
		[]byte("policies:\n  - match: {class: gsp-error}\n    playbook: observe\nsafety: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"),
		[]byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	paths := runtimeConfigPaths{policies: policies, playbooks: playbooks}

	before, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatal(err)
	}
	// A marker landing in the PLAYBOOKS mount alone must move the digest —
	// otherwise a playbooks-only rollout never reloads and the published
	// identity stays wrong forever.
	if err := os.WriteFile(filepath.Join(playbooks, "config-digest"), []byte("abc123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	after, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Fatal("a config-digest marker change must move the reload digest")
	}

	// Only one marker: that is the identity.
	if got := readSourceDigest(paths); got != "abc123" {
		t.Fatalf("source digest = %q, want abc123", got)
	}
	// Markers disagree (mid-sync): no identity at all.
	if err := os.WriteFile(filepath.Join(dir, "config-digest"), []byte("def456\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readSourceDigest(paths); got != "" {
		t.Fatalf("source digest = %q, want empty while the mounts disagree", got)
	}
	// Both agree: identity again.
	if err := os.WriteFile(filepath.Join(dir, "config-digest"), []byte("abc123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readSourceDigest(paths); got != "abc123" {
		t.Fatalf("source digest = %q after both mounts agree, want abc123", got)
	}
}

// R11.3: a successful apply publishes the operator-compiled snapshot digest
// (the "config-digest" file beside the mounted config) as the loaded-config
// identity — on readyz, and only after everything parsed. An absent file is
// a file-based deployment, not an error.
func TestApplyRuntimeConfigPublishesSourceDigest(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "runtime.yaml")
	if err := os.WriteFile(policies,
		[]byte("policies:\n  - match: {class: gsp-error}\n    playbook: observe\nsafety: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"),
		[]byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctrl := controller.New(st, nil, nil, nil, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	api := httpapi.New(ctrl)
	paths := runtimeConfigPaths{policies: policies, playbooks: playbooks}
	logSink := slog.New(slog.NewTextHandler(io.Discard, nil))

	readyz := func() string {
		rec := httptest.NewRecorder()
		api.Routes().ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
		return rec.Body.String()
	}

	// No digest file: identity absent, readyz stays plain.
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err != nil {
		t.Fatal(err)
	}
	if got := readyz(); got != "ready" {
		t.Fatalf("readyz without digest = %q, want plain ready", got)
	}

	// Digest file present: identity published on readyz.
	if err := os.WriteFile(filepath.Join(dir, "config-digest"), []byte("abc123def456\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err != nil {
		t.Fatal(err)
	}
	if got := readyz(); got != "ready config=abc123def456" {
		t.Fatalf("readyz with digest = %q", got)
	}

	// A failed apply must NOT advance the published identity.
	if err := os.WriteFile(filepath.Join(dir, "config-digest"), []byte("NEWDIGEST\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "broken.yaml"), []byte("name: [unparsable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err == nil {
		t.Fatal("apply with a broken playbook must fail")
	}
	if got := readyz(); got != "ready config=abc123def456" {
		t.Fatalf("readyz after failed apply = %q, want the previous identity retained", got)
	}
}

// TestReloadAppliesExecutionMode is the defect a real-cluster cordon phase
// found on its first successful run.
//
// The operator deliberately keeps the config-digest OFF the controller's pod
// template, so an ordinary configuration change reloads in place instead of
// rolling the Deployment — which under leader election would deadlock. But the
// reload never re-applied the safety gate's dry-run flag: it was read once, at
// process start, and `SetDryRun` had no caller anywhere in the tree.
//
// So `spec.safety.executionMode` did nothing to a running controller. Both
// directions are wrong and the second is dangerous: switching DryRun→Enabled
// left an installation that believes it is armed executing nothing, and
// switching Enabled→DryRun — the lever an operator reaches for to STOP damage
// — left it executing.
func TestReloadAppliesExecutionMode(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"),
		[]byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "runtime.yaml")
	write := func(dryRun bool, remediations int) {
		t.Helper()
		body := fmt.Sprintf(
			"policies:\n  - match: {class: gsp-error}\n    playbook: observe\n"+
				"safety:\n  dry_run: %t\n  max_concurrent_remediations: %d\n"+
				"  destructive_execution_node_selector: {pool: gpu-a}\n",
			dryRun, remediations)
		if err := os.WriteFile(policies, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 2, DryRun: true})
	ctrl := controller.New(st, nil, nil, gate, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	api := httpapi.New(ctrl)
	paths := runtimeConfigPaths{policies: policies, playbooks: playbooks}
	logSink := slog.New(slog.NewTextHandler(io.Discard, nil))

	// The operator switches the installation to Enabled.
	write(false, 4)
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err != nil {
		t.Fatal(err)
	}
	if gate.DryRun() {
		t.Fatal("executionMode: Enabled reloaded, but the gate is still in dry-run; " +
			"the installation believes it is armed and executes nothing")
	}

	// And back — the lever an operator pulls to stop damage.
	write(true, 4)
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err != nil {
		t.Fatal(err)
	}
	if !gate.DryRun() {
		t.Fatal("executionMode: DryRun reloaded, but the gate is still executing; " +
			"the documented way to stop remediation does not stop it")
	}
}

// A reload that cannot be read strictly changes nothing, and a reload whose
// file omits dry_run goes to dry-run, never to execution.
func TestReloadFailsClosedOnBadOrIncompletePolicies(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"),
		[]byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "runtime.yaml")
	write := func(safety string) {
		t.Helper()
		body := "policies:\n  - match: {class: gsp-error}\n    playbook: observe\n" + safety
		if err := os.WriteFile(policies, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 2, DryRun: true})
	ctrl := controller.New(st, nil, nil, gate, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	api := httpapi.New(ctrl)
	paths := runtimeConfigPaths{policies: policies, playbooks: playbooks}
	logSink := slog.New(slog.NewTextHandler(io.Discard, nil))

	write("safety:\n  dry_run: false\n  destructive_execution_node_selector: {pool: gpu-a}\n")
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err != nil {
		t.Fatal(err)
	}
	if gate.DryRun() {
		t.Fatal("explicit dry_run: false did not enable execution")
	}

	// A misspelt key is rejected and the running configuration is kept.
	write("safety:\n  dryRun: true\n  dry_run: false\n  destructive_execution_node_selector: {pool: gpu-a}\n")
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err == nil {
		t.Fatal("a policies file with an unknown key was applied")
	}
	if gate.DryRun() {
		t.Fatal("a rejected reload changed the running execution mode")
	}

	// Live with no selector is refused; the running (live, confined)
	// configuration is kept rather than widened to every node.
	write("safety:\n  dry_run: false\n")
	err = applyRuntimeConfig(ctx, ctrl, api, paths, logSink)
	if err == nil || !strings.Contains(err.Error(), "destructive_execution_node_selector is empty") {
		t.Fatalf("reload of a live config without a selector = %v, want a refusal", err)
	}
	if gate.DryRun() {
		t.Fatal("a rejected reload changed the running execution mode")
	}
	write("safety:\n  dry_run: false\n  destructive_execution_all_nodes: true\n")
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err != nil {
		t.Fatalf("an explicit all-nodes entry must load: %v", err)
	}

	// A file that omits the key is dry-run.
	write("safety:\n  max_concurrent_remediations: 2\n")
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err != nil {
		t.Fatal(err)
	}
	if !gate.DryRun() {
		t.Fatal("a policies file without dry_run enabled execution")
	}
}

// The file plane enforces the same forced-approval rule as the CRD compiler,
// on start and on reload: a playbook that reboots without approval is refused.
func TestReloadRefusesPlaybookThatRebootsWithoutApproval(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	book := func(approval string) {
		t.Helper()
		body := "name: reboot-now\ntarget: node\nsteps:\n  - name: reboot\n    action: agent.reboot\n" + approval
		if err := os.WriteFile(filepath.Join(playbooks, "reboot-now.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	policies := filepath.Join(dir, "runtime.yaml")
	const policyText = "policies:\n  - match: {class: fell-off-bus}\n    playbook: reboot-now\n"
	if err := os.WriteFile(policies, []byte(policyText), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 2, DryRun: true})
	ctrl := controller.New(st, nil, nil, gate, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	api := httpapi.New(ctrl)
	paths := runtimeConfigPaths{policies: policies, playbooks: playbooks}
	logSink := slog.New(slog.NewTextHandler(io.Discard, nil))

	book("    approval: required\n")
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err == nil || !strings.Contains(err.Error(), "node_level_actions is disabled") {
		t.Fatalf("expected refusal without node-level opt-in, got %v", err)
	}
	if err := os.WriteFile(policies, []byte("safety: {node_level_actions: true}\n"+policyText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err != nil {
		t.Fatalf("an approved reboot must load: %v", err)
	}
	book("")
	err = applyRuntimeConfig(ctx, ctrl, api, paths, logSink)
	if err == nil || !strings.Contains(err.Error(), "approval: required") {
		t.Fatalf("reload of an unapproved reboot = %v, want a refusal", err)
	}
	// A misspelt key is an error, not a silent "no approval" (#43).
	book("    approve: required\n")
	err = applyRuntimeConfig(ctx, ctrl, api, paths, logSink)
	if err == nil || !strings.Contains(err.Error(), "field approve not found") {
		t.Fatalf("reload of a playbook with a misspelt key = %v, want a refusal naming it", err)
	}
}

func TestStandbyRuntimeReloadDoesNotWriteLeaderOwnedNodePauses(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"),
		[]byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "policies.yaml")
	if err := os.WriteFile(policies, []byte("policies:\n  - match: {class: gsp-error}\n    playbook: observe\nsafety: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nodeConfigs := filepath.Join(dir, "nodes.yaml")
	if err := os.WriteFile(nodeConfigs, []byte("nodes:\n  - node_name: leader-intent\n    paused: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.ApplyNodeConfigPauses(ctx, []string{"old-leader-intent"}); err != nil {
		t.Fatal(err)
	}
	ctrl := controller.New(st, nil, nil, nil, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	api := httpapi.New(ctrl)
	paths := runtimeConfigPaths{policies: policies, playbooks: playbooks, nodeConfigs: nodeConfigs}
	logSink := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := applyRuntimeConfigWithNodePauses(ctx, ctrl, api, paths, logSink, false); err != nil {
		t.Fatalf("standby reload: %v", err)
	}
	old, err := st.GetNode(ctx, "old-leader-intent")
	if err != nil || !old.Paused {
		t.Fatalf("standby changed leader pause = %+v, %v; want retained paused node", old, err)
	}
	if _, err := st.GetNode(ctx, "leader-intent"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("standby created configured node = %v, want ErrNotFound", err)
	}

	if err := applyRuntimeConfigWithNodePauses(ctx, ctrl, api, paths, logSink, true); err != nil {
		t.Fatalf("leader reload: %v", err)
	}
	old, err = st.GetNode(ctx, "old-leader-intent")
	if err != nil || old.Paused {
		t.Fatalf("leader did not replace old pause set = %+v, %v", old, err)
	}
	current, err := st.GetNode(ctx, "leader-intent")
	if err != nil || !current.Paused {
		t.Fatalf("leader pause set = %+v, %v; want leader-intent paused", current, err)
	}
}

// A poll whose files fail to load, by content or by read, keeps the digest in
// force and has the controller hold steps; the failure is told once it
// repeats, and cleared by the next good load or by the files going back.
func TestReloadThatFailsHoldsStepsUntilTheFilesLoad(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "runtime.yaml")
	if err := os.WriteFile(policies,
		[]byte("policies:\n  - match: {class: gsp-error}\n    playbook: observe\nsafety: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"),
		[]byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	windows := filepath.Join(dir, "windows.yaml")
	if err := os.WriteFile(windows, []byte("windows: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctrl := controller.New(st, nil, nil, nil, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	api := httpapi.New(ctrl)
	paths := runtimeConfigPaths{policies: policies, playbooks: playbooks, windows: windows}
	var logged strings.Builder
	logSink := slog.New(slog.NewTextHandler(&logged, nil))
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err != nil {
		t.Fatal(err)
	}
	loaded, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatal(err)
	}
	poll := func() string {
		return reloadRuntimeConfig(ctx, ctrl, api, paths, logSink, false, true, loaded)
	}
	failing := func() bool {
		_, failing := ctrl.ConfigReloadFailedAt()
		return failing
	}

	if err := os.WriteFile(windows, []byte("windows:\n  - {name: w, starts_at: 2026-01-02T00:00:00Z, ends_at: 2026-01-01T00:00:00Z}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := poll(); got != loaded || failing() {
		t.Fatalf("one failed poll: digest %q, failure told %v; want the loaded digest and nothing told yet", got, failing())
	}
	if got := poll(); got != loaded || !failing() {
		t.Fatalf("repeated failed poll: digest %q, failure told %v; want the loaded digest and the failure told", got, failing())
	}
	if !strings.Contains(logged.String(), "runtime configuration reload failed") {
		t.Fatalf("log %q, want the failure named", logged.String())
	}

	if err := os.WriteFile(windows, []byte("windows:\n  - {name: w, starts_at: 2026-01-01T00:00:00Z, ends_at: 2026-01-02T00:00:00Z}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if loaded = poll(); failing() {
		t.Fatal("failure still told after the corrected files loaded")
	}

	// Unreadable files: the digest cannot be taken, which holds steps too.
	if err := os.Chmod(windows, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(windows, 0o644) })
	if _, err := os.ReadFile(windows); err == nil {
		t.Skip("the file stays readable, as for root")
	}
	logged.Reset()
	poll()
	if got := poll(); got != loaded || !failing() {
		t.Fatalf("unreadable files: digest %q, failure told %v; want the loaded digest and the failure told", got, failing())
	}
	if !strings.Contains(logged.String(), "runtime configuration reload failed") {
		t.Fatalf("log %q, want the unreadable files named", logged.String())
	}
	if err := os.Chmod(windows, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := poll(); got != loaded || failing() {
		t.Fatalf("files readable again: digest %q, failure told %v; want the loaded digest and nothing told", got, failing())
	}
}

type switchableNodeConfigStore struct {
	store.Store
	err *error
}

func (s switchableNodeConfigStore) ApplyNodeConfigPauses(ctx context.Context, paused []string) error {
	if *s.err != nil {
		return *s.err
	}
	return s.Store.ApplyNodeConfigPauses(ctx, paused)
}

// Without leader election a reload writes the node pause set before the new
// files are in force; when that write fails, the controller says the files
// were read but the pause set was not written, and goes back to saying the
// files failed to load when, at the last try, they did not load.
func TestReloadThatCannotWriteThePauseSetSaysSo(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "runtime.yaml")
	if err := os.WriteFile(policies,
		[]byte("policies:\n  - match: {class: gsp-error}\n    playbook: observe\nsafety: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"),
		[]byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	windows := filepath.Join(dir, "windows.yaml")
	if err := os.WriteFile(windows, []byte("windows: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var storeErr error
	ctrl := controller.New(switchableNodeConfigStore{Store: st, err: &storeErr}, nil, nil, nil, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	api := httpapi.New(ctrl)
	paths := runtimeConfigPaths{policies: policies, playbooks: playbooks, windows: windows}
	logSink := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := applyRuntimeConfig(ctx, ctrl, api, paths, logSink); err != nil {
		t.Fatal(err)
	}
	loaded, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatal(err)
	}
	poll := func() string {
		return reloadRuntimeConfig(ctx, ctrl, api, paths, logSink, true, true, loaded)
	}
	state := func() (failing, pauseSet bool) {
		_, failing = ctrl.ConfigReloadFailedAt()
		return failing, ctrl.ConfigReloadPauseSetNotWritten()
	}
	writeWindows := func(body string) {
		t.Helper()
		if err := os.WriteFile(windows, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const good = "windows:\n  - {name: w, starts_at: 2026-01-01T00:00:00Z, ends_at: 2026-01-02T00:00:00Z}\n"
	const bad = "windows:\n  - {name: w, starts_at: 2026-01-02T00:00:00Z, ends_at: 2026-01-01T00:00:00Z}\n"

	storeErr = errors.New("database unavailable")
	err = applyRuntimeConfigWithNodePauses(ctx, ctrl, api, paths, logSink, true)
	if !errors.Is(err, storeErr) || !errors.As(err, new(pauseSetNotWrittenError)) {
		t.Fatalf("apply with the store down = %v, want the store error as a pause set not written", err)
	}

	writeWindows(good)
	poll()
	if got := poll(); got != loaded {
		t.Fatalf("store down: digest %q, want the loaded one", got)
	}
	if failing, pauseSet := state(); !failing || !pauseSet {
		t.Fatalf("store down: failing %v, pause set not written %v; want both", failing, pauseSet)
	}

	writeWindows(bad)
	poll()
	if failing, pauseSet := state(); !failing || pauseSet {
		t.Fatalf("files bad, store down: failing %v, pause set not written %v; want failing files", failing, pauseSet)
	}

	writeWindows(good)
	poll()
	if failing, pauseSet := state(); !failing || !pauseSet {
		t.Fatalf("files good again, store down: failing %v, pause set not written %v; want both", failing, pauseSet)
	}

	storeErr = nil
	if got := poll(); got == loaded {
		t.Fatal("store back: the new files were not loaded")
	}
	if failing, pauseSet := state(); failing || pauseSet {
		t.Fatalf("store back: failing %v, pause set not written %v; want neither", failing, pauseSet)
	}
}

type countingNodeConfigStore struct {
	switchableNodeConfigStore
	writes *int
}

func (s countingNodeConfigStore) ApplyNodeConfigPauses(ctx context.Context, paused []string) error {
	*s.writes++
	return s.switchableNodeConfigStore.ApplyNodeConfigPauses(ctx, paused)
}

// With leader election the leader writes the node pause set apart from the
// reload of the files. When that write fails, a standby tells nothing; the
// leader tells it from the second failed try in a row, once, tries the write
// again also when the files go back to the set written last, so a pause added
// and removed meanwhile stops holding once the store takes the write, and
// clears it after a good write or when its leadership ends. A healthy pass over
// unchanged files writes nothing.
func TestLeaderPauseSetWriteFailureIsToldOnceAndRetried(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"),
		[]byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "policies.yaml")
	if err := os.WriteFile(policies, []byte("policies:\n  - match: {class: gsp-error}\n    playbook: observe\nsafety:\n  dry_run: false\n  destructive_execution_all_nodes: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nodeConfigs := filepath.Join(dir, "nodes.yaml")
	writeNodes := func(body string) {
		t.Helper()
		if err := os.WriteFile(nodeConfigs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const one = "nodes:\n  - node_name: n-a\n    paused: true\n"
	const two = one + "  - node_name: n-b\n    paused: true\n"
	writeNodes(one)

	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var storeErr error
	writes := 0
	shared := countingNodeConfigStore{switchableNodeConfigStore{Store: st, err: &storeErr}, &writes}
	logSink := slog.New(slog.NewTextHandler(io.Discard, nil))
	leaderNotices, standbyNotices := &countingNotifier{}, &countingNotifier{}
	leader := controller.New(shared, nil, nil, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1}), nil, nil, nil, leaderNotices, logSink)
	standby := controller.New(shared, nil, nil, nil, nil, nil, nil, standbyNotices, logSink)
	paths := runtimeConfigPaths{policies: policies, playbooks: playbooks, nodeConfigs: nodeConfigs}
	if err := applyRuntimeConfigWithNodePauses(ctx, leader, httpapi.New(leader), paths, logSink, true); err != nil {
		t.Fatal(err)
	}
	standbyAPI := httpapi.New(standby)
	if err := applyRuntimeConfigWithNodePauses(ctx, standby, standbyAPI, paths, logSink, false); err != nil {
		t.Fatal(err)
	}
	loaded, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatal(err)
	}
	written, err := nodeConfigDigest(nodeConfigs)
	if err != nil {
		t.Fatal(err)
	}
	notices := func(n *countingNotifier) int {
		n.mu.Lock()
		defer n.mu.Unlock()
		return len(n.events)
	}
	for _, node := range []string{"n-a", "n-b"} {
		if err := st.UpsertNode(ctx, &types.Node{Name: node, UID: node + "-uid", AgentLastSeen: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	holds := func(node string) bool {
		t.Helper()
		s, err := leader.BuildDecisionSnapshot(ctx, node, decision.Request{Class: decision.ActionDiagnostic})
		if err != nil {
			t.Fatal(err)
		}
		return s.HealthCheckStopReason == decision.HealthCheckNodePaused
	}
	paused := func(node string) bool {
		t.Helper()
		got, err := st.GetNode(ctx, node)
		if errors.Is(err, store.ErrNotFound) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		return got.Paused
	}

	before := writes
	if last, failed := reloadNodeConfigPauses(ctx, leader, nodeConfigs, logSink, written, false); last != written || failed || writes != before {
		t.Fatalf("healthy pass, files unchanged: digest moved %v, failed %v, %d writes; want none", last != written, failed, writes-before)
	}

	storeErr = errors.New("database unavailable")
	writeNodes(two)
	for i := 0; i < 3; i++ {
		loaded = reloadRuntimeConfig(ctx, standby, standbyAPI, paths, logSink, false, false, loaded)
	}
	if _, ok := standby.PauseSetNotWrittenSince(); ok || notices(standbyNotices) != 0 {
		t.Fatalf("standby: not written reported %v, %d notices; want neither", ok, notices(standbyNotices))
	}
	if _, failing := standby.ConfigReloadFailedAt(); failing {
		t.Fatal("standby reports a failed reload of the files")
	}

	last, failed := reloadNodeConfigPauses(ctx, leader, nodeConfigs, logSink, written, false)
	if _, ok := leader.PauseSetNotWrittenSince(); last != written || !failed || ok {
		t.Fatalf("one failed write: digest moved %v, failed %v, reported %v; want failed, not reported", last != written, failed, ok)
	}
	for i := 0; i < 2; i++ {
		last, failed = reloadNodeConfigPauses(ctx, leader, nodeConfigs, logSink, last, failed)
	}
	if _, ok := leader.PauseSetNotWrittenSince(); !ok || notices(leaderNotices) != 1 {
		t.Fatalf("three failed writes: reported %v, %d notices; want reported and one notice", ok, notices(leaderNotices))
	}
	if ev := leaderNotices.events[0]; ev.Kind != notify.EventConfigNotLoaded || !strings.Contains(ev.Message, "has failed to write the node pause set to its store since") {
		t.Fatalf("notice %+v, want the failed write told", ev)
	}
	if !holds("n-a") || !holds("n-b") {
		t.Fatalf("store down: n-a holds %v, n-b holds %v; want the added pause in force", holds("n-a"), holds("n-b"))
	}

	// The files go back to the set written last: the write is still tried.
	writeNodes(one)
	last, failed = reloadNodeConfigPauses(ctx, leader, nodeConfigs, logSink, last, failed)
	if _, ok := leader.PauseSetNotWrittenSince(); !failed || !ok || !holds("n-b") {
		t.Fatalf("files back, store down: failed %v, reported %v, n-b holds %v; want all", failed, ok, holds("n-b"))
	}
	storeErr = nil
	before = writes
	last, failed = reloadNodeConfigPauses(ctx, leader, nodeConfigs, logSink, last, failed)
	if writes != before+1 || holds("n-b") || !holds("n-a") {
		t.Fatalf("store back: %d writes, n-b holds %v, n-a holds %v; want one write and only n-a held", writes-before, holds("n-b"), holds("n-a"))
	}
	if _, ok := leader.PauseSetNotWrittenSince(); last != written || failed || ok {
		t.Fatalf("store back: digest written %v, failed %v, reported %v; want written and nothing reported", last == written, failed, ok)
	}
	if !paused("n-a") || paused("n-b") {
		t.Fatalf("store pause set n-a %v, n-b %v; want only n-a", paused("n-a"), paused("n-b"))
	}
	if notices(leaderNotices) != 1 {
		t.Fatalf("%d notices, want still one", notices(leaderNotices))
	}

	// A failure told, then the leadership ends: the state goes with it.
	storeErr = errors.New("database unavailable")
	writeNodes(two)
	for i := 0; i < 2; i++ {
		last, failed = reloadNodeConfigPauses(ctx, leader, nodeConfigs, logSink, last, failed)
	}
	if _, ok := leader.PauseSetNotWrittenSince(); !ok || notices(leaderNotices) != 2 {
		t.Fatalf("new failure: reported %v, %d notices; want reported and a second notice", ok, notices(leaderNotices))
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	watchNodeConfigPauses(ended, leader, nodeConfigs, logSink)
	if _, ok := leader.PauseSetNotWrittenSince(); ok {
		t.Fatal("failed write still reported after the leadership ended")
	}
}

// Without leader election a reload whose node pause set was not written is
// applied again while that failure lasts, also when the files went back to
// the ones in force: a pause added and removed again while the store failed
// stops holding once the store takes the write. A healthy poll over unchanged
// files applies nothing, and files that failed to load and went back are not
// applied again.
func TestReloadAfterAFailedPauseSetWriteIsAppliedAgain(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	playbooks := filepath.Join(dir, "playbooks")
	if err := os.MkdirAll(playbooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(playbooks, "observe.yaml"),
		[]byte("name: observe\ntarget: gpu\nsteps:\n  - name: observe\n    action: notify.observe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	policies := filepath.Join(dir, "policies.yaml")
	if err := os.WriteFile(policies, []byte("policies:\n  - match: {class: gsp-error}\n    playbook: observe\nsafety:\n  dry_run: false\n  destructive_execution_all_nodes: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	windows := filepath.Join(dir, "windows.yaml")
	const goodWindows = "windows: []\n"
	const badWindows = "windows:\n  - {name: w, starts_at: 2026-01-02T00:00:00Z, ends_at: 2026-01-01T00:00:00Z}\n"
	write(windows, goodWindows)
	nodeConfigs := filepath.Join(dir, "nodes.yaml")
	const one = "nodes:\n  - node_name: n-a\n    paused: true\n"
	const two = one + "  - node_name: n-b\n    paused: true\n"
	write(nodeConfigs, one)

	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var storeErr error
	writes := 0
	logSink := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctrl := controller.New(countingNodeConfigStore{switchableNodeConfigStore{Store: st, err: &storeErr}, &writes},
		nil, nil, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1}), nil, nil, nil, nil, logSink)
	api := httpapi.New(ctrl)
	paths := runtimeConfigPaths{policies: policies, playbooks: playbooks, windows: windows, nodeConfigs: nodeConfigs}
	if err := applyRuntimeConfigWithNodePauses(ctx, ctrl, api, paths, logSink, true); err != nil {
		t.Fatal(err)
	}
	loaded, err := runtimeConfigDigest(paths)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range []string{"n-a", "n-b"} {
		if err := st.UpsertNode(ctx, &types.Node{Name: node, UID: node + "-uid", AgentLastSeen: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	holds := func(node string) bool {
		t.Helper()
		s, err := ctrl.BuildDecisionSnapshot(ctx, node, decision.Request{Class: decision.ActionDiagnostic})
		if err != nil {
			t.Fatal(err)
		}
		return s.HealthCheckStopReason == decision.HealthCheckNodePaused
	}
	poll := func() {
		t.Helper()
		if got := reloadRuntimeConfig(ctx, ctrl, api, paths, logSink, true, true, loaded); got != loaded {
			t.Fatalf("poll moved the digest in force to %q", got)
		}
	}
	state := func() (failing, pauseSet bool) {
		_, failing = ctrl.ConfigReloadFailedAt()
		return failing, ctrl.ConfigReloadPauseSetNotWritten()
	}

	before := writes
	poll()
	if writes != before {
		t.Fatalf("healthy poll, files unchanged: %d writes, want none", writes-before)
	}

	storeErr = errors.New("database unavailable")
	write(nodeConfigs, two)
	poll()
	if !holds("n-b") {
		t.Fatal("pause added, store down: n-b does not hold")
	}

	// The files go back to the ones in force after one failed write, while
	// the store is still down: the write is tried again.
	write(nodeConfigs, one)
	before = writes
	poll()
	if writes != before+1 || !holds("n-b") {
		t.Fatalf("files back, store down: %d writes, n-b holds %v; want a write tried and n-b held", writes-before, holds("n-b"))
	}
	if failing, pauseSet := state(); !failing || !pauseSet {
		t.Fatalf("files back, store down: failing %v, pause set not written %v; want both told", failing, pauseSet)
	}

	storeErr = nil
	before = writes
	poll()
	if failing, pauseSet := state(); writes != before+1 || failing || pauseSet {
		t.Fatalf("store back: %d writes, failing %v, pause set not written %v; want one write and nothing told", writes-before, failing, pauseSet)
	}
	if holds("n-b") || !holds("n-a") {
		t.Fatalf("store back: n-b holds %v, n-a holds %v; want only n-a held", holds("n-b"), holds("n-a"))
	}
	before = writes
	poll()
	if writes != before {
		t.Fatalf("poll after the good write: %d writes, want none", writes-before)
	}

	// Files that fail to load and go back are not applied again.
	write(windows, badWindows)
	poll()
	poll()
	if failing, pauseSet := state(); !failing || pauseSet {
		t.Fatalf("files bad: failing %v, pause set not written %v; want failing files", failing, pauseSet)
	}
	write(windows, goodWindows)
	before = writes
	poll()
	if failing, _ := state(); writes != before || failing {
		t.Fatalf("files back after a failed load: %d writes, failing %v; want none and nothing told", writes-before, failing)
	}
}
