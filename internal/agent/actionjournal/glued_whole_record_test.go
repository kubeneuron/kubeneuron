// SPDX-License-Identifier: Apache-2.0

package actionjournal

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// journalThrough writes a journal holding action as received and claimed,
// then in each of states, and returns the path, the content and the last
// entry.
func journalThrough(t *testing.T, action types.Action, states ...State) (string, []byte, Entry) {
	t.Helper()
	journal, path := openTestJournal(t)
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	entry, err := journal.SetClaim(action.ID, "lease-1", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range states {
		switch state {
		case StateRunning:
			entry, err = journal.MarkRunning(action.ID)
		case StateOutcomeKnown:
			entry, err = journal.RecordOutcome(action.ID, *spellingResult(action.ID, entry.UpdatedAt))
		case StateOutcomeUnknown:
			entry, err = journal.MarkOutcomeUnknown(action.ID)
		case StateReported:
			entry, err = journal.MarkReported(action.ID)
		default:
			t.Fatalf("journalThrough cannot record state %s", state)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, data, entry
}

func reclaimed(e Entry, token string, d time.Duration) Entry {
	e = later(e, e.State, d)
	e.LeaseToken, e.LeaseExpiresAt = token, e.LeaseExpiresAt.Add(d)
	return e
}

func reported(e Entry, d time.Duration) Entry {
	e = later(e, StateReported, d)
	e.LeaseToken, e.LeaseExpiresAt = "", time.Time{}
	return e
}

// notStarted is the outcome of a step that the agent did not start.
func notStarted(e Entry, d time.Duration) Entry {
	e = later(e, StateOutcomeKnown, d)
	at := e.UpdatedAt
	return withResult(e, &types.ActionResult{ActionID: e.Action.ID, StartedAt: at, FinishedAt: at,
		Error: "not executed: node-level recovery is disabled", Refusal: types.RefusalNotStarted})
}

func received(action types.Action, at time.Time) Entry {
	return Entry{Action: action, State: StateReceived, UpdatedAt: at}
}

// entryJSON is how an entry compares: its record as the journal writes it.
func entryJSON(t *testing.T, entry Entry) string {
	t.Helper()
	return string(recordLine(t, entry))
}

// After an append that failed just before its newline, as on a full disk,
// versions before this one wrote the next record on the same line. The
// record whose append failed is applied before the next one, and the line is
// read without it when the next one cannot follow it: that version wrote the
// next one as if the append had not happened. Each case is what that version
// wrote after the failed append.
func TestOpenReadsAWholeRecordWrittenBeforeTheNextOnOneLine(t *testing.T) {
	other := spellingAction("act-other")
	otherParams := spellingAction("act-other")
	otherParams.Params = map[string]string{"gpu_index": "1"}
	for _, tc := range []struct {
		name string
		// through are the states the journal holds the action in after its
		// claim.
		through []State
		// line returns the entries of the glued line: those whose appends
		// failed, then the one appended next.
		line func(last Entry) []Entry
		// glue, when set, makes the line from the entries' records; by
		// default every record but the last loses its newline.
		glue func(records [][]byte) []byte
		// kept are the entries of the line that Open keeps, by index.
		kept []int
		// want is the action's state after Open, which appends opened.
		want   State
		opened []State
	}{
		{
			name: "the running marker, then the running marker again",
			line: func(e Entry) []Entry {
				return []Entry{later(e, StateRunning, time.Second), later(e, StateRunning, 2*time.Second)}
			},
			kept:   []int{0, 1},
			want:   StateOutcomeUnknown,
			opened: []State{StateOutcomeUnknown},
		},
		{
			name: "the running marker, then another action",
			line: func(e Entry) []Entry {
				return []Entry{later(e, StateRunning, time.Second), received(other, e.UpdatedAt.Add(2*time.Second))}
			},
			kept:   []int{0, 1},
			want:   StateOutcomeUnknown,
			opened: []State{StateOutcomeUnknown},
		},
		{
			name: "a new claim, then a newer claim",
			line: func(e Entry) []Entry {
				return []Entry{reclaimed(e, "lease-2", time.Second), reclaimed(e, "lease-3", 2*time.Second)}
			},
			kept: []int{0, 1},
			want: StateReceived,
		},
		{
			name: "an action received, then another action",
			line: func(e Entry) []Entry {
				return []Entry{received(other, e.UpdatedAt.Add(time.Second)), received(spellingAction("act-third"), e.UpdatedAt.Add(2*time.Second))}
			},
			kept: []int{0, 1},
			want: StateReceived,
		},
		{
			name:    "the outcome, then the unknown outcome",
			through: []State{StateRunning},
			line: func(e Entry) []Entry {
				return []Entry{
					withResult(later(e, StateOutcomeKnown, time.Second), spellingResult(e.Action.ID, e.UpdatedAt)),
					later(e, StateOutcomeUnknown, 2*time.Second),
				}
			},
			kept: []int{1},
			want: StateOutcomeUnknown,
		},
		{
			name: "the outcome of a step not started, then that outcome again",
			line: func(e Entry) []Entry {
				return []Entry{notStarted(e, time.Second), notStarted(e, 2*time.Second)}
			},
			kept: []int{1},
			want: StateOutcomeKnown,
		},
		{
			name:    "the unknown outcome, then the unknown outcome again",
			through: []State{StateRunning},
			line: func(e Entry) []Entry {
				return []Entry{later(e, StateOutcomeUnknown, time.Second), later(e, StateOutcomeUnknown, 2*time.Second)}
			},
			kept: []int{0, 1},
			want: StateOutcomeUnknown,
		},
		{
			name:    "the report, then the report again",
			through: []State{StateRunning, StateOutcomeKnown},
			line: func(e Entry) []Entry {
				return []Entry{reported(e, time.Second), reported(e, 2*time.Second)}
			},
			kept: []int{0, 1},
			want: StateReported,
		},
		{
			name: "an action received, then that action with other params",
			line: func(e Entry) []Entry {
				return []Entry{received(other, e.UpdatedAt.Add(time.Second)), received(otherParams, e.UpdatedAt.Add(2*time.Second))}
			},
			kept: []int{1},
			want: StateReceived,
		},
		{
			name: "two running markers, then the running marker again",
			line: func(e Entry) []Entry {
				return []Entry{later(e, StateRunning, time.Second), later(e, StateRunning, 2*time.Second), later(e, StateRunning, 3*time.Second)}
			},
			kept:   []int{0, 1, 2},
			want:   StateOutcomeUnknown,
			opened: []State{StateOutcomeUnknown},
		},
		{
			// The second marker's append failed too, and the controller
			// leased the action again once the first lease ended.
			name: "two running markers, then a new claim of the action not started",
			line: func(e Entry) []Entry {
				return []Entry{later(e, StateRunning, time.Second), later(e, StateRunning, 2*time.Second), reclaimed(e, "lease-2", 3*time.Second)}
			},
			kept: []int{2},
			want: StateReceived,
		},
		{
			name: "the start of a running marker, a whole one, then the running marker again",
			line: func(e Entry) []Entry {
				return []Entry{later(e, StateRunning, time.Second), later(e, StateRunning, 2*time.Second), later(e, StateRunning, 3*time.Second)}
			},
			glue: func(records [][]byte) []byte {
				return join(records[0][:40], records[1][:len(records[1])-1], records[2])
			},
			kept:   []int{1, 2},
			want:   StateOutcomeUnknown,
			opened: []State{StateOutcomeUnknown},
		},
		{
			name: "a whole running marker, the start of one, then the running marker again",
			line: func(e Entry) []Entry {
				return []Entry{later(e, StateRunning, time.Second), later(e, StateRunning, 2*time.Second), later(e, StateRunning, 3*time.Second)}
			},
			glue: func(records [][]byte) []byte {
				return join(records[0][:len(records[0])-1], records[1][:40], records[2])
			},
			kept:   []int{0, 2},
			want:   StateOutcomeUnknown,
			opened: []State{StateOutcomeUnknown},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := spellingAction("act-glued")
			path, committed, last := journalThrough(t, action, tc.through...)
			entries := tc.line(last)
			records := make([][]byte, len(entries))
			for i, entry := range entries {
				records[i] = recordLine(t, entry)
			}
			line := records[len(records)-1]
			if tc.glue != nil {
				line = tc.glue(records)
			} else {
				for i := len(records) - 2; i >= 0; i-- {
					line = join(records[i][:len(records[i])-1], line)
				}
			}
			writeJournal(t, path, join(committed, line))
			committedLines := bytes.Count(committed, []byte{'\n'})

			journal, err := Open(path)
			if err != nil {
				t.Fatalf("Open() of a whole record written before the next one error = %v", err)
			}
			if got := journal.RecoveredLines(); !slices.Equal(got, []int{committedLines + 1}) {
				t.Fatalf("RecoveredLines() = %v, want [%d]", got, committedLines+1)
			}
			if entry, ok := journal.Get(action.ID); !ok || entry.State != tc.want {
				t.Fatalf("entry = %#v, found %t; want state %s", entry, ok, tc.want)
			}
			appended := entries[len(entries)-1]
			if appended.State != StateRunning {
				if entry, ok := journal.Get(appended.Action.ID); !ok || entryJSON(t, entry) != entryJSON(t, appended) {
					t.Fatalf("entry = %s, found %t; want the record appended last %s", entryJSON(t, entry), ok, entryJSON(t, appended))
				}
			}

			wantLines := bytes.SplitAfter(committed, []byte{'\n'})
			wantLines = wantLines[:len(wantLines)-1]
			for _, i := range tc.kept {
				wantLines = append(wantLines, records[i])
			}
			lines := fileLines(t, path)
			if len(lines) != len(wantLines)+len(tc.opened) || !bytes.Equal(bytes.Join(lines[:len(wantLines)], nil), bytes.Join(wantLines, nil)) {
				t.Fatalf("journal after Open():\n%s\nwant these lines, then %v:\n%s", bytes.Join(lines, nil), tc.opened, bytes.Join(wantLines, nil))
			}
			if got := journalStates(t, path)[len(wantLines):]; !equalStates(got, tc.opened) {
				t.Fatalf("Open() appended %v, want %v", got, tc.opened)
			}

			reopened, err := Open(path)
			if err != nil {
				t.Fatalf("second Open() error = %v", err)
			}
			if got := reopened.RecoveredLines(); len(got) != 0 {
				t.Fatalf("second Open() RecoveredLines() = %v, want none", got)
			}
			if entry, _ := reopened.Get(action.ID); entry.State != tc.want {
				t.Fatalf("second Open() state = %s, want %s", entry.State, tc.want)
			}
		})
	}
}

// A line that holds two records whose newline between them is lost reads as
// those two lines: Open reads the journal as it was and writes it back as it
// was, whichever two lines are joined.
func TestOpenReadsTwoRecordsWhoseNewlineIsLost(t *testing.T) {
	journal, path := openTestJournal(t)
	expires := time.Now().Add(time.Hour)
	ran := spellingAction("act-ran")
	notRun := testAction("act-not-run")
	waiting := testAction("act-waiting")
	for _, action := range []types.Action{ran, notRun, waiting} {
		if _, err := journal.RecordReceived(action); err != nil {
			t.Fatal(err)
		}
		if _, err := journal.SetClaim(action.ID, "lease-"+action.ID, expires); err != nil {
			t.Fatal(err)
		}
	}
	steps := []func() (Entry, error){
		func() (Entry, error) { return journal.MarkRunning(ran.ID) },
		func() (Entry, error) {
			return journal.RecordOutcome(ran.ID, *spellingResult(ran.ID, time.Now().UTC()))
		},
		func() (Entry, error) { return journal.MarkReported(ran.ID) },
		func() (Entry, error) {
			at := time.Now().UTC()
			return journal.RecordOutcome(notRun.ID, types.ActionResult{ActionID: notRun.ID, StartedAt: at, FinishedAt: at,
				Error: "not executed: node-level recovery is disabled", Refusal: types.RefusalNotStarted})
		},
		func() (Entry, error) { return journal.SetClaim(waiting.ID, "lease-again", expires.Add(time.Hour)) },
	}
	for _, step := range steps {
		if _, err := step(); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := make(map[string]string)
	for _, action := range []types.Action{ran, notRun, waiting} {
		entry, _ := journal.Get(action.ID)
		want[action.ID] = entryJSON(t, entry)
	}
	lines := bytes.SplitAfter(data, []byte{'\n'})
	lines = lines[:len(lines)-1]

	for i := range len(lines) - 1 {
		t.Run(fmt.Sprintf("lines %d and %d", i+1, i+2), func(t *testing.T) {
			joined := slices.Clone(lines)
			joined[i] = joined[i][:len(joined[i])-1]
			path := filepath.Join(t.TempDir(), "actions.jsonl")
			writeJournal(t, path, bytes.Join(joined, nil))

			reopened, err := Open(path)
			if err != nil {
				t.Fatalf("Open() error = %v", err)
			}
			if got := reopened.RecoveredLines(); !slices.Equal(got, []int{i + 1}) {
				t.Fatalf("RecoveredLines() = %v, want [%d]", got, i+1)
			}
			for id, entry := range want {
				got, ok := reopened.Get(id)
				if !ok || entryJSON(t, got) != entry {
					t.Fatalf("entry %s = %s, found %t; want %s", id, entryJSON(t, got), ok, entry)
				}
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, data) {
				t.Fatalf("Open() wrote back:\n%s\nwant the journal as it was:\n%s", after, data)
			}
		})
	}
}
