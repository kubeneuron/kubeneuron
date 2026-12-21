// SPDX-License-Identifier: Apache-2.0

package actionjournal

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func testAction(id string) types.Action {
	return types.Action{
		ID:      id,
		Type:    types.ActionGPUReset,
		Params:  map[string]string{"gpu_index": "0", "boot_id": "boot-a"},
		Timeout: time.Minute,
	}
}

func testResult(id string) types.ActionResult {
	started := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	return types.ActionResult{
		ActionID:   id,
		OK:         true,
		Output:     "reset completed",
		StartedAt:  started,
		FinishedAt: started.Add(time.Second),
	}
}

func openTestJournal(t *testing.T) (*Journal, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "actions.jsonl")
	journal, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	return journal, path
}

func TestJournalWriteAndReopen(t *testing.T) {
	journal, path := openTestJournal(t)
	action := testAction("act-1")
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatalf("RecordReceived() error = %v", err)
	}
	if _, err := journal.MarkRunning(action.ID); err != nil {
		t.Fatalf("MarkRunning() error = %v", err)
	}
	wantResult := testResult(action.ID)
	if _, err := journal.RecordOutcome(action.ID, wantResult); err != nil {
		t.Fatalf("RecordOutcome() error = %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open(reopen) error = %v", err)
	}
	got, ok := reopened.Get(action.ID)
	if !ok {
		t.Fatal("Get() did not retain action after reopen")
	}
	if got.State != StateOutcomeKnown {
		t.Fatalf("state after reopen = %q, want %q", got.State, StateOutcomeKnown)
	}
	if got.Result == nil || *got.Result != wantResult {
		t.Fatalf("result after reopen = %#v, want %#v", got.Result, wantResult)
	}
	if got.Action.ID != action.ID || got.Action.Params["boot_id"] != "boot-a" {
		t.Fatalf("action after reopen = %#v, want retained intent", got.Action)
	}
}

func TestJournalTransitionsAreIdempotentAndRejectConflicts(t *testing.T) {
	journal, _ := openTestJournal(t)
	action := testAction("act-idempotent")

	first, err := journal.RecordReceived(action)
	if err != nil {
		t.Fatalf("first RecordReceived() error = %v", err)
	}
	second, err := journal.RecordReceived(action)
	if err != nil {
		t.Fatalf("second RecordReceived() error = %v", err)
	}
	if second.State != StateReceived || !second.UpdatedAt.Equal(first.UpdatedAt) {
		t.Fatalf("idempotent received = %#v, want original %#v", second, first)
	}

	conflict := testAction(action.ID)
	conflict.Params["gpu_index"] = "1"
	if _, err := journal.RecordReceived(conflict); !errors.Is(err, ErrActionConflict) {
		t.Fatalf("RecordReceived(conflict) error = %v, want ErrActionConflict", err)
	}
	if _, err := journal.MarkRunning(action.ID); err != nil {
		t.Fatalf("first MarkRunning() error = %v", err)
	}
	if state, err := journal.MarkRunning(action.ID); err != nil || state.State != StateRunning {
		t.Fatalf("second MarkRunning() = (%#v, %v), want idempotent running", state, err)
	}

	result := testResult(action.ID)
	if _, err := journal.RecordOutcome(action.ID, result); err != nil {
		t.Fatalf("first RecordOutcome() error = %v", err)
	}
	if state, err := journal.RecordOutcome(action.ID, result); err != nil || state.State != StateOutcomeKnown {
		t.Fatalf("second RecordOutcome() = (%#v, %v), want idempotent known outcome", state, err)
	}
	differentResult := result
	differentResult.Output = "different"
	if _, err := journal.RecordOutcome(action.ID, differentResult); !errors.Is(err, ErrOutcomeConflict) {
		t.Fatalf("RecordOutcome(conflict) error = %v, want ErrOutcomeConflict", err)
	}
	if _, err := journal.MarkReported(action.ID); err != nil {
		t.Fatalf("first MarkReported() error = %v", err)
	}
	if state, err := journal.MarkReported(action.ID); err != nil || state.State != StateReported {
		t.Fatalf("second MarkReported() = (%#v, %v), want idempotent reported", state, err)
	}
	if _, err := journal.MarkRunning(action.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("MarkRunning(reported) error = %v, want ErrInvalidTransition", err)
	}
}

