// SPDX-License-Identifier: Apache-2.0

// Package actionjournal provides a small, crash-safe local write-ahead log
// for agent actions. It records the intent before an action may start and the
// outcome before that outcome is sent to the controller.
//
// The journal is deliberately conservative during recovery: an action that
// was durably marked running is changed to outcome-unknown when the agent
// reopens the journal. A caller must not execute that action again
// automatically, because the previous process may have completed a
// destructive host operation immediately before it crashed.
package actionjournal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	journalVersion = 1

	// The journal is for the small set of in-flight and recently completed
	// remediation actions on one node. These limits make a corrupt or
	// hostile local file unable to consume unbounded memory on agent startup.
	maxRecordBytes     = 128 << 10
	maxActionIDBytes   = 256
	maxActionTypeBytes = 128
	maxParams          = 128
	maxParamBytes      = 4 << 10
	maxResultTextBytes = 64 << 10
	maxLeaseTokenBytes = 4 << 10
)

// Size limits and the reported-entry retention are variables only so tests
// can exercise the exhaustion and compaction paths without 10k fsyncs; the
// production values are fixed at init.
var (
	maxJournalBytes int64 = 64 << 20
	maxActions            = 10_000

	// reportedRetention bounds how long acknowledged (reported) entries keep
	// their content (RemoveExpiredContent), and how long they are kept at all
	// once the journal is at a limit. It must comfortably exceed any
	// redelivery/lease window; a dropped reported entry makes a very late
	// duplicate delivery look like a fresh action.
	reportedRetention = 24 * time.Hour
)

var (
	// ErrNotFound means the journal has no intent record for an action ID.
	ErrNotFound = errors.New("action journal entry not found")
	// ErrActionConflict means an action ID was reused for a different intent.
	ErrActionConflict = errors.New("action journal action ID conflicts with existing intent")
	// ErrAlreadyReported indicates an action whose outcome was reported and
	// whose content the journal has removed since. It must not run again.
	ErrAlreadyReported = errors.New("action was already reported to the controller")
	// ErrOutcomeConflict means a completed action was given a different result.
	ErrOutcomeConflict = errors.New("action journal outcome conflicts with existing outcome")
	// ErrInvalidTransition means the requested state cannot follow the entry's
	// durable state.
	ErrInvalidTransition = errors.New("action journal invalid state transition")
)

// State is an action's durable execution state.
type State string

const (
	// StateReceived records a controller action before the agent starts it.
	StateReceived State = "received"
	// StateRunning records that execution may have begun. It is the point at
	// which recovery must assume the outcome is unknown after a crash.
	StateRunning State = "running"
	// StateOutcomeKnown records a local executor result.
	StateOutcomeKnown State = "outcome-known"
	// StateOutcomeUnknown records that an interrupted action must not be
	// retried automatically.
	StateOutcomeUnknown State = "outcome-unknown"
	// StateReported records that either a known or unknown outcome was
	// acknowledged by the controller.
	StateReported State = "reported"
)

// Entry is the most recent durable record for one action. Result is present
// for a known outcome and remains present after that outcome is reported.
// A reported entry with a nil Result represents a reported unknown outcome.
type Entry struct {
	Action         types.Action        `json:"action"`
	State          State               `json:"state"`
	Result         *types.ActionResult `json:"result,omitempty"`
	LeaseToken     string              `json:"lease_token,omitempty"`
	LeaseExpiresAt time.Time           `json:"lease_expires_at,omitempty"`
	UpdatedAt      time.Time           `json:"updated_at"`
}

// Journal stores a history of complete Entry snapshots. Keeping every record
// self-contained means a torn final append can be discarded without losing an
// earlier action intent or outcome.
type Journal struct {
	mu      sync.Mutex
	path    string
	entries map[string]Entry
	bytes   int64
	// recovered holds the lines Open read after the appends that an earlier
	// version saw fail on them.
	recovered []int
}

type diskRecord struct {
	Version int   `json:"version"`
	Entry   Entry `json:"entry"`
	// Refusal is the result's refusal code, which types.ActionResult leaves
	// out of its JSON (it travels in a header on the wire). Kept here, a
	// result posted again after a restart still carries it. A record
	// without the key decodes with no refusal, as before.
	Refusal string `json:"refusal,omitempty"`
	// Diag is the result's reading of a DCGM diagnostic, kept for the same
	// reason.
	Diag string `json:"diag,omitempty"`
}

func newDiskRecord(entry Entry) diskRecord {
	record := diskRecord{Version: journalVersion, Entry: entry}
	if entry.Result != nil {
		record.Refusal = entry.Result.Refusal
		record.Diag = entry.Result.Diag
	}
	return record
}

