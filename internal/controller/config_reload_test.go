// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

const filesHeldReason = "the controller has failed to load its configuration files and still runs the configuration it loaded before; the step is retried when the files load. To check, find `runtime configuration reload failed` in the controller log and correct what it reports"

const pauseSetHeldReason = "the controller read its configuration files but, at the last try, could not write the node pause set to its store, and still runs the configuration it loaded before; the step is retried when the write succeeds. To check, find `runtime configuration reload failed` in the controller log and check that the store can be reached"

// failReloads records n failed reloads of the same files, as the watcher
// does on n polls.
func failReloads(c *Controller, n int, leader bool) {
	for i := 0; i < n; i++ {
		c.ConfigReloadFailed(context.Background(), "digest-bad", false, time.Now(), leader)
	}
}

// loadWindows installs the loaded configuration with windows, as a good
// reload of the files does.
func loadWindows(t *testing.T, c *Controller, windows ...config.MaintenanceWindow) {
	t.Helper()
	rc := *c.runtimeConfig(context.Background())
	rc.Windows = windows
	if err := c.InstallRuntimeConfig(rc); err != nil {
		t.Fatal(err)
	}
	c.ConfigReloaded()
}

func configNotices(n *recordingNotifier) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, ev := range n.events {
		if ev.Kind == notify.EventConfigNotLoaded {
			count++
		}
	}
	return count
}

// A maintenance window added in files that fail to load is not in force, so
// no step may start under the configuration without it. Once the files load,
// the window holds the step, and when it ends the step runs.
func TestStepIsHeldWhileTheConfigurationFilesDoNotLoad(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	failReloads(c, 2, true)

	id := openOn(t, c, "n1")
	if inc := step(t, c, st, id, 20); inc.State != types.StateEvaluating {
		t.Fatalf("state=%s, want the step held at EVALUATING while the files do not load", inc.State)
	}
	if started := stepStarts(t, c, id); len(started) != 0 {
		t.Fatalf("steps %v started under the earlier configuration, want none", started)
	}
	held := heldRows(t, c, id)
	want := "cordon held by policy " + autoPolicy + ": " + filesHeldReason
	if len(held) != 1 || held[0].Result != want {
		t.Fatalf("held rows %v, want one %q", held, want)
	}
	if held[0].Params["config_reload_failed_since"] == "" {
		t.Fatalf("held row params %v, want when the files failed", held[0].Params)
	}

	now := time.Now()
	loadWindows(t, c, config.MaintenanceWindow{Name: "rack-work", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)})
	if inc := step(t, c, st, id, 20); inc.State != types.StateEvaluating {
		t.Fatalf("state=%s, want the step held by the window the files added", inc.State)
	}
	if started := stepStarts(t, c, id); len(started) != 0 {
		t.Fatalf("steps %v started inside the window, want none", started)
	}

	loadWindows(t, c)
	if inc := step(t, c, st, id, 200); inc.State != types.StateResolved {
		t.Fatalf("state=%s after the window ended, want RESOLVED", inc.State)
	}
}

// One failed poll can be the kubelet swapping the mounted files: the step
// is held all the same, but nothing is recorded or sent until the failure
// repeats on the next poll.
func TestOneFailedReloadHoldsWithoutTellingAnyone(t *testing.T) {
	c, st, notifier := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	failReloads(c, 1, true)

	id := openOn(t, c, "n1")
	step(t, c, st, id, 20)
	if started := stepStarts(t, c, id); len(started) != 0 {
		t.Fatalf("steps %v started after a failed reload, want none", started)
	}
	if held := heldRows(t, c, id); len(held) != 0 {
		t.Fatalf("held rows %v after one failed poll, want none", held)
	}
	if _, failing := c.ConfigReloadFailedAt(); failing {
		t.Fatal("reload failure reported after one failed poll")
	}
	if n := configNotices(notifier); n != 0 {
		t.Fatalf("%d notices after one failed poll, want none", n)
	}

	c.ConfigReloaded()
	if inc := step(t, c, st, id, 200); inc.State != types.StateResolved {
		t.Fatalf("state=%s after the next poll loaded the files, want RESOLVED", inc.State)
	}
	if held := heldRows(t, c, id); len(held) != 0 {
		t.Fatalf("held rows %v, want none for a one-poll failure", held)
	}
}