func TestOpenMarksInterruptedRunningActionOutcomeUnknown(t *testing.T) {
	journal, path := openTestJournal(t)
	action := testAction("act-interrupted")
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.MarkRunning(action.ID); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open(reopen) error = %v", err)
	}
	entry, ok := reopened.Get(action.ID)
	if !ok || entry.State != StateOutcomeUnknown {
		t.Fatalf("recovered entry = %#v, found %t; want outcome-unknown", entry, ok)
	}
	if _, err := reopened.MarkRunning(action.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("MarkRunning(recovered unknown) error = %v, want ErrInvalidTransition", err)
	}

	openedAgain, err := Open(path)
	if err != nil {
		t.Fatalf("second Open(reopen) error = %v", err)
	}
	entry, ok = openedAgain.Get(action.ID)
	if !ok || entry.State != StateOutcomeUnknown {
		t.Fatalf("second recovered entry = %#v, found %t; want durable outcome-unknown", entry, ok)
	}
}

func TestClaimSurvivesRecoveryAndIsClearedAfterReport(t *testing.T) {
	journal, path := openTestJournal(t)
	action := testAction("act-claimed-recovery")
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	expiresAt := time.Now().Add(time.Hour).UTC()
	if _, err := journal.SetClaim(action.ID, "lease-original", expiresAt); err != nil {
		t.Fatalf("SetClaim() error = %v", err)
	}
	if _, err := journal.MarkRunning(action.ID); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open(reopen) error = %v", err)
	}
	recoverable := reopened.ListRecoverable()
	if len(recoverable) != 1 {
		t.Fatalf("ListRecoverable() = %#v, want one entry", recoverable)
	}
	entry := recoverable[0]
	if entry.State != StateOutcomeUnknown || entry.LeaseToken != "lease-original" || !entry.LeaseExpiresAt.Equal(expiresAt) {
		t.Fatalf("recovered entry = %#v, want unknown state and original claim", entry)
	}
	if _, err := reopened.MarkReported(action.ID); err != nil {
		t.Fatalf("MarkReported() error = %v", err)
	}
	entry, ok := reopened.Get(action.ID)
	if !ok || entry.LeaseToken != "" || !entry.LeaseExpiresAt.IsZero() {
		t.Fatalf("reported entry = %#v, found %t; want cleared claim", entry, ok)
	}
	if entries := reopened.ListRecoverable(); len(entries) != 0 {
		t.Fatalf("ListRecoverable() after report = %#v, want none", entries)
	}
}

func TestSetClaimReplacesExpiredClaimWithoutChangingOutcome(t *testing.T) {
	journal, _ := openTestJournal(t)
	action := testAction("act-reclaimed")
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.SetClaim(action.ID, "expired-lease", time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("SetClaim(expired) error = %v", err)
	}
	if _, err := journal.MarkRunning(action.ID); err != nil {
		t.Fatal(err)
	}
	result := testResult(action.ID)
	if _, err := journal.RecordOutcome(action.ID, result); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour).UTC()
	entry, err := journal.SetClaim(action.ID, "reclaimed-lease", future)
	if err != nil {
		t.Fatalf("SetClaim(reclaimed) error = %v", err)
	}
	if entry.State != StateOutcomeKnown || entry.Result == nil || *entry.Result != result || entry.LeaseToken != "reclaimed-lease" || !entry.LeaseExpiresAt.Equal(future) {
		t.Fatalf("reclaimed entry = %#v, want known outcome with replacement claim", entry)
	}
}

