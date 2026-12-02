// SPDX-License-Identifier: Apache-2.0

package spool

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A damaged line longer than any event is skipped like any other line that
// is not an event: the events before and after it are replayed, and the agent
// does not fail to open its spool at every start.
func TestOpenSkipsALineLongerThanAnyEvent(t *testing.T) {
	for name, damage := range map[string][]byte{
		"text":        []byte(strings.Repeat("x", maxLineBytes+1)),
		"zero bytes":  make([]byte, 3*maxLineBytes),
		"buffer size": []byte(strings.Repeat("x", maxLineBytes)),
	} {
		t.Run(name, func(t *testing.T) {
			path := t.TempDir() + "/spool.jsonl"
			var disk []byte
			for i, id := range []string{"before", "", "after"} {
				if i == 1 {
					disk = append(append(disk, damage...), '\n')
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
			if !strings.Contains(logged.String(), "skipped=1") {
				t.Fatalf("log = %q, want the skipped line counted", logged.String())
			}
		})
	}
}