// Open creates or opens a local journal. A final line without its newline is
// a torn write and is removed through an fsynced atomic replacement. A line
// on which versions before this one wrote a record after appends that failed,
// as on a full disk, is read as applyLineLocked describes and rewritten the
// same way, one record per line. Any other complete line that cannot be read
// or applied is a corruption error: silently skipping it could hide an action
// that did run.
func Open(path string) (*Journal, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("action journal path is required")
	}
	if err := ensureFile(path); err != nil {
		return nil, fmt.Errorf("create action journal: %w", err)
	}

	file, err := readRecords(path)
	if err != nil {
		return nil, err
	}
	j := &Journal{
		path:      path,
		entries:   make(map[string]Entry),
		bytes:     file.bytes,
		recovered: file.glued,
	}
	records := make([]diskRecord, 0, len(file.lines))
	for i, line := range file.lines {
		// A complete record that cannot be applied is corruption, the final
		// one too: an append that failed has no newline. Dropping the final
		// record could take an action back from running to received while
		// its lease still lets the agent start it again.
		applied, err := j.applyLineLocked(line)
		if err != nil {
			return nil, refusal(path, i+1, "is not a record that can follow the lines before it", err)
		}
		records = append(records, applied...)
	}
	if file.torn || len(file.glued) > 0 {
		if err := j.rewriteRecordsLocked(records); err != nil {
			return nil, fmt.Errorf("rewrite action journal without its partial records: %w", err)
		}
	}

	// A durable running marker is intentionally converted to unknown before
	// returning the journal. If this write cannot be synced, callers receive
	// no journal and therefore cannot accidentally retry the action.
	ids := make([]string, 0)
	for id, entry := range j.entries {
		if entry.State == StateRunning {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		entry := j.entries[id]
		entry.State = StateOutcomeUnknown
		entry.Result = nil
		entry.UpdatedAt = time.Now().UTC()
		if err := j.appendLocked(entry); err != nil {
			return nil, fmt.Errorf("mark interrupted action %q outcome unknown: %w", id, err)
		}
	}
	return j, nil
}

// RecordReceived durably records an action intent. Repeating an identical
// intent is idempotent; reusing its ID for another action is rejected.
func (j *Journal) RecordReceived(action types.Action) (Entry, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	if err := validateAction(action); err != nil {
		return Entry{}, err
	}
	if existing, ok := j.entries[action.ID]; ok {
		if contentRemoved(existing) {
			return Entry{}, fmt.Errorf("%w: %q", ErrAlreadyReported, action.ID)
		}
		if !sameAction(existing.Action, action) {
			return Entry{}, fmt.Errorf("%w: %q", ErrActionConflict, action.ID)
		}
		return cloneEntry(existing), nil
	}
	if len(j.entries) >= maxActions {
		// Old acknowledged entries are the only safely removable records.
		// A backlog of live (unreported) actions must keep failing closed.
		if _, err := j.compactReportedLocked(reportedRetention); err != nil {
			return Entry{}, fmt.Errorf("compact action journal at action limit: %w", err)
		}
	}
	if len(j.entries) >= maxActions {
		return Entry{}, fmt.Errorf("action journal has reached its %d action limit", maxActions)
	}
	entry := Entry{Action: cloneAction(action), State: StateReceived, UpdatedAt: time.Now().UTC()}
	if err := j.appendLocked(entry); err != nil {
		return Entry{}, err
	}
	return cloneEntry(entry), nil
}