func TestOpenRecoversCorruptFinalTail(t *testing.T) {
	journal, path := openTestJournal(t)
	action := testAction("act-tail")
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.MarkRunning(action.ID); err != nil {
		t.Fatal(err)
	}
	result := testResult(action.ID)
	if _, err := journal.RecordOutcome(action.ID, result); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"version":1,"entry":"truncated-tail"`); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open(corrupt tail) error = %v", err)
	}
	entry, ok := reopened.Get(action.ID)
	if !ok || entry.State != StateOutcomeKnown || entry.Result == nil || *entry.Result != result {
		t.Fatalf("recovered entry = %#v, found %t; want retained known outcome", entry, ok)
	}
	if _, err := reopened.MarkReported(action.ID); err != nil {
		t.Fatalf("MarkReported() after tail recovery error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "truncated-tail") {
		t.Fatalf("corrupt tail survived rewrite: %q", data)
	}

	// The rewritten file must itself be durable and parseable on the next open.
	if _, err := Open(path); err != nil {
		t.Fatalf("Open(after tail rewrite) error = %v", err)
	}
}

func TestJournalRejectsUnboundedInput(t *testing.T) {
	journal, _ := openTestJournal(t)
	if _, err := journal.RecordReceived(types.Action{ID: "", Type: types.ActionGPUReset}); err == nil {
		t.Fatal("RecordReceived(empty ID) error = nil, want validation error")
	}
	tooLarge := testAction("act-large")
	tooLarge.Params["payload"] = strings.Repeat("x", maxParamBytes+1)
	if _, err := journal.RecordReceived(tooLarge); err == nil {
		t.Fatal("RecordReceived(oversized param) error = nil, want validation error")
	}
}

// reportEntry drives an action through its full lifecycle to reported.
func reportEntry(t *testing.T, j *Journal, id string, known bool) {
	t.Helper()
	if _, err := j.RecordReceived(testAction(id)); err != nil {
		t.Fatalf("RecordReceived(%s): %v", id, err)
	}
	if _, err := j.MarkRunning(id); err != nil {
		t.Fatalf("MarkRunning(%s): %v", id, err)
	}
	if known {
		if _, err := j.RecordOutcome(id, testResult(id)); err != nil {
			t.Fatalf("RecordOutcome(%s): %v", id, err)
		}
	} else {
		if _, err := j.MarkOutcomeUnknown(id); err != nil {
			t.Fatalf("MarkOutcomeUnknown(%s): %v", id, err)
		}
	}
	if _, err := j.MarkReported(id); err != nil {
		t.Fatalf("MarkReported(%s): %v", id, err)
	}
}

func TestCompactReportedDropsOnlyOldAcknowledgedEntries(t *testing.T) {
	journal, path := openTestJournal(t)

	reportEntry(t, journal, "old-known", true)
	reportEntry(t, journal, "old-unknown", false)
	if _, err := journal.RecordReceived(testAction("live")); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.MarkRunning("live"); err != nil {
		t.Fatal(err)
	}

	// Retention 0: every reported entry is older than the cutoff.
	removed, err := journal.CompactReported(0)
	if err != nil {
		t.Fatalf("CompactReported: %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	if _, ok := journal.Get("old-known"); ok {
		t.Fatal("old reported entry must be gone")
	}
	if entry, ok := journal.Get("live"); !ok || entry.State != StateRunning {
		t.Fatalf("live entry must survive compaction untouched: %+v ok=%v", entry, ok)
	}

	// A generous retention keeps fresh reported entries.
	reportEntry(t, journal, "fresh", true)
	if removed, err = journal.CompactReported(time.Hour); err != nil || removed != 0 {
		t.Fatalf("fresh reported entry must not be dropped: removed=%d err=%v", removed, err)
	}

	// The compacted file must reload with identical surviving state.
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen compacted journal: %v", err)
	}
	// Open converts the interrupted running action to outcome-unknown.
	if entry, ok := reopened.Get("live"); !ok || entry.State != StateOutcomeUnknown {
		t.Fatalf("live entry after reopen = %+v ok=%v, want outcome-unknown", entry, ok)
	}
	if entry, ok := reopened.Get("fresh"); !ok || entry.State != StateReported || entry.Result == nil {
		t.Fatalf("fresh reported entry lost by reload: %+v ok=%v", entry, ok)
	}
}

// At the action limit the journal compacts acknowledged history instead of
// wedging permanently; a backlog of live actions still fails closed.
func TestJournalActionLimitCompactsInsteadOfWedging(t *testing.T) {
	oldMax, oldRetention := maxActions, reportedRetention
	maxActions, reportedRetention = 3, 0
	defer func() { maxActions, reportedRetention = oldMax, oldRetention }()

	journal, _ := openTestJournal(t)
	reportEntry(t, journal, "done-1", true)
	reportEntry(t, journal, "done-2", false)
	if _, err := journal.RecordReceived(testAction("live-1")); err != nil {
		t.Fatal(err)
	}

	// Limit reached (3 entries), but two are acknowledged: the next intent
	// must trigger compaction and be accepted.
	if _, err := journal.RecordReceived(testAction("live-2")); err != nil {
		t.Fatalf("journal must compact reported entries at the limit: %v", err)
	}
	if _, ok := journal.Get("done-1"); ok {
		t.Fatal("acknowledged entry must have been compacted away")
	}

	// All-live journal at the limit keeps failing closed.
	if _, err := journal.RecordReceived(testAction("live-3")); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.RecordReceived(testAction("live-4")); err == nil {
		t.Fatal("live backlog at the limit must still be rejected")
	}
}

// RemoveExpiredContent leaves only the ID, the state and the time of what is
// past the journal's own retention, after a restart too, and leaves the file
// alone when there is nothing to remove. The action stays refused.
func TestRemoveExpiredContentKeepsTheActionID(t *testing.T) {
	old := reportedRetention
	defer func() { reportedRetention = old }()

	journal, path := openTestJournal(t)
	secret := testAction("done")
	secret.IncidentID = "incident-secret"
	secret.Params = map[string]string{"param-secret": "value-secret"}
	if _, err := journal.RecordReceived(secret); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.MarkRunning("done"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := journal.RecordOutcome("done", types.ActionResult{ActionID: "done", OK: true, Output: "output-secret", StartedAt: now, FinishedAt: now}); err != nil {
		t.Fatal(err)
	}
	reported, err := journal.MarkReported("done")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.RecordReceived(testAction("live")); err != nil {
		t.Fatal(err)
	}
	unchanged := func(j *Journal, why string) {
		t.Helper()
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if removed, err := j.RemoveExpiredContent(); err != nil || removed != 0 {
			t.Fatalf("%s: removed = %d err=%v, want nothing", why, removed, err)
		}
		if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) {
			t.Fatalf("%s: the file was rewritten (err=%v)", why, err)
		}
	}
	unchanged(journal, "within the retention")

	reportedRetention = 0
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := reopened.RemoveExpiredContent(); err != nil || removed != 1 {
		t.Fatalf("removed = %d err=%v after a restart, want 1", removed, err)
	}
	unchanged(reopened, "already removed")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "secret") || !strings.Contains(string(data), `"done"`) || !strings.Contains(string(data), `"live"`) {
		t.Fatalf("journal file after the clean-up: %s", data)
	}

	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, j := range map[string]*Journal{"same process": reopened, "after a restart": again} {
		if _, err := j.RecordReceived(secret); !errors.Is(err, ErrAlreadyReported) {
			t.Fatalf("%s: the action sent again: err = %v, want ErrAlreadyReported", name, err)
		}
		entry, ok := j.Get("done")
		if !ok || entry.State != StateReported || !entry.UpdatedAt.Equal(reported.UpdatedAt) {
			t.Fatalf("%s: entry = %+v, %v", name, entry, ok)
		}
		if _, err := j.SetClaim("done", "token", time.Now().Add(time.Minute)); err == nil {
			t.Fatalf("%s: the action could be claimed again", name)
		}
	}
	// At a limit the oldest reported entries still make room, as before.
	if removed, err := again.CompactReported(0); err != nil || removed != 1 {
		t.Fatalf("CompactReported = %d, %v", removed, err)
	}
}

// An action the agent refused to start has a known outcome without ever
// running.
func TestReceivedActionCanRecordAKnownOutcomeWithoutRunning(t *testing.T) {
	path := t.TempDir() + "/actions.jsonl"
	j, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	action := types.Action{ID: "refused", Type: types.ActionIdleCheck}
	if _, err := j.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	result := types.ActionResult{ActionID: "refused", OK: false, Error: "not executed: lease too short", StartedAt: now, FinishedAt: now}
	if _, err := j.RecordOutcome("refused", result); err != nil {
		t.Fatalf("received -> outcome known: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("replaying a received -> known journal: %v", err)
	}
	entry, ok := reopened.Get("refused")
	if !ok || entry.State != StateOutcomeKnown || entry.Result == nil || entry.Result.Error != result.Error {
		t.Fatalf("replayed entry = %#v", entry)
	}
}

// TestRefusalSurvivesReopenAndCompaction keeps the refusal code with a result
// the agent posts again after a restart. types.ActionResult leaves the code
// out of its JSON, so without the record's own key a replayed run_diag
// refusal would reach the controller as a plain failed diagnostic.
func TestRefusalSurvivesReopenAndCompaction(t *testing.T) {
	journal, path := openTestJournal(t)
	action := types.Action{ID: "diag-1", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "1"}, Timeout: time.Minute}
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.MarkRunning(action.ID); err != nil {
		t.Fatal(err)
	}
	refused := testResult(action.ID)
	refused.OK, refused.Output, refused.Error = false, "", types.NoDCGMClientMessage
	refused.Refusal = types.RefusalNoDCGMClient
	if _, err := journal.RecordOutcome(action.ID, refused); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.RecordOutcome(action.ID, refused); err != nil {
		t.Fatalf("repeating the same refused outcome = %v, want idempotent", err)
	}

	check := func(stage string) {
		t.Helper()
		reopened, err := Open(path)
		if err != nil {
			t.Fatalf("%s: Open() = %v", stage, err)
		}
		got, ok := reopened.Get(action.ID)
		if !ok || got.Result == nil || *got.Result != refused {
			t.Fatalf("%s: result = %#v, want %#v", stage, got.Result, refused)
		}
	}
	check("reopen")

	// Compaction rewrites every surviving action from its entry.
	reportEntry(t, journal, "old", true)
	if removed, err := journal.CompactReported(0); err != nil || removed != 1 {
		t.Fatalf("CompactReported = %d, %v", removed, err)
	}
	check("compaction")
}

// TestRecordsWithoutRefusalStillLoad covers journals written before the
// record carried a refusal key.
func TestRecordsWithoutRefusalStillLoad(t *testing.T) {
	journal, path := openTestJournal(t)
	reportEntry(t, journal, "plain", true)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"refusal"`) {
		t.Fatalf("a result without a refusal wrote the key:\n%s", data)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reopened.Get("plain"); !ok || got.Result == nil || got.Result.Refusal != "" {
		t.Fatalf("entry = %#v, ok=%v", got, ok)
	}
}