// A person's approval is kept while the files do not load: the approved step
// waits and runs, without a new approval, once they load.
func TestApprovedStepWaitsForTheConfigurationFiles(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Approval, autoSettings(), 4)
	ctx := context.Background()
	id := openOn(t, c, "n1")
	inc := step(t, c, st, id, 200)
	if inc.State != types.StateAwaitingApproval {
		t.Fatalf("state=%s, want the drain parked for approval", inc.State)
	}
	failReloads(c, 2, true)
	if err := c.DecideApproval(ctx, id, "alice", "cli", types.ApprovalApproved, inc.ApprovalEpoch, "", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		c.reconcile(ctx)
	}
	if inc, _ = st.GetIncident(ctx, id); inc.State != types.StateAwaitingApproval {
		t.Fatalf("state=%s, want the approved drain held while the files do not load", inc.State)
	}
	held := heldRows(t, c, id)
	if want := "drain held: " + filesHeldReason; len(held) != 1 || held[0].Result != want {
		t.Fatalf("held rows %v, want one %q", held, want)
	}
	if started := stepStarts(t, c, id); containsString(started, "alice:drain") {
		t.Fatalf("steps %v, want the approved drain not started", started)
	}

	c.ConfigReloaded()
	for i := 0; i < 20; i++ {
		c.reconcile(ctx)
		waitStepDone(t, c, id)
	}
	if started := stepStarts(t, c, id); !containsString(started, "alice:drain") {
		t.Fatalf("steps %v, want the drain started under alice's approval once the files loaded", started)
	}
}

// blockingCordon holds a cordon until released, so a reload can fail while
// the step runs. A drain fails the test: it must wait for the files.
type blockingCordon struct {
	*autoCloudPlatform
	t                *testing.T
	entered, release chan struct{}
}

func (p blockingCordon) Drain(context.Context, string, platform.DrainOptions) error {
	p.t.Error("a drain ran while the configuration files did not load")
	return nil
}

func (p blockingCordon) CordonForOwner(context.Context, string, string, string) error {
	close(p.entered)
	<-p.release
	return nil
}

// A step that already runs is not stopped by a failed reload; the next step
// waits for the files.
func TestRunningStepFinishesWhenTheConfigurationFilesFail(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	ctx := context.Background()
	cordon := blockingCordon{&autoCloudPlatform{}, t, make(chan struct{}), make(chan struct{})}
	c.platform = cordon
	rc := *c.runtimeConfig(ctx)
	enabled := *rc.SafetyLimits
	enabled.DryRun = false
	rc.SafetyLimits = &enabled
	if err := c.InstallRuntimeConfig(rc); err != nil {
		t.Fatal(err)
	}

	id := openOn(t, c, "n1")
	for i := 0; i < 20 && !c.isInFlight(id); i++ {
		c.reconcile(ctx)
	}
	select {
	case <-cordon.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the cordon did not start")
	}
	failReloads(c, 2, true)
	close(cordon.release)
	waitStepDone(t, c, id)
	step(t, c, st, id, 20)

	_, results := auditActors(t, st, id)
	if !containsString(results, "step complete; evaluating next step") {
		t.Fatalf("audit %q, want the running cordon completed", results)
	}
	held := heldRows(t, c, id)
	if want := "drain held by policy " + autoPolicy + ": " + filesHeldReason; len(held) != 1 || held[0].Result != want {
		t.Fatalf("held rows %v, want the drain after the cordon held for the files", held)
	}
}