// SetClaim durably associates an action with the exact controller delivery
// lease that authorized it. It is intentionally separate from RecordReceived:
// callers must fsync the controller intent before they retain its bearer-like
// lease token, and must fsync this claim before they may start execution.
//
// A newly reclaimed controller action replaces an expired local claim. A
// reported entry cannot be claimed again because its controller acknowledgement
// has already been durably recorded.
func (j *Journal) SetClaim(actionID, token string, expiresAt time.Time) (Entry, error) {
	if err := validateActionID(actionID); err != nil {
		return Entry{}, err
	}
	if err := validateClaim(token, expiresAt); err != nil {
		return Entry{}, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	current, ok := j.entries[actionID]
	if !ok {
		return Entry{}, fmt.Errorf("%w: %q", ErrNotFound, actionID)
	}
	if current.State == StateReported {
		return Entry{}, fmt.Errorf("%w: cannot claim reported action %q", ErrInvalidTransition, actionID)
	}
	if current.LeaseToken == token && current.LeaseExpiresAt.Equal(expiresAt) {
		return cloneEntry(current), nil
	}
	entry := cloneEntry(current)
	entry.LeaseToken = token
	entry.LeaseExpiresAt = expiresAt.UTC()
	entry.UpdatedAt = time.Now().UTC()
	if err := j.appendLocked(entry); err != nil {
		return Entry{}, err
	}
	return cloneEntry(entry), nil
}

// MarkRunning durably records that an action may start executing. It is
// idempotent only while the entry remains in StateRunning.
func (j *Journal) MarkRunning(actionID string) (Entry, error) {
	return j.transition(actionID, StateRunning, nil)
}

// RecordOutcome durably records a completed local executor result. The result
// must belong to the action ID. Repeating the identical result is idempotent.
func (j *Journal) RecordOutcome(actionID string, result types.ActionResult) (Entry, error) {
	if result.ActionID != actionID {
		return Entry{}, fmt.Errorf("action result ID %q does not match journal action ID %q", result.ActionID, actionID)
	}
	if err := validateActionID(actionID); err != nil {
		return Entry{}, err
	}
	if err := validateResult(result); err != nil {
		return Entry{}, err
	}
	return j.transition(actionID, StateOutcomeKnown, &result)
}

// MarkOutcomeUnknown durably blocks automatic retry for an action whose
// outcome cannot be established. It is allowed after received or running so
// callers can conservatively stop before a side effect is dispatched.
func (j *Journal) MarkOutcomeUnknown(actionID string) (Entry, error) {
	return j.transition(actionID, StateOutcomeUnknown, nil)
}

// MarkReported durably records that the controller acknowledged the current
// known or unknown outcome. It does not discard the entry, which preserves
// idempotence across an agent restart within the journal retention window.
func (j *Journal) MarkReported(actionID string) (Entry, error) {
	return j.transition(actionID, StateReported, nil)
}

// Get returns a copy of the current entry for actionID.
func (j *Journal) Get(actionID string) (Entry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	entry, ok := j.entries[actionID]
	return cloneEntry(entry), ok
}

// RecoveredLines returns the lines of the file on which an earlier version
// wrote a record after appends that it saw fail. Open read them and rewrote
// the file with one record per line.
func (j *Journal) RecoveredLines() []int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]int(nil), j.recovered...)
}

// Len reports the number of action IDs retained in the journal.
func (j *Journal) Len() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.entries)
}

// ListRecoverable returns a deterministic snapshot of every action that has
// not yet received a durable controller acknowledgement. The caller decides
// whether an entry's persisted lease is still current before resuming it.
func (j *Journal) ListRecoverable() []Entry {
	j.mu.Lock()
	defer j.mu.Unlock()

	ids := make([]string, 0, len(j.entries))
	for id, entry := range j.entries {
		if entry.State != StateReported {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	entries := make([]Entry, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, cloneEntry(j.entries[id]))
	}
	return entries
}

// CompactReported drops reported (controller-acknowledged) entries whose last
// update is older than retention and rewrites the journal as one minimal
// valid history per surviving action. It returns how many actions were
// dropped. Without compaction a long-lived agent eventually hits the action
// or byte limit and refuses all further work.
func (j *Journal) CompactReported(retention time.Duration) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.compactReportedLocked(retention)
}

// removedActionType stands for the type of an action whose content was
// removed. The rest of the entry is what every release of the agent reads:
// one that does not know the type refuses the action's ID as a conflict.
const removedActionType types.ActionType = "content-removed"

func contentRemoved(entry Entry) bool {
	return entry.State == StateReported && entry.Action.Type == removedActionType
}

// RemoveExpiredContent removes the content of the reported entries that are
// past the journal's own retention, and returns how many. Their action IDs
// stay with the time of the report, so that an action the controller sends
// again, as after a restore of an older copy of its database, does not run
// twice. It writes nothing when no entry has content to remove.
func (j *Journal) RemoveExpiredContent() (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	cutoff := time.Now().UTC().Add(-reportedRetention)
	entries := make(map[string]Entry, len(j.entries))
	removed := 0
	for id, entry := range j.entries {
		if entry.State == StateReported && !contentRemoved(entry) && entry.UpdatedAt.Before(cutoff) {
			entry = Entry{Action: types.Action{ID: id, Type: removedActionType}, State: StateReported, UpdatedAt: entry.UpdatedAt}
			removed++
		}
		entries[id] = entry
	}
	if removed == 0 {
		return 0, nil
	}
	if err := j.rewriteEntriesLocked(entries); err != nil {
		return 0, err
	}
	return removed, nil
}