// TestDiagReadingSurvivesReopenAndCompaction keeps the agent's reading of a
// DCGM diagnostic with a result it posts again after a restart:
// types.ActionResult leaves the reading out of its JSON, as the refusal.
func TestDiagReadingSurvivesReopenAndCompaction(t *testing.T) {
	journal, path := openTestJournal(t)
	action := types.Action{ID: "diag-1", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "1"}, Timeout: time.Minute}
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.MarkRunning(action.ID); err != nil {
		t.Fatal(err)
	}
	failed := testResult(action.ID)
	failed.OK, failed.Error = false, "exit status 226"
	failed.Diag = "v1;result=fail;failed=software:29"
	if _, err := journal.RecordOutcome(action.ID, failed); err != nil {
		t.Fatal(err)
	}
	check := func(stage string) {
		t.Helper()
		reopened, err := Open(path)
		if err != nil {
			t.Fatalf("%s: Open() = %v", stage, err)
		}
		got, ok := reopened.Get(action.ID)
		if !ok || got.Result == nil || *got.Result != failed {
			t.Fatalf("%s: result = %#v, want %#v", stage, got.Result, failed)
		}
	}
	check("reopen")
	reportEntry(t, journal, "old", true)
	if removed, err := journal.CompactReported(0); err != nil || removed != 1 {
		t.Fatalf("CompactReported = %d, %v", removed, err)
	}
	check("compaction")
}

