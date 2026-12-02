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
	"time"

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

// An event whose raw text would make its line longer than replay reads is
// kept: Append cuts the end of the raw text, at a character boundary, so that
// the line fits, and replay returns the event with its other values.
func TestAppendCutsARawTextThatReplayCouldNotRead(t *testing.T) {
	ev := types.AgentEvent{EventID: "event-1", Node: "node-1", GPUIndex: 2, GPUUUID: "GPU-1",
		PCIAddr: "0000:3b:00.0", XID: 79, Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	one := ev
	one.Raw = "x"
	line, err := json.Marshal(one)
	if err != nil {
		t.Fatal(err)
	}
	// x is a raw text of "x" that gives a line of length bytes, newline included.
	x := func(length int) string { return strings.Repeat("x", length-len(line)) }
	type tc struct {
		name string
		raw  string
		// min is the shortest line, newline included, that Append may
		// write: it cuts no more of an ASCII raw text than it must, nor more
		// of other text than the rest of a character.
		min int
	}
	cases := []tc{
		{"at the limit", x(maxLineBytes), maxLineBytes},
		{"one byte over", x(maxLineBytes + 1), maxLineBytes},
		{"far over", x(3 * maxLineBytes), maxLineBytes},
		{"escaped", strings.Repeat(`NVRM: <"\`+"\x01>", maxLineBytes/4), 0},
		{"not UTF-8", strings.Repeat("NVRM: \xff", maxLineBytes/4), 0},
	}
	for pad := range 4 {
		cases = append(cases, tc{fmt.Sprintf("four-byte characters after %d bytes", pad),
			strings.Repeat("x", pad) + strings.Repeat("\U0001D11E", maxLineBytes/4), maxLineBytes - 3})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "spool.jsonl")
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			var logged bytes.Buffer
			s.Logger = slog.New(slog.NewTextHandler(&logged, nil))
			in := ev
			in.Raw = tc.raw
			if err := s.Append(in); err != nil {
				t.Fatalf("Append() error = %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.IndexByte(data, '\n') != len(data)-1 || len(data) > maxLineBytes || len(data) < tc.min {
				t.Fatalf("Append wrote %d bytes, want one line of %d to %d bytes", len(data), tc.min, maxLineBytes)
			}
			// The text that replay would return for the whole raw text.
			whole, err := json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			var want types.AgentEvent
			if err := json.Unmarshal(whole, &want); err != nil {
				t.Fatal(err)
			}
			got := replayAll(t, s)
			if len(got) != 1 {
				t.Fatalf("replayed %d events, want 1", len(got))
			}
			if !strings.HasPrefix(want.Raw, got[0].Raw) {
				t.Fatalf("replayed raw text of %d bytes is not the start of the raw text", len(got[0].Raw))
			}
			cut := len(got[0].Raw) < len(want.Raw)
			if cut != strings.Contains(logged.String(), "kept_bytes=") {
				t.Fatalf("raw text cut = %v, log = %q", cut, logged.String())
			}
			got[0].Raw, want.Raw = "", ""
			if !reflect.DeepEqual(got[0], want) {
				t.Fatalf("replayed %+v, want %+v", got[0], want)
			}
		})
	}
}

// An event too long for a line that replay reads even without its raw text
// is refused, and the spool is left as it was.
func TestAppendRefusesAnEventTooLongWithoutItsRawText(t *testing.T) {
	fault := func(detail string) *types.FaultSignal {
		return &types.FaultSignal{Vendor: "amd", Source: "kmsg", Code: "ring-timeout",
			Attributes: map[string]string{"detail": detail}}
	}
	ev := types.AgentEvent{EventID: "event-1", Node: "node-1", GPUIndex: -1, Fault: fault(""),
		Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	line, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		// line is the length of the event's line without its raw text,
		// newline included.
		line    int
		refused bool
	}{
		{"fits", maxLineBytes, false},
		{"one byte too long", maxLineBytes + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "spool.jsonl")
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			in := ev
			in.Fault = fault(strings.Repeat("x", tc.line-len(line)-1))
			in.Raw = "NVRM: Xid"
			err = s.Append(in)
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.refused {
				if err == nil || s.Len() != 0 || len(data) != 0 {
					t.Fatalf("Append() error = %v, Len() = %d, %d bytes on disk; want refused, nothing written", err, s.Len(), len(data))
				}
				return
			}
			if err != nil || len(data) != maxLineBytes {
				t.Fatalf("Append() error = %v, %d bytes on disk; want a line of %d bytes", err, len(data), maxLineBytes)
			}
			got := replayAll(t, s)
			if len(got) != 1 || got[0].Raw != "" || got[0].Fault == nil || got[0].Fault.Attributes["detail"] != in.Fault.Attributes["detail"] {
				t.Fatalf("replayed %d events, want the event without its raw text", len(got))
			}
		})
	}
}