// compactReportedLocked implements CompactReported with j.mu held.
func (j *Journal) compactReportedLocked(retention time.Duration) (int, error) {
	cutoff := time.Now().UTC().Add(-retention)
	survivors := make(map[string]Entry, len(j.entries))
	removed := 0
	for id, entry := range j.entries {
		if entry.State == StateReported && entry.UpdatedAt.Before(cutoff) {
			removed++
			continue
		}
		survivors[id] = entry
	}
	if removed == 0 {
		return 0, nil
	}
	if err := j.rewriteEntriesLocked(survivors); err != nil {
		return 0, err
	}
	return removed, nil
}

// rewriteEntriesLocked makes entries the whole content of the journal, as one
// minimal valid history per action.
func (j *Journal) rewriteEntriesLocked(entries map[string]Entry) error {
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	records := make([]diskRecord, 0, len(entries)*4)
	for _, id := range ids {
		records = append(records, entryHistory(entries[id])...)
	}
	if err := j.rewriteRecordsLocked(records); err != nil {
		return fmt.Errorf("rewrite compacted action journal: %w", err)
	}
	j.entries = entries
	return nil
}

// entryHistory synthesizes the minimal record chain that reproduces entry
// when replayed through applyRecordLocked: the loader requires every action
// to begin at "received" and follow legal transitions, so a compacted file
// keeps exactly the same invariants as an organically grown one.
func entryHistory(entry Entry) []diskRecord {
	var states []State
	switch entry.State {
	case StateReceived:
		states = []State{StateReceived}
	case StateRunning:
		states = []State{StateReceived, StateRunning}
	case StateOutcomeKnown:
		states = []State{StateReceived, StateRunning, StateOutcomeKnown}
	case StateOutcomeUnknown:
		states = []State{StateReceived, StateOutcomeUnknown}
	case StateReported:
		if entry.Result != nil {
			states = []State{StateReceived, StateRunning, StateOutcomeKnown, StateReported}
		} else {
			states = []State{StateReceived, StateOutcomeUnknown, StateReported}
		}
	}
	records := make([]diskRecord, 0, len(states))
	for _, state := range states {
		e := cloneEntry(entry)
		e.State = state
		switch state {
		case StateReceived, StateRunning, StateOutcomeUnknown:
			e.Result = nil
		case StateOutcomeKnown, StateReported:
			e.Result = cloneResult(entry.Result)
		}
		records = append(records, newDiskRecord(e))
	}
	return records
}

func (j *Journal) transition(actionID string, next State, result *types.ActionResult) (Entry, error) {
	if err := validateActionID(actionID); err != nil {
		return Entry{}, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	current, ok := j.entries[actionID]
	if !ok {
		return Entry{}, fmt.Errorf("%w: %q", ErrNotFound, actionID)
	}
	if current.State == next {
		switch next {
		case StateOutcomeKnown:
			if result == nil || !sameResult(current.Result, result) {
				return Entry{}, fmt.Errorf("%w: %q", ErrOutcomeConflict, actionID)
			}
		case StateReported:
			// A reported outcome is immutable; there is no additional payload to
			// compare, so this is the natural replay of a successful POST.
		case StateRunning, StateOutcomeUnknown:
			// Repeating the same marker does not change an outcome.
		default:
			return Entry{}, fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, current.State, next)
		}
		return cloneEntry(current), nil
	}
	if !allowedTransition(current.State, next) {
		return Entry{}, fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, current.State, next)
	}

	entry := cloneEntry(current)
	entry.State = next
	entry.UpdatedAt = time.Now().UTC()
	switch next {
	case StateOutcomeKnown:
		entry.Result = cloneResult(result)
	case StateOutcomeUnknown:
		entry.Result = nil
	case StateReported:
		// Retain an existing known result. A nil result carries the fact that
		// the reported outcome was unknown. The lease has served its purpose
		// and must not be retained as a reusable credential.
		entry.LeaseToken = ""
		entry.LeaseExpiresAt = time.Time{}
	}
	if err := j.appendLocked(entry); err != nil {
		return Entry{}, err
	}
	return cloneEntry(entry), nil
}

func allowedTransition(current, next State) bool {
	switch current {
	case StateReceived:
		// Received -> OutcomeKnown records an action the agent refused to
		// start (its lease left too little time): nothing ran, so the outcome
		// is known without a running marker. Replay already accepts it.
		return next == StateRunning || next == StateOutcomeUnknown || next == StateOutcomeKnown
	case StateRunning:
		return next == StateOutcomeKnown || next == StateOutcomeUnknown
	case StateOutcomeKnown, StateOutcomeUnknown:
		return next == StateReported
	default:
		return false
	}
}