// The leader tells people once per set of files that fails, after the
// failure repeats; a standby tells nobody.
func TestConfigurationFilesFailureIsNoticedOncePerFailure(t *testing.T) {
	c, _, notifier := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	ctx := context.Background()
	failReloads(c, 3, false)
	if n := configNotices(notifier); n != 0 {
		t.Fatalf("%d notices from a standby, want none", n)
	}
	if _, failing := c.ConfigReloadFailedAt(); !failing {
		t.Fatal("a repeated failure is not reported on a standby")
	}
	c.ConfigReloaded()

	start := time.Now()
	c.ConfigReloadFailed(ctx, "digest-bad", false, start, true)
	if n := configNotices(notifier); n != 0 {
		t.Fatalf("%d notices after one failed poll, want none", n)
	}
	c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(15*time.Second), true)
	c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(30*time.Second), true)
	if n := configNotices(notifier); n != 1 {
		t.Fatalf("%d notices, want one for the repeated failure", n)
	}
	if since, failing := c.ConfigReloadFailedAt(); !failing || !since.Equal(start) {
		t.Fatalf("failed at %v (%v), want %v, the first failed poll", since, failing, start)
	}
	c.ConfigReloadFailed(ctx, "unreadable", false, start.Add(45*time.Second), true)
	if n := configNotices(notifier); n != 2 {
		t.Fatalf("%d notices, want a second one for files failing another way", n)
	}
	notifier.mu.Lock()
	last := notifier.events[len(notifier.events)-1]
	notifier.mu.Unlock()
	if last.Message != fmt.Sprintf(notify.ConfigNotLoadedMessage, start.UTC().Format(time.RFC3339)) || last.Incident != nil {
		t.Fatalf("notice %+v, want the configuration notice with no incident", last)
	}

	c.ConfigReloaded()
	if _, failing := c.ConfigReloadFailedAt(); failing {
		t.Fatal("reload failure still reported after the files loaded")
	}
}

// An operator-managed installation keeps its own reason: the published
// configuration is the one to wait for.
func TestPublishedConfigurationReasonComesFirst(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	kube := fake.NewSimpleClientset()
	c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
	loadDigest(t, c, "digest-old")
	publishDigest(t, kube, "digest-new")
	failReloads(c, 1, true)

	id := openOn(t, c, "n1")
	step(t, c, st, id, 20)
	held := heldRows(t, c, id)
	want := "cordon held by policy " + autoPolicy + ": the controller has not yet loaded the published configuration; the step is retried when it is loaded. To check, compare source_digest in /api/v1/runtime-config with config-digest in ConfigMap kn-runtime"
	if len(held) != 1 || held[0].Result != want {
		t.Fatalf("held rows %v, want one %q", held, want)
	}
}

// A repeat of a cloud mutation is held for the files as a step is, and says
// what it waits for.
func TestRepeatIsHeldForTheConfigurationFiles(t *testing.T) {
	c, _, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	failReloads(c, 2, true)
	inc := &types.Incident{ID: "i1", Target: types.Target{Node: "n1"}, State: types.StateExecuting}
	hold, err := c.mutationRepeatHold(context.Background(), inc, true, "", recoverymode.RemoveFirst, types.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}
	if waiting, text := hold.heldFor(inc); hold.kind != holdConfig || waiting != "the configuration files to be loaded" || text != "held: "+filesHeldReason {
		t.Fatalf("hold %+v says %q / %q, want it held for the configuration files", hold, waiting, text)
	}
}

