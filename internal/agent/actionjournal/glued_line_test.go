// SPDX-License-Identifier: Apache-2.0

package actionjournal

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// spelling is text that spells the start of a record.
const spelling = `{"version":1,"entry":{"action":{"id":"act-x"}}}`

// spellingAction has a param named version, which a record holds as
// {"version": with a quoted value, and a param whose value spells a record.
func spellingAction(id string) types.Action {
	return types.Action{ID: id, Type: types.ActionGPUReset, Timeout: time.Minute,
		Params: map[string]string{"version": "1", "zz": spelling}}
}

func spellingResult(id string, at time.Time) *types.ActionResult {
	return &types.ActionResult{ActionID: id, OK: true, Output: "step printed " + spelling,
		Error: spelling, StartedAt: at, FinishedAt: at.Add(time.Second)}
}

// A record begins with recordStart and holds it nowhere else, even where a
// param or the step's output spells the start of a record.
func TestRecordStartBeginsARecordAndNothingInIt(t *testing.T) {
	action := spellingAction("act-spelling")
	at := time.Now().UTC()
	known := Entry{Action: action, State: StateOutcomeKnown, Result: spellingResult(action.ID, at),
		LeaseToken: spelling, LeaseExpiresAt: at.Add(time.Hour), UpdatedAt: at}
	line := recordLine(t, known)
	if !bytes.HasPrefix(line, recordStart) || bytes.Count(line, recordStart) != 1 {
		t.Fatalf("record holds recordStart %d times, want once at its start:\n%s", bytes.Count(line, recordStart), line)
	}
	if bytes.Count(line, []byte(`{"version":`)) < 2 {
		t.Fatalf("the record does not hold {\"version\": inside it; the test would not show that only recordStart splits a line:\n%s", line)
	}
}