func (j *Journal) appendLocked(entry Entry) error {
	if err := validateEntry(entry); err != nil {
		return err
	}
	record := newDiskRecord(entry)
	line, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode action journal record: %w", err)
	}
	line = append(line, '\n')
	if len(line) > maxRecordBytes {
		return fmt.Errorf("action journal record exceeds %d bytes", maxRecordBytes)
	}
	if j.bytes+int64(len(line)) > maxJournalBytes {
		if _, err := j.compactReportedLocked(reportedRetention); err != nil {
			return fmt.Errorf("compact action journal at byte limit: %w", err)
		}
	}
	if j.bytes+int64(len(line)) > maxJournalBytes {
		return fmt.Errorf("action journal exceeds %d byte limit", maxJournalBytes)
	}

	f, err := os.OpenFile(j.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open action journal for append: %w", err)
	}
	if err := cutToCommitted(f, j.bytes); err != nil {
		_ = f.Close()
		return err
	}
	if err := writeAll(f, line); err != nil {
		_ = f.Close()
		return fmt.Errorf("append action journal record: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("fsync action journal record: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close action journal: %w", err)
	}
	j.entries[entry.Action.ID] = cloneEntry(entry)
	j.bytes += int64(len(line))
	return nil
}

// cutToCommitted removes what follows the committed records before an
// append. An append that failed part way, as on a full disk, leaves the start
// of its record there, and the next record would otherwise be written onto it
// as one line that cannot be read. The fsync after the append makes the cut
// durable with the new record. A file shorter than its committed records was
// changed outside the journal, and nothing is appended to it.
func cutToCommitted(f *os.File, committed int64) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat action journal: %w", err)
	}
	switch size := info.Size(); {
	case size < committed:
		return fmt.Errorf("action journal has %d bytes, fewer than the %d bytes of its records", size, committed)
	case size > committed:
		if err := f.Truncate(committed); err != nil {
			return fmt.Errorf("remove partial action journal record: %w", err)
		}
	}
	return nil
}

// applyLineLocked applies the records of one line and returns those it
// applied. A record that an earlier version wrote on the line before the
// line's own one is applied first: that version saw its append fail, but the
// record may be a running marker, and applying it keeps the step from
// starting again. When the line's own record cannot follow it, the line is
// read without it, as that version went on after the failed append: after a
// failed outcome, for example, it wrote the unknown outcome.
func (j *Journal) applyLineLocked(line journalLine) ([]diskRecord, error) {
	if len(line.before) == 0 {
		return []diskRecord{line.record}, j.applyRecordLocked(line.record)
	}
	prior := make(map[string]Entry, len(line.before))
	for _, record := range line.before {
		id := record.Entry.Action.ID
		if _, saved := prior[id]; !saved {
			// A zero Entry stands for an action that the lines before do
			// not have: a stored Entry always has an action ID.
			prior[id] = j.entries[id]
		}
		if err := j.applyRecordLocked(record); err != nil {
			return nil, err
		}
	}
	if j.applyRecordLocked(line.record) == nil {
		return append(slices.Clip(line.before), line.record), nil
	}
	for id, entry := range prior {
		if entry.Action.ID == "" {
			delete(j.entries, id)
		} else {
			j.entries[id] = entry
		}
	}
	if err := j.applyRecordLocked(line.record); err != nil {
		return nil, err
	}
	return []diskRecord{line.record}, nil
}