// rc2Journal is what the agent of v1.0.0-rc.2 writes for one reported and one
// running action.
const rc2Journal = `{"version":1,"entry":{"action":{"id":"rc2-done","incident_id":"incident-secret","type":"reset_gpu","params":{"param-secret":"value-secret"}},"state":"received","lease_expires_at":"0001-01-01T00:00:00Z","updated_at":"2026-12-01T10:00:00.5Z"}}
{"version":1,"entry":{"action":{"id":"rc2-done","incident_id":"incident-secret","type":"reset_gpu","params":{"param-secret":"value-secret"}},"state":"running","lease_expires_at":"0001-01-01T00:00:00Z","updated_at":"2026-12-01T10:00:00.5Z"}}
{"version":1,"entry":{"action":{"id":"rc2-running","incident_id":"incident-secret","type":"reset_gpu","params":{"param-secret":"value-secret"}},"state":"received","lease_expires_at":"0001-01-01T00:00:00Z","updated_at":"2026-12-01T10:00:00.5Z"}}
{"version":1,"entry":{"action":{"id":"rc2-running","incident_id":"incident-secret","type":"reset_gpu","params":{"param-secret":"value-secret"}},"state":"running","lease_expires_at":"0001-01-01T00:00:00Z","updated_at":"2026-12-01T10:00:00.5Z"}}
{"version":1,"entry":{"action":{"id":"rc2-done","incident_id":"incident-secret","type":"reset_gpu","params":{"param-secret":"value-secret"}},"state":"outcome-known","result":{"action_id":"rc2-done","ok":true,"output":"output-secret","started_at":"2026-12-01T10:00:00.5Z","finished_at":"2026-12-01T10:00:00.5Z"},"lease_expires_at":"0001-01-01T00:00:00Z","updated_at":"2026-12-01T10:00:00.5Z"}}
{"version":1,"entry":{"action":{"id":"rc2-done","incident_id":"incident-secret","type":"reset_gpu","params":{"param-secret":"value-secret"}},"state":"reported","result":{"action_id":"rc2-done","ok":true,"output":"output-secret","started_at":"2026-12-01T10:00:00.5Z","finished_at":"2026-12-01T10:00:00.5Z"},"lease_expires_at":"0001-01-01T00:00:00Z","updated_at":"2026-12-01T10:00:00.5Z"}}
`