// Files that were read but whose node pause set could not be written to the
// store hold a step as files that fail to load do, and the audit row and the
// notice say the write failed. The words follow the last try: files that then
// fail to load are told as such.
func TestStepIsHeldWhileThePauseSetIsNotWritten(t *testing.T) {
	c, st, notifier := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	ctx := context.Background()
	start := time.Now()
	lastNotice := func() notify.NotifyEvent {
		notifier.mu.Lock()
		defer notifier.mu.Unlock()
		return notifier.events[len(notifier.events)-1]
	}

	c.ConfigReloadFailed(ctx, "digest-new", true, start, true)
	if c.ConfigReloadPauseSetNotWritten() {
		t.Fatal("one failed poll reported, want nothing until it repeats")
	}
	c.ConfigReloadFailed(ctx, "digest-new", true, start.Add(15*time.Second), true)
	if !c.ConfigReloadPauseSetNotWritten() {
		t.Fatal("repeated failed write not reported")
	}
	if n := configNotices(notifier); n != 1 {
		t.Fatalf("%d notices, want one", n)
	}
	if got, want := lastNotice().Message, fmt.Sprintf(notify.PauseSetNotWrittenMessage, start.UTC().Format(time.RFC3339)); got != want {
		t.Fatalf("notice %q, want %q", got, want)
	}

	id := openOn(t, c, "n1")
	if inc := step(t, c, st, id, 20); inc.State != types.StateEvaluating {
		t.Fatalf("state=%s, want the step held at EVALUATING while the pause set is not written", inc.State)
	}
	held := heldRows(t, c, id)
	want := "cordon held by policy " + autoPolicy + ": " + pauseSetHeldReason
	if len(held) != 1 || held[0].Result != want || held[0].Params["config_reload_failed_since"] == "" {
		t.Fatalf("held rows %v, want one %q with when the reload failed", held, want)
	}
	inc := &types.Incident{ID: "i1", Target: types.Target{Node: "n1"}, State: types.StateExecuting}
	hold, err := c.mutationRepeatHold(ctx, inc, true, "", recoverymode.RemoveFirst, types.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}
	if waiting, text := hold.heldFor(inc); waiting != "the configuration files to be loaded" || text != "held: "+pauseSetHeldReason {
		t.Fatalf("repeat hold says %q / %q, want it held for the configuration files with the write named", waiting, text)
	}

	c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(30*time.Second), true)
	if c.ConfigReloadPauseSetNotWritten() {
		t.Fatal("files that failed to load at the last try reported as a failed write")
	}
	if got, want := lastNotice().Message, fmt.Sprintf(notify.ConfigNotLoadedMessage, start.UTC().Format(time.RFC3339)); got != want {
		t.Fatalf("notice %q, want %q", got, want)
	}
	// Another reason is another hold: written once holdRowInterval has
	// passed since the first row.
	step(t, c, st, id, 20)
	if held = heldRows(t, c, id); len(held) != 1 {
		t.Fatalf("held rows %v, want no second one within a minute of the first", held)
	}
	ageHoldRow(c, id, holdRowInterval)
	step(t, c, st, id, 20)
	held = heldRows(t, c, id)
	if want := "cordon held by policy " + autoPolicy + ": " + filesHeldReason; len(held) != 2 || held[1].Result != want {
		t.Fatalf("held rows %v, want a second one %q", held, want)
	}

	c.ConfigReloadFailed(ctx, "digest-new", true, start.Add(45*time.Second), true)
	c.ConfigReloaded()
	if c.ConfigReloadPauseSetNotWritten() {
		t.Fatal("failed write still reported after the files loaded")
	}
}

func lastConfigNotice(n *recordingNotifier) notify.NotifyEvent {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.events[len(n.events)-1]
}