func (j *Journal) applyRecordLocked(record diskRecord) error {
	if err := checkRecord(record); err != nil {
		return err
	}
	if record.Entry.Result != nil {
		record.Entry.Result.Refusal = record.Refusal
		record.Entry.Result.Diag = record.Diag
	}
	id := record.Entry.Action.ID
	current, exists := j.entries[id]
	if !exists {
		if record.Entry.State != StateReceived {
			return fmt.Errorf("action %q begins at state %q", id, record.Entry.State)
		}
		if len(j.entries) >= maxActions {
			return fmt.Errorf("action journal has more than %d actions", maxActions)
		}
		j.entries[id] = cloneEntry(record.Entry)
		return nil
	}
	if !sameAction(current.Action, record.Entry.Action) {
		return fmt.Errorf("%w: %q", ErrActionConflict, id)
	}
	if current.State == record.Entry.State {
		if !sameStatePayload(current, record.Entry) {
			return fmt.Errorf("conflicting repeated action journal record for %q", id)
		}
		if !sameClaim(current, record.Entry) {
			// SetClaim is the only same-state mutation. It may add or replace a
			// non-empty claim before an action is reported; it may never erase a
			// claim or revive a reported entry.
			if current.State == StateReported || record.Entry.LeaseToken == "" {
				return fmt.Errorf("conflicting action journal claim for %q", id)
			}
		}
		j.entries[id] = cloneEntry(record.Entry)
		return nil
	}
	if !allowedTransition(current.State, record.Entry.State) {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, current.State, record.Entry.State)
	}
	if record.Entry.State == StateOutcomeKnown && record.Entry.Result == nil {
		return fmt.Errorf("action %q known outcome has no result", id)
	}
	if record.Entry.State == StateOutcomeUnknown && record.Entry.Result != nil {
		return fmt.Errorf("action %q unknown outcome has a result", id)
	}
	if record.Entry.State == StateReported && !sameResult(current.Result, record.Entry.Result) {
		return fmt.Errorf("action %q reported outcome differs from prior outcome", id)
	}
	if record.Entry.State != StateReported && !sameClaim(current, record.Entry) {
		return fmt.Errorf("action %q changed claim during state transition", id)
	}
	j.entries[id] = cloneEntry(record.Entry)
	return nil
}

// checkRecord checks what a record must hold for any journal to apply it.
func checkRecord(record diskRecord) error {
	if record.Version != journalVersion {
		return fmt.Errorf("unsupported action journal record version %d", record.Version)
	}
	return validateEntry(record.Entry)
}

func ensureFile(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return syncDir(dir)
}

// journalFile is what readRecords found in a journal file.
type journalFile struct {
	// lines are the records of the complete lines, up to the first line with
	// a record that no journal can apply.
	lines []journalLine
	// bytes is the size of the complete lines.
	bytes int64
	// torn reports a final line without its newline.
	torn bool
	// glued lists the lines that hold appends that failed before their
	// record.
	glued []int
	// refused reports a line with a record that no journal can apply. Open
	// refuses the journal at that line or at one before it, so the lines
	// after it are read only for an error that comes first, and not kept.
	refused bool
}

// journalLine is the record that ends a complete line, and the whole records
// that an earlier version wrote on the line before it, in appends that it saw
// fail just before their newline.
type journalLine struct {
	before []diskRecord
	record diskRecord
}

