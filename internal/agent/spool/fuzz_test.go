// SPDX-License-Identifier: Apache-2.0

package spool

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// spoolLines is a spool file of three events as Append writes them.
func spoolLines(t testing.TB) []byte {
	t.Helper()
	var data []byte
	for i, xid := range []int{48, 79, 94} {
		line, err := json.Marshal(types.AgentEvent{EventID: string(rune('a' + i)), Node: "node-1", GPUIndex: i,
			XID: xid, Raw: "NVRM: Xid", Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
		data = append(append(data, line...), '\n')
	}
	return data
}

// committedEvents are the events of the lines of data that replay reads: a
// final line without a newline was never committed, and a line that is not
// an event, or is longer or shorter than any event, is skipped.
func committedEvents(data []byte) []types.AgentEvent {
	var events []types.AgentEvent
	lines := bytes.SplitAfter(data, []byte{'\n'})
	for _, line := range lines {
		if len(line) == 0 || line[len(line)-1] != '\n' || len(line) > maxLineBytes || len(line) <= minEventBytes {
			continue
		}
		var event types.AgentEvent
		if json.Unmarshal(line, &event) == nil {
			events = append(events, event)
		}
	}
	return events
}

func replayAll(t *testing.T, s *Spool) []types.AgentEvent {
	t.Helper()
	var sent []types.AgentEvent
	for {
		n, err := s.ReplayBatch(context.Background(), 64, func(_ context.Context, ev types.AgentEvent) error {
			sent = append(sent, ev)
			return nil
		})
		if err != nil {
			t.Fatalf("ReplayBatch() error = %v", err)
		}
		if n == 0 {
			return sent
		}
	}
}

// Whatever a spool file holds, the spool opens, replays each event of its
// committed lines once and in order, and is empty afterwards: a damaged line
// loses its own event and no other. It holds at most one event for each line
// as long as the shortest event that Append writes.
func FuzzOpenAndReplay(f *testing.F) {
	valid := spoolLines(f)
	f.Add(valid)
	f.Add(valid[:len(valid)-1])
	f.Add(append(append([]byte(nil), valid...), "{\"event_id\":"...))
	f.Add([]byte("null\n{}\n[]\n\n\"x\"\n"))
	f.Add(bytes.Replace(valid, []byte("\n"), nil, 1))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "spool.jsonl")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Open(path)
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		if s.Len() > len(data)/(minEventBytes+1) {
			t.Fatalf("Len() = %d from %d bytes", s.Len(), len(data))
		}
		want := committedEvents(data)
		if s.Len() != len(want) {
			t.Fatalf("Len() = %d, want %d", s.Len(), len(want))
		}
		got := replayAll(t, s)
		if len(got) != len(want) {
			t.Fatalf("replayed %d events, want %d", len(got), len(want))
		}
		for i := range want {
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Fatalf("event %d = %+v, want %+v", i, got[i], want[i])
			}
		}
		if s.Len() != 0 {
			t.Fatalf("Len() after replay = %d", s.Len())
		}
		again, err := Open(path)
		if err != nil || again.Len() != 0 {
			t.Fatalf("reopen after replay: Len() = %v, error = %v", again, err)
		}
	})
}

// A spool cut short at any byte, as a power loss leaves it in the middle of
// an append, replays the events of its complete lines, each once.
func TestReplayAfterTheSpoolIsCutAtEveryByte(t *testing.T) {
	data := spoolLines(t)
	all := committedEvents(data)
	for cut := 0; cut <= len(data); cut++ {
		path := filepath.Join(t.TempDir(), "spool.jsonl")
		if err := os.WriteFile(path, data[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Open(path)
		if err != nil {
			t.Fatalf("cut at %d: Open() error = %v", cut, err)
		}
		lines := bytes.Count(data[:cut], []byte{'\n'})
		got := replayAll(t, s)
		if len(got) != lines || (lines > 0 && !reflect.DeepEqual(got, all[:lines])) {
			t.Fatalf("cut at %d: replayed %+v, want the first %d events", cut, got, lines)
		}
	}
}