// A journal written by v1.0.0-rc.2 gets the same clean-up after an upgrade:
// the content of the reported action goes, its ID stays and is refused, and
// the action that was running, now of unknown outcome, is left whole.
func TestRemoveExpiredContentFromAnRC2Journal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "actions.jsonl")
	if err := os.WriteFile(path, []byte(rc2Journal), 0o600); err != nil {
		t.Fatal(err)
	}
	journal, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	running, ok := journal.Get("rc2-running")
	if !ok || running.State != StateOutcomeUnknown {
		t.Fatalf("running entry = %+v, %v", running, ok)
	}
	if removed, err := journal.RemoveExpiredContent(); err != nil || removed != 1 {
		t.Fatalf("removed = %d err=%v, want 1", removed, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.Contains(line, `"rc2-done"`) && strings.Contains(line, "secret") {
			t.Fatalf("content of the reported action is still there: %s", line)
		}
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.RecordReceived(types.Action{ID: "rc2-done", Type: types.ActionGPUReset}); !errors.Is(err, ErrAlreadyReported) {
		t.Fatalf("the action sent again: err = %v, want ErrAlreadyReported", err)
	}
	if after, ok := reopened.Get("rc2-running"); !ok || !reflect.DeepEqual(after, running) {
		t.Fatalf("running entry after the clean-up = %+v, want %+v", after, running)
	}
}