// claimedJournal writes a journal holding action as received and claimed,
// and through the running marker when running is set. It returns the file's
// path, its content and the last entry.
func claimedJournal(t *testing.T, action types.Action, running bool) (string, []byte, Entry) {
	t.Helper()
	journal, path := openTestJournal(t)
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	entry, err := journal.SetClaim(action.ID, "lease-1", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if running {
		if entry, err = journal.MarkRunning(action.ID); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, data, entry
}

func later(e Entry, state State, d time.Duration) Entry {
	e = cloneEntry(e)
	e.State = state
	e.UpdatedAt = e.UpdatedAt.Add(d)
	return e
}

func withResult(e Entry, result *types.ActionResult) Entry {
	e.Result = result
	return e
}

// upTo returns line up to the end of the first sub in it.
func upTo(t *testing.T, line []byte, sub string) []byte {
	t.Helper()
	i := bytes.Index(line, []byte(sub))
	if i < 0 {
		t.Fatalf("%q is not in %s", sub, line)
	}
	return line[:i+len(sub)]
}

func join(parts ...[]byte) []byte {
	return bytes.Join(parts, nil)
}

func writeJournal(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func fileLines(t *testing.T, path string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(data, []byte{'\n'})
	// SplitAfter leaves an empty element after the final newline.
	return lines[:len(lines)-1]
}

// gluedRunningJournal writes a journal whose third line holds part of a
// running marker whose append failed, then the running marker appended next,
// as versions before this one left it. It returns the path and the content.
func gluedRunningJournal(t *testing.T) (string, []byte) {
	t.Helper()
	path, committed, claimed := claimedJournal(t, spellingAction("act-glued"), false)
	failed := recordLine(t, later(claimed, StateRunning, time.Second))
	glued := join(committed, failed[:40], recordLine(t, later(claimed, StateRunning, 2*time.Second)))
	writeJournal(t, path, glued)
	return path, glued
}

// Versions before this one wrote a record onto the start of one whose append
// had failed part way, as on a full disk, and the agent could not open the
// journal again. Open reads such a line as the record at its end, the one
// whose append succeeded, and rewrites the file without the starts.
func TestOpenReadsARecordWrittenOntoFailedAppends(t *testing.T) {
	long := strings.Repeat("x", maxResultTextBytes)
	for _, tc := range []struct {
		name string
		// running commits the running marker before the glued line.
		running bool
		// failed and next are the entries of the append that failed and of
		// the append written onto it.
		failed, next func(last Entry) Entry
		glue         func(t *testing.T, failed, next []byte) []byte
		want         State
	}{
		{
			name:   "a few bytes of the running marker",
			failed: func(e Entry) Entry { return later(e, StateRunning, time.Second) },
			next:   func(e Entry) Entry { return later(e, StateRunning, 2*time.Second) },
			glue:   func(_ *testing.T, failed, next []byte) []byte { return join(failed[:5], next) },
			want:   StateOutcomeUnknown,
		},
		{
			name:   "the record start of the running marker",
			failed: func(e Entry) Entry { return later(e, StateRunning, time.Second) },
			next:   func(e Entry) Entry { return later(e, StateRunning, 2*time.Second) },
			glue:   func(_ *testing.T, failed, next []byte) []byte { return join(failed[:len(recordStart)], next) },
			want:   StateOutcomeUnknown,
		},
		{
			name:   "the running marker up to the param named version",
			failed: func(e Entry) Entry { return later(e, StateRunning, time.Second) },
			next:   func(e Entry) Entry { return later(e, StateRunning, 2*time.Second) },
			glue: func(t *testing.T, failed, next []byte) []byte {
				return join(upTo(t, failed, `"params":{"version":`), next)
			},
			want: StateOutcomeUnknown,
		},
		{
			name:   "the running marker into the param that spells a record",
			failed: func(e Entry) Entry { return later(e, StateRunning, time.Second) },
			next:   func(e Entry) Entry { return later(e, StateRunning, 2*time.Second) },
			glue: func(t *testing.T, failed, next []byte) []byte {
				return join(upTo(t, failed, `{\"version\":1,\"entry\":`), next)
			},
			want: StateOutcomeUnknown,
		},
		{
			name:   "the running marker into an escape",
			failed: func(e Entry) Entry { return later(e, StateRunning, time.Second) },
			next:   func(e Entry) Entry { return later(e, StateRunning, 2*time.Second) },
			glue:   func(t *testing.T, failed, next []byte) []byte { return join(upTo(t, failed, `{\`), next) },
			want:   StateOutcomeUnknown,
		},
		{
			name:   "all of the running marker but its last brace",
			failed: func(e Entry) Entry { return later(e, StateRunning, time.Second) },
			next:   func(e Entry) Entry { return later(e, StateRunning, 2*time.Second) },
			glue:   func(_ *testing.T, failed, next []byte) []byte { return join(failed[:len(failed)-2], next) },
			want:   StateOutcomeUnknown,
		},
		{
			name:   "two failed appends of the running marker",
			failed: func(e Entry) Entry { return later(e, StateRunning, time.Second) },
			next:   func(e Entry) Entry { return later(e, StateRunning, 2*time.Second) },
			glue:   func(_ *testing.T, failed, next []byte) []byte { return join(failed[:40], failed[:100], next) },
			want:   StateOutcomeUnknown,
		},
		{
			name:    "an outcome whose output spells a record",
			running: true,
			failed: func(e Entry) Entry {
				return withResult(later(e, StateOutcomeKnown, time.Second), spellingResult(e.Action.ID, e.UpdatedAt))
			},
			next: func(e Entry) Entry {
				return withResult(later(e, StateOutcomeKnown, 2*time.Second), spellingResult(e.Action.ID, e.UpdatedAt))
			},
			glue: func(t *testing.T, failed, next []byte) []byte {
				return join(upTo(t, failed, `"output":"step printed {\"version\":1,`), next)
			},
			want: StateOutcomeKnown,
		},
		{
			name:    "an outcome, then the unknown outcome",
			running: true,
			failed: func(e Entry) Entry {
				return withResult(later(e, StateOutcomeKnown, time.Second), spellingResult(e.Action.ID, e.UpdatedAt))
			},
			next: func(e Entry) Entry { return later(e, StateOutcomeUnknown, 2*time.Second) },
			glue: func(_ *testing.T, failed, next []byte) []byte { return join(failed[:200], next) },
			want: StateOutcomeUnknown,
		},
		{
			name:    "a line longer than a record may be",
			running: true,
			failed: func(e Entry) Entry {
				result := spellingResult(e.Action.ID, e.UpdatedAt)
				result.Output, result.Error = long, long[:maxResultTextBytes/2]
				return withResult(later(e, StateOutcomeKnown, time.Second), result)
			},
			next: func(e Entry) Entry {
				result := spellingResult(e.Action.ID, e.UpdatedAt)
				result.Output, result.Error = long, long[:maxResultTextBytes/2]
				return withResult(later(e, StateOutcomeKnown, 2*time.Second), result)
			},
			glue: func(t *testing.T, failed, next []byte) []byte {
				line := join(failed[:len(failed)-2], next)
				if len(line) <= maxRecordBytes {
					t.Fatalf("glued line has %d bytes, want more than a record's %d", len(line), maxRecordBytes)
				}
				return line
			},
			want: StateOutcomeKnown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := spellingAction("act-glued")
			path, committed, last := claimedJournal(t, action, tc.running)
			next := recordLine(t, tc.next(last))
			writeJournal(t, path, join(committed, tc.glue(t, recordLine(t, tc.failed(last)), next)))
			gluedLine := bytes.Count(committed, []byte{'\n'}) + 1

			journal, err := Open(path)
			if err != nil {
				t.Fatalf("Open() of a line written onto a failed append error = %v", err)
			}
			if got := journal.RecoveredLines(); !slices.Equal(got, []int{gluedLine}) {
				t.Fatalf("RecoveredLines() = %v, want [%d]", got, gluedLine)
			}
			entry, ok := journal.Get(action.ID)
			if !ok || entry.State != tc.want {
				t.Fatalf("entry = %#v, found %t; want state %s", entry, ok, tc.want)
			}
			if tc.want == StateOutcomeKnown && (entry.Result == nil || *entry.Result != *tc.next(last).Result) {
				t.Fatalf("result = %#v, want the outcome whose append succeeded", entry.Result)
			}
			lines := fileLines(t, path)
			if len(lines) < gluedLine || !bytes.Equal(lines[gluedLine-1], next) {
				t.Fatalf("journal line %d after Open() is not the record appended last:\n%s", gluedLine, bytes.Join(lines, nil))
			}
			want := []State{StateReceived, StateReceived, StateRunning, StateOutcomeUnknown}
			if tc.want == StateOutcomeKnown {
				want[3] = StateOutcomeKnown
			}
			if got := journalStates(t, path); !equalStates(got, want) {
				t.Fatalf("journal records = %v, want %v", got, want)
			}

			reopened, err := Open(path)
			if err != nil {
				t.Fatalf("second Open() error = %v", err)
			}
			if got := reopened.RecoveredLines(); len(got) != 0 {
				t.Fatalf("second Open() RecoveredLines() = %v, want none", got)
			}
		})
	}
}

// reportedLine makes a reported record, which cannot follow a received or
// running one, from a running record.
func reportedLine(t *testing.T, running []byte) []byte {
	t.Helper()
	reported := bytes.Replace(running, []byte(`"state":"running"`), []byte(`"state":"reported"`), 1)
	reported = bytes.Replace(reported, []byte(`"lease_token":"lease-1",`), nil, 1)
	if bytes.Equal(reported, running) {
		t.Fatalf("could not make a reported record from %s", running)
	}
	return reported
}

// Only starts of records and whole records before a whole record make a line
// that Open reads; it refuses any other line that does not decode, and leaves
// the file as it was.
func TestOpenRefusesALineThatIsNotFailedAppendsBeforeARecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		line func(t *testing.T, failed, next []byte) []byte
	}{
		{"other bytes before the record", func(_ *testing.T, _, next []byte) []byte {
			return join([]byte(`["x",`), next)
		}},
		{"a part that is not JSON before the record", func(_ *testing.T, _, next []byte) []byte {
			return join(recordStart, []byte(`}`), next)
		}},
		{"a few bytes of a record start, then other bytes", func(_ *testing.T, failed, next []byte) []byte {
			return join([]byte(`{"vers`), failed[len(recordStart):40], next)
		}},
		{"a cut-off record at the end", func(_ *testing.T, failed, next []byte) []byte {
			return join(failed[:40], next[:len(next)-2], []byte{'\n'})
		}},
		{"more after the record", func(_ *testing.T, failed, next []byte) []byte {
			return join(failed[:40], next[:len(next)-1], []byte("x\n"))
		}},
		{"a record that cannot follow the journal", func(t *testing.T, failed, next []byte) []byte {
			return join(failed[:40], reportedLine(t, next))
		}},
		{"a whole record that cannot follow the journal before the record", func(t *testing.T, failed, next []byte) []byte {
			other := bytes.Replace(failed, []byte(`"id":"act-refused"`), []byte(`"id":"act-other"`), 1)
			if bytes.Equal(other, failed) {
				t.Fatalf("could not make a record of another action from %s", failed)
			}
			return join(other[:len(other)-1], next)
		}},
		{"a record that can follow neither the whole record before it nor the journal", func(t *testing.T, failed, next []byte) []byte {
			return join(failed[:len(failed)-1], reportedLine(t, next))
		}},
		{"a whole record, then other bytes, before the record", func(_ *testing.T, failed, next []byte) []byte {
			return join(failed[:len(failed)-1], []byte("x"), next)
		}},
		{"a whole record with a value of the wrong type before the record", func(_ *testing.T, failed, next []byte) []byte {
			return join(failed[:len(failed)-2], []byte(`,"refusal":1}`), next)
		}},
		{"a single record that does not read", func(_ *testing.T, _, next []byte) []byte {
			return join(next[:len(next)-2], []byte(",\n"))
		}},
		// Unmarshal reports a value of the wrong type but fills every other
		// field; the record would apply.
		{"a record with a value of the wrong type", func(_ *testing.T, failed, next []byte) []byte {
			return join(failed[:40], next[:len(next)-2], []byte(`,"refusal":1}`+"\n"))
		}},
		{"a single record with a value of the wrong type", func(_ *testing.T, _, next []byte) []byte {
			return join(next[:len(next)-2], []byte(`,"refusal":1}`+"\n"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, committed, claimed := claimedJournal(t, spellingAction("act-refused"), false)
			failed := recordLine(t, later(claimed, StateRunning, time.Second))
			next := recordLine(t, later(claimed, StateRunning, 2*time.Second))
			data := join(committed, tc.line(t, failed, next))
			writeJournal(t, path, data)

			if _, err := Open(path); err == nil {
				t.Fatal("Open() error = nil, want a refusal")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, data) {
				t.Fatalf("Open() changed the journal it refused:\n%s", after)
			}
		})
	}
}

// The journal never appends a record longer than maxRecordBytes, so a line
// that holds one, or a part longer than one, did not come from it.
func TestOpenRefusesALineWithMoreThanTheJournalAppends(t *testing.T) {
	long := strings.Repeat("x", maxResultTextBytes)
	for _, tc := range []struct {
		name string
		line func(longer, outcome []byte) []byte
	}{
		{"a record longer than the journal appends", func(longer, _ []byte) []byte {
			return longer
		}},
		{"that record after the start of a failed append", func(longer, outcome []byte) []byte {
			return join(outcome[:40], longer)
		}},
		{"a part longer than the journal appends before a record", func(longer, outcome []byte) []byte {
			return join(longer[:len(longer)-2], outcome)
		}},
		{"a whole record longer than the journal appends before a record", func(longer, outcome []byte) []byte {
			return join(longer[:len(longer)-1], outcome)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, committed, running := claimedJournal(t, spellingAction("act-longer"), true)
			result := spellingResult(running.Action.ID, running.UpdatedAt)
			result.Output, result.Error = long, long
			longer := recordLine(t, withResult(later(running, StateOutcomeKnown, time.Second), result))
			if len(longer) <= maxRecordBytes {
				t.Fatalf("record has %d bytes, want more than %d", len(longer), maxRecordBytes)
			}
			outcome := recordLine(t, withResult(later(running, StateOutcomeKnown, 2*time.Second),
				spellingResult(running.Action.ID, running.UpdatedAt)))
			data := join(committed, tc.line(longer, outcome))
			writeJournal(t, path, data)

			if _, err := Open(path); err == nil {
				t.Fatal("Open() error = nil, want a refusal")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, data) {
				t.Fatalf("Open() changed the journal it refused")
			}
		})
	}
}