// With leader election the leader writes the node pause set apart from
// loading the files. A failed write is told from the second failed try in a
// row, once per failure, without holding a step, and is cleared by a good
// write or by the end of the leadership; a later failure is told again.
func TestLeaderPauseSetWriteFailureIsToldOnceWithoutAHold(t *testing.T) {
	c, st, notifier := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	ctx := context.Background()
	start := time.Now()

	c.PauseSetWriteFailed(ctx, start)
	if _, ok := c.PauseSetNotWrittenSince(); ok {
		t.Fatal("one failed write reported, want nothing until it repeats")
	}
	if n := configNotices(notifier); n != 0 {
		t.Fatalf("%d notices after one failed write, want none", n)
	}
	c.PauseSetWriteFailed(ctx, start.Add(15*time.Second))
	c.PauseSetWriteFailed(ctx, start.Add(30*time.Second))
	if since, ok := c.PauseSetNotWrittenSince(); !ok || !since.Equal(start) {
		t.Fatalf("not written since %v (%v), want %v, the first failed try", since, ok, start)
	}
	if n := configNotices(notifier); n != 1 {
		t.Fatalf("%d notices, want one for the failure", n)
	}
	if got, want := lastConfigNotice(notifier).Message, fmt.Sprintf(notify.PauseSetNotWrittenFilesLoadedMessage, start.UTC().Format(time.RFC3339)); got != want {
		t.Fatalf("notice %q, want %q", got, want)
	}
	if _, failing := c.ConfigReloadFailedAt(); failing || c.ConfigReloadPauseSetNotWritten() {
		t.Fatal("the failed write is reported as a failed reload of the files")
	}

	id := openOn(t, c, "n1")
	if inc := step(t, c, st, id, 200); inc.State != types.StateResolved {
		t.Fatalf("state=%s, want the step not held for the failed write", inc.State)
	}
	if held := heldRows(t, c, id); len(held) != 0 {
		t.Fatalf("held rows %v, want none", held)
	}

	c.PauseSetWriteEnded()
	if _, ok := c.PauseSetNotWrittenSince(); ok {
		t.Fatal("failed write still reported after a good write")
	}
	later := start.Add(time.Hour)
	c.PauseSetWriteFailed(ctx, later)
	if _, ok := c.PauseSetNotWrittenSince(); ok {
		t.Fatal("one failed write after a good one reported, want nothing until it repeats")
	}
	c.PauseSetWriteFailed(ctx, later.Add(15*time.Second))
	if n := configNotices(notifier); n != 2 {
		t.Fatalf("%d notices, want a second one for a new failure", n)
	}
	if got, want := lastConfigNotice(notifier).Message, fmt.Sprintf(notify.PauseSetNotWrittenFilesLoadedMessage, later.UTC().Format(time.RFC3339)); got != want {
		t.Fatalf("notice %q, want %q", got, want)
	}
}

// When the files fail to load while the pause set is not written, only the
// failure of the files is told; the failed write is told once the files load
// again, from when it first failed.
func TestLeaderPauseSetWriteFailureIsNotToldWhileTheFilesFail(t *testing.T) {
	c, _, notifier := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	ctx := context.Background()
	start := time.Now()

	c.ConfigReloadFailed(ctx, "digest-bad", false, start, true)
	c.PauseSetWriteFailed(ctx, start.Add(5*time.Second))
	c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(15*time.Second), true)
	c.PauseSetWriteFailed(ctx, start.Add(20*time.Second))
	if _, ok := c.PauseSetNotWrittenSince(); ok {
		t.Fatal("failed write reported while the files fail to load")
	}
	if n := configNotices(notifier); n != 1 || lastConfigNotice(notifier).Message != fmt.Sprintf(notify.ConfigNotLoadedMessage, start.UTC().Format(time.RFC3339)) {
		t.Fatalf("%d notices, want only the one for the files", n)
	}

	c.ConfigReloaded()
	if _, ok := c.PauseSetNotWrittenSince(); !ok {
		t.Fatal("failed write not reported once the files load")
	}
	if n := configNotices(notifier); n != 1 {
		t.Fatalf("%d notices before the next failed write, want one", n)
	}
	c.PauseSetWriteFailed(ctx, start.Add(35*time.Second))
	if n := configNotices(notifier); n != 2 {
		t.Fatalf("%d notices, want the failed write told", n)
	}
	if got, want := lastConfigNotice(notifier).Message, fmt.Sprintf(notify.PauseSetNotWrittenFilesLoadedMessage, start.Add(5*time.Second).UTC().Format(time.RFC3339)); got != want {
		t.Fatalf("notice %q, want %q", got, want)
	}

	// A failed write already told, then files that fail: the field goes.
	c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(45*time.Second), true)
	if _, ok := c.PauseSetNotWrittenSince(); ok {
		t.Fatal("failed write reported next to a failed reload of the files")
	}
	c.PauseSetWriteFailed(ctx, start.Add(50*time.Second))
	if n := configNotices(notifier); n != 2 {
		t.Fatalf("%d notices, want no other", n)
	}
}