// readRecords accepts a final line without its newline as a recoverable torn
// tail, and reads a complete line that holds failed appends before a whole
// record as gluedRecord describes. Any other complete line that does not read
// as a record is an error.
func readRecords(path string) (journalFile, error) {
	// A file over the limit is refused before it is read, so that its size
	// does not decide how much memory Open takes. It is checked again after
	// the read, for a file that grew in between.
	if info, err := os.Stat(path); err == nil && info.Size() > maxJournalBytes {
		return journalFile{}, fmt.Errorf("action journal exceeds %d byte limit", maxJournalBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return journalFile{}, fmt.Errorf("read action journal: %w", err)
	}
	if int64(len(data)) > maxJournalBytes {
		return journalFile{}, fmt.Errorf("action journal exceeds %d byte limit", maxJournalBytes)
	}

	var file journalFile
	number := 0
	for raw := range bytes.Lines(data) {
		number++
		if raw[len(raw)-1] != '\n' {
			// Only the final line can lack its newline, and even a complete
			// JSON object there came from a partial append: accepted appends
			// always fsync the newline in the same write before returning
			// success.
			file.torn = true
			break
		}
		line := raw[:len(raw)-1]
		if len(line) == 0 {
			return journalFile{}, refusal(path, number, "is empty", nil)
		}
		var decodeErr error
		if len(raw) <= maxRecordBytes {
			var record diskRecord
			if decodeErr = json.Unmarshal(line, &record); decodeErr == nil {
				file.add(journalLine{record: record}, len(raw))
				continue
			}
		}
		glued, ok := gluedRecord(line)
		if !ok {
			if decodeErr != nil {
				return journalFile{}, refusal(path, number, "cannot be read", decodeErr)
			}
			return journalFile{}, refusal(path, number, fmt.Sprintf("has %d bytes, more than a record can have", len(raw)), nil)
		}
		file.add(glued, len(raw))
		file.glued = append(file.glued, number)
	}
	return file, nil
}

func (f *journalFile) add(line journalLine, size int) {
	f.bytes += int64(size)
	if f.refused {
		return
	}
	f.lines = append(f.lines, line)
	f.refused = !applicable(line)
}

// applicable reports whether a journal can apply every record of line.
func applicable(line journalLine) bool {
	for _, record := range line.before {
		if checkRecord(record) != nil {
			return false
		}
	}
	return checkRecord(line.record) == nil
}

// troubleshooting is the section of docs/troubleshooting.md for a journal
// that Open refuses.
const troubleshooting = "The agent exits because its action journal cannot be read"

// refusal is the error for a line of the journal at path that Open refuses,
// for reason and the error that caused it, if any. It names the file and the
// line rather than quoting the line, which holds a lease token.
func refusal(path string, line int, reason string, cause error) error {
	see := fmt.Sprintf("see %q in docs/troubleshooting.md", troubleshooting)
	if cause == nil {
		return fmt.Errorf("line %d of %s %s; %s", line, path, reason, see)
	}
	return fmt.Errorf("line %d of %s %s: %w; %s", line, path, reason, cause, see)
}

// recordStart is how every record line begins: json.Marshal writes the
// fields of diskRecord in their order. A record holds it nowhere else,
// because a string in a record escapes its quotes and a param named
// "version" has a quoted value.
var recordStart = []byte(`{"version":` + strconv.Itoa(journalVersion) + `,"entry":`)

// gluedRecord reads a line that does not decode as one record. Versions
// before this one wrote the next record on the line of a record whose append
// had failed, as on a full disk: after its start when the append failed part
// way, after all of it when only the newline was not written. The line is
// read only when every part before the last recordStart is the start of a
// record cut off before its end or a whole record, and the part from there
// reads whole. Cut-off parts are dropped; the caller applies the whole
// records as applyLineLocked describes.
func gluedRecord(line []byte) (journalLine, bool) {
	start := bytes.Index(line, recordStart)
	if start < 0 {
		return journalLine{}, false
	}
	// An append that failed within its first bytes left less than
	// recordStart.
	if start > 0 && !cutRecord(line[:start]) {
		return journalLine{}, false
	}
	var glued journalLine
	// Applying the line fails at its first record that no journal can
	// apply: the records after that one are read, and not kept.
	keep := true
	for {
		next := bytes.Index(line[start+len(recordStart):], recordStart)
		if next < 0 {
			break
		}
		next += start + len(recordStart)
		if record, ok := wholeRecord(line[start:next]); ok {
			if keep {
				glued.before = append(glued.before, record)
				keep = checkRecord(record) == nil
			}
		} else if !cutRecord(line[start:next]) {
			return journalLine{}, false
		}
		start = next
	}
	// Without parts before it, the tail is the whole line, which did not
	// decode.
	record, ok := wholeRecord(line[start:])
	if !ok {
		return journalLine{}, false
	}
	glued.record = record
	return glued, true
}

// wholeRecord reads part as a record that a line of its own could hold.
func wholeRecord(part []byte) (diskRecord, bool) {
	var record diskRecord
	if len(part)+1 > maxRecordBytes || json.Unmarshal(part, &record) != nil {
		return diskRecord{}, false
	}
	return record, true
}

// cutRecord reports whether part is the start of a record, cut off before
// the record ends.
func cutRecord(part []byte) bool {
	if len(part) >= maxRecordBytes {
		return false
	}
	if !bytes.HasPrefix(part, recordStart) && !bytes.HasPrefix(recordStart, part) {
		return false
	}
	var value json.RawMessage
	return errors.Is(json.NewDecoder(bytes.NewReader(part)).Decode(&value), io.ErrUnexpectedEOF)
}

func (j *Journal) rewriteRecordsLocked(records []diskRecord) (retErr error) {
	dir := filepath.Dir(j.path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(j.path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if err := os.Remove(tmpPath); err != nil && !os.IsNotExist(err) && retErr == nil {
			retErr = err
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	var written int64
	for _, record := range records {
		line, err := json.Marshal(record)
		if err != nil {
			_ = tmp.Close()
			return err
		}
		line = append(line, '\n')
		if err := writeAll(tmp, line); err != nil {
			_ = tmp.Close()
			return err
		}
		written += int64(len(line))
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, j.path); err != nil {
		return err
	}
	// The file holds exactly these records from here on, even if the
	// directory sync fails, and the next append cuts the file to this size.
	j.bytes = written
	return syncDir(dir)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func validateEntry(entry Entry) error {
	if err := validateAction(entry.Action); err != nil {
		return err
	}
	if entry.UpdatedAt.IsZero() {
		return fmt.Errorf("action journal updated time is required")
	}
	if entry.LeaseToken == "" {
		if !entry.LeaseExpiresAt.IsZero() {
			return fmt.Errorf("action journal lease expiry requires a token")
		}
	} else if err := validateClaim(entry.LeaseToken, entry.LeaseExpiresAt); err != nil {
		return err
	}
	switch entry.State {
	case StateReceived, StateRunning, StateOutcomeUnknown:
		if entry.Result != nil {
			return fmt.Errorf("action journal state %q cannot include a result", entry.State)
		}
	case StateOutcomeKnown:
		if entry.Result == nil {
			return fmt.Errorf("action journal known outcome requires a result")
		}
		if entry.Result.ActionID != entry.Action.ID {
			return fmt.Errorf("action journal result ID %q does not match action ID %q", entry.Result.ActionID, entry.Action.ID)
		}
		if err := validateResult(*entry.Result); err != nil {
			return err
		}
	case StateReported:
		if entry.LeaseToken != "" || !entry.LeaseExpiresAt.IsZero() {
			return fmt.Errorf("reported action journal entry cannot retain a lease")
		}
		if entry.Result != nil {
			if entry.Result.ActionID != entry.Action.ID {
				return fmt.Errorf("action journal result ID %q does not match action ID %q", entry.Result.ActionID, entry.Action.ID)
			}
			if err := validateResult(*entry.Result); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown action journal state %q", entry.State)
	}
	return nil
}

func validateAction(action types.Action) error {
	if err := validateActionID(action.ID); err != nil {
		return err
	}
	if len(action.Type) == 0 || len(action.Type) > maxActionTypeBytes {
		return fmt.Errorf("action type must be between 1 and %d bytes", maxActionTypeBytes)
	}
	if len(action.Params) > maxParams {
		return fmt.Errorf("action has more than %d params", maxParams)
	}
	for key, value := range action.Params {
		if key == "" || len(key) > maxParamBytes || len(value) > maxParamBytes {
			return fmt.Errorf("action parameter %q exceeds journal bounds", key)
		}
	}
	if action.Timeout < 0 {
		return fmt.Errorf("action timeout must not be negative")
	}
	return nil
}

func validateActionID(actionID string) error {
	if strings.TrimSpace(actionID) == "" || len(actionID) > maxActionIDBytes {
		return fmt.Errorf("action ID must be between 1 and %d bytes", maxActionIDBytes)
	}
	return nil
}

func validateClaim(token string, expiresAt time.Time) error {
	if strings.TrimSpace(token) != token || token == "" || len(token) > maxLeaseTokenBytes {
		return fmt.Errorf("action lease token must be between 1 and %d non-whitespace bytes", maxLeaseTokenBytes)
	}
	if expiresAt.IsZero() {
		return fmt.Errorf("action lease expiry is required")
	}
	return nil
}

func validateResult(result types.ActionResult) error {
	if err := validateActionID(result.ActionID); err != nil {
		return err
	}
	if len(result.Output) > maxResultTextBytes || len(result.Error) > maxResultTextBytes {
		return fmt.Errorf("action result text exceeds %d bytes", maxResultTextBytes)
	}
	if result.StartedAt.IsZero() || result.FinishedAt.IsZero() {
		return fmt.Errorf("action result start and finish times are required")
	}
	if result.FinishedAt.Before(result.StartedAt) {
		return fmt.Errorf("action result finish time is before start time")
	}
	return nil
}

func sameStatePayload(a, b Entry) bool {
	return sameAction(a.Action, b.Action) && a.State == b.State && sameResult(a.Result, b.Result)
}

func sameClaim(a, b Entry) bool {
	return a.LeaseToken == b.LeaseToken && a.LeaseExpiresAt.Equal(b.LeaseExpiresAt)
}

func sameAction(a, b types.Action) bool {
	if a.ID != b.ID || a.Type != b.Type || a.Timeout != b.Timeout || len(a.Params) != len(b.Params) {
		return false
	}
	for key, value := range a.Params {
		if b.Params[key] != value {
			return false
		}
	}
	return true
}

func sameResult(a, b *types.ActionResult) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func cloneEntry(entry Entry) Entry {
	entry.Action = cloneAction(entry.Action)
	entry.Result = cloneResult(entry.Result)
	return entry
}

func cloneAction(action types.Action) types.Action {
	if action.Params == nil {
		return action
	}
	params := make(map[string]string, len(action.Params))
	for key, value := range action.Params {
		params[key] = value
	}
	action.Params = params
	return action
}

func cloneResult(result *types.ActionResult) *types.ActionResult {
	if result == nil {
		return nil
	}
	cloned := *result
	return &cloned
}
