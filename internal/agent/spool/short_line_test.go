// SPDX-License-Identifier: Apache-2.0

package spool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A damaged line shorter than any event that Append writes, such as "{}" or
// "null", is skipped like any other line that is not an event: the spool
// holds no event for it, so many such lines take no memory each, and the
// events before and after them are replayed.
func TestOpenSkipsALineShorterThanAnyEvent(t *testing.T) {
	empty, err := json.Marshal(types.AgentEvent{})
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != minEventBytes {
		t.Fatalf("an event with no values is %d bytes, minEventBytes is %d", len(empty), minEventBytes)
	}
	for _, tc := range []struct {
		name   string
		damage []byte
		lines  int
	}{
		{"objects", bytes.Repeat([]byte("{}\n"), 1<<16), 1 << 16},
		{"nulls", bytes.Repeat([]byte("null\n"), 1<<16), 1 << 16},
		{"an event without the keys that Append writes", []byte(`{"node":"node-1","xid":79}` + "\n"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "spool.jsonl")
			var disk []byte
			for _, id := range []string{"before", "", "after"} {
				if id == "" {
					disk = append(disk, tc.damage...)
					continue
				}
				line, err := json.Marshal(types.AgentEvent{EventID: id, Node: "node-1", XID: 79})
				if err != nil {
					t.Fatal(err)
				}
				disk = append(append(disk, line...), '\n')
			}
			if err := os.WriteFile(path, disk, 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := Open(path)
			if err != nil {
				t.Fatalf("Open() error = %v", err)
			}
			var logged bytes.Buffer
			s.Logger = slog.New(slog.NewTextHandler(&logged, nil))
			if got := s.Len(); got != 2 {
				t.Fatalf("Len() = %d, want 2", got)
			}
			var ids []string
			if _, err := s.ReplayBatch(context.Background(), 10, func(_ context.Context, ev types.AgentEvent) error {
				ids = append(ids, ev.EventID)
				return nil
			}); err != nil {
				t.Fatalf("ReplayBatch() error = %v", err)
			}
			if want := []string{"before", "after"}; !reflect.DeepEqual(ids, want) {
				t.Fatalf("replayed events = %v, want %v", ids, want)
			}
			if want := fmt.Sprintf("skipped=%d", tc.lines); !strings.Contains(logged.String(), want) {
				t.Fatalf("log = %q, want %s", logged.String(), want)
			}
		})
	}
}

// An event with no values, the shortest that Append writes, is replayed.
func TestReplayTheShortestEvent(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(types.AgentEvent{}); err != nil {
		t.Fatal(err)
	}
	if got := replayAll(t, s); !reflect.DeepEqual(got, []types.AgentEvent{{}}) {
		t.Fatalf("replayed %+v, want the event with no values", got)
	}
}
