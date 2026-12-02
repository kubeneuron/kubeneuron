// SPDX-License-Identifier: Apache-2.0

package actionjournal

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// lifecycleJournal is a journal with an action in each state an agent leaves
// one in: claimed and not started, running, with a known outcome, and
// reported after an unknown outcome. Their records are interleaved.
func lifecycleJournal(t testing.TB) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "actions.jsonl")
	j, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	lease := time.Now().Add(time.Hour)
	received := func(id string) (Entry, error) { return j.RecordReceived(spellingAction(id)) }
	claimed := func(id string) (Entry, error) { return j.SetClaim(id, "lease-1", lease) }
	known := func(id string) (Entry, error) { return j.RecordOutcome(id, *spellingResult(id, time.Now().UTC())) }
	actions := []struct {
		id    string
		steps []func(string) (Entry, error)
	}{
		{"act-claimed", []func(string) (Entry, error){received, claimed}},
		{"act-running", []func(string) (Entry, error){received, claimed, j.MarkRunning}},
		{"act-known", []func(string) (Entry, error){received, claimed, j.MarkRunning, known}},
		{"act-reported", []func(string) (Entry, error){received, claimed, j.MarkRunning, j.MarkOutcomeUnknown, j.MarkReported}},
	}
	for step := 0; ; step++ {
		wrote := false
		for _, action := range actions {
			if step < len(action.steps) {
				if _, err := action.steps[step](action.id); err != nil {
					t.Fatal(err)
				}
				wrote = true
			}
		}
		if !wrote {
			break
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// progress orders the states: an action never goes back.
func progress(s State) int {
	switch s {
	case StateReceived:
		return 0
	case StateRunning:
		return 1
	case StateOutcomeKnown, StateOutcomeUnknown:
		return 2
	case StateReported:
		return 3
	}
	return -1
}

// statesBefore returns, for each line of data and for the end, the state of
// each action in the lines before it.
func statesBefore(t testing.TB, data []byte) []map[string]State {
	t.Helper()
	states := []map[string]State{{}}
	for _, line := range bytes.SplitAfter(data, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var record diskRecord
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		next := map[string]State{}
		for id, state := range states[len(states)-1] {
			next[id] = state
		}
		next[record.Entry.Action.ID] = record.Entry.State
		states = append(states, next)
	}
	return states
}

// openedTwice opens the journal at path, checks what Open leaves, and opens
// it again: the second Open reads what the first wrote and changes nothing.
func openedTwice(t *testing.T, path string) (*Journal, bool) {
	t.Helper()
	j, err := Open(path)
	if err != nil {
		return nil, false
	}
	for id, entry := range j.entries {
		if entry.State == StateRunning {
			t.Fatalf("%s is still running after Open", id)
		}
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Open(path)
	if err != nil {
		t.Fatalf("second Open() error = %v", err)
	}
	if len(again.RecoveredLines()) != 0 || len(again.entries) != len(j.entries) {
		t.Fatalf("second Open: recovered %v, %d entries, want none and %d", again.RecoveredLines(), len(again.entries), len(j.entries))
	}
	for id, entry := range j.entries {
		if entryJSON(t, again.entries[id]) != entryJSON(t, entry) {
			t.Fatalf("second Open: %s = %+v, want %+v", id, again.entries[id], entry)
		}
	}
	if rewritten, err := os.ReadFile(path); err != nil || !bytes.Equal(rewritten, written) {
		t.Fatalf("second Open changed the file (%v)", err)
	}
	return j, true
}

// Whatever the file holds, Open refuses it or returns a journal that a
// second Open reads the same, with no action left running and no more
// actions than records. Reading the file keeps at most one record for each
// 64 bytes of it, and two more: no record that a journal can apply is that
// short, and the records after one that none can apply are not kept.
func FuzzOpen(f *testing.F) {
	data := lifecycleJournal(f)
	f.Add(data)
	f.Add(data[:len(data)-1])
	f.Add(bytes.Replace(data, []byte("}\n{"), []byte("}{"), 2))
	f.Add(bytes.Replace(data, []byte("\n"), []byte("\n"+`{"version":1,"entry":{"action":{"id":`), 1))
	f.Add([]byte("null\n"))
	f.Add([]byte("{}\n{}\n{}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "actions.jsonl")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if file, err := readRecords(path); err == nil && kept(file) > len(data)/64+2 {
			t.Fatalf("%d records kept from %d bytes", kept(file), len(data))
		}
		j, ok := openedTwice(t, path)
		if ok && len(j.entries) > bytes.Count(data, recordStart) {
			t.Fatalf("%d actions from %d records", len(j.entries), bytes.Count(data, recordStart))
		}
	})
}

// A journal damaged anywhere is refused, or opens with each action at least
// as far as the lines before the damage took it: a step that the journal
// shows started is never received again, so the agent does not run it again.
func FuzzOpenDamagedJournal(f *testing.F) {
	data := lifecycleJournal(f)
	before := statesBefore(f, data)
	for op := uint8(0); op < 6; op++ {
		for _, at := range []uint16{0, 1, 40, uint16(bytes.IndexByte(data, '\n')), uint16(len(data) / 2), uint16(len(data) - 1)} {
			f.Add(op, at, byte('"'), []byte("}\n"))
		}
	}
	f.Fuzz(func(t *testing.T, op uint8, pos uint16, value byte, extra []byte) {
		at := int(pos) % (len(data) + 1)
		// line is the first line the damage changes.
		line := bytes.Count(data[:at], []byte{'\n'})
		var damaged []byte
		switch op % 6 {
		case 0: // cut short
			damaged = data[:at]
		case 1: // a byte lost
			if at == len(data) {
				return
			}
			damaged = join(data[:at], data[at+1:])
		case 2: // a byte changed
			if at == len(data) || data[at] == value {
				return
			}
			damaged = join(data[:at], []byte{value}, data[at+1:])
		case 3: // bytes added
			if len(extra) == 0 {
				return
			}
			damaged = join(data[:at], extra, data[at:])
		case 4: // bytes lost
			end := min(at+1+len(extra)%256, len(data))
			if at == len(data) {
				return
			}
			damaged = join(data[:at], data[end:])
		case 5: // a line written twice
			if at == len(data) {
				return
			}
			start := bytes.LastIndexByte(data[:at], '\n') + 1
			end := at + bytes.IndexByte(data[at:], '\n') + 1
			damaged = join(data[:end], data[start:end], data[end:])
			line++
		}
		path := filepath.Join(t.TempDir(), "actions.jsonl")
		if err := os.WriteFile(path, damaged, 0o600); err != nil {
			t.Fatal(err)
		}
		j, ok := openedTwice(t, path)
		if !ok {
			return
		}
		for id, state := range before[line] {
			entry, kept := j.entries[id]
			if !kept || progress(entry.State) < progress(state) {
				t.Fatalf("%s was %s before line %d; after Open: %+v (kept %t)", id, state, line+1, entry, kept)
			}
		}
	})
}

// A journal cut short at any byte, as a power loss leaves it in the middle of
// an append, opens with the action as far as its complete lines took it.
func TestOpenAfterTheJournalIsCutAtEveryByte(t *testing.T) {
	_, data, _ := journalThrough(t, testAction("act-1"), StateRunning, StateOutcomeUnknown, StateReported)
	before := statesBefore(t, data)
	for cut := 0; cut <= len(data); cut++ {
		path := filepath.Join(t.TempDir(), "actions.jsonl")
		if err := os.WriteFile(path, data[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		j, err := Open(path)
		if err != nil {
			t.Fatalf("cut at %d: Open() error = %v", cut, err)
		}
		want := before[bytes.Count(data[:cut], []byte{'\n'})]
		if len(j.entries) != len(want) {
			t.Fatalf("cut at %d: %d actions, want %d", cut, len(j.entries), len(want))
		}
		for id, state := range want {
			if state == StateRunning {
				state = StateOutcomeUnknown
			}
			if got := j.entries[id].State; got != state {
				t.Fatalf("cut at %d: %s is %s, want %s", cut, id, got, state)
			}
		}
	}
}
