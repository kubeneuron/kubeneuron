// SPDX-License-Identifier: Apache-2.0

package storeschema

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store"
)

func TestMark(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{errors.New("connection refused"), ""},
		{store.ErrNoTables, NoTables},
		{fmt.Errorf("check: %w", store.ErrNoTables), NoTables},
		{&store.SchemaHeadError{Found: 0, Opened: 41}, "other-schema-version/0/41"},
		{fmt.Errorf("check: %w", &store.SchemaHeadError{Found: 42, Opened: 41}), "other-schema-version/42/41"},
	} {
		if got := Mark(tc.err); got != tc.want {
			t.Errorf("Mark(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// Every mark this binary writes reads back as its own message; any other
// mark reads as UnknownReadyMessage and its value is not repeated.
func TestReadyMessage(t *testing.T) {
	if got := ReadyMessage(""); got != "" {
		t.Fatalf("no mark: %q", got)
	}
	noTables := ReadyMessage(Mark(store.ErrNoTables))
	head := ReadyMessage(Mark(&store.SchemaHeadError{Found: 40, Opened: 41}))
	if noTables == "" || head == "" || noTables == head || noTables == UnknownReadyMessage || head == UnknownReadyMessage {
		t.Fatalf("messages: %q, %q", noTables, head)
	}
	if !strings.Contains(head, " 40,") || !strings.Contains(head, " 41") {
		t.Fatalf("versions missing: %q", head)
	}
	for _, mark := range []string{
		"tables-on-fire",
		"No-Tables",
		"no-tables/1/2",
		"other-schema-version",
		"other-schema-version/40",
		"other-schema-version/40/41/42",
		"other-schema-version/-1/41",
		"other-schema-version/+40/41",
		"other-schema-version/040/41",
		"other-schema-version/40/4100000000",
		"other-schema-version/40/<script>",
		"other-schema-version/40/41 ",
	} {
		if got := ReadyMessage(mark); got != UnknownReadyMessage {
			t.Errorf("ReadyMessage(%q) = %q, want the unknown-mark message", mark, got)
		}
	}
}
