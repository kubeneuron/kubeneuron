// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

func TestRootHelpWidth(t *testing.T) {
	help := func(original bool) string {
		t.Helper()
		root := newRootCommand()
		if original {
			root.SetHelpFunc(nil)
		}
		var out strings.Builder
		root.SetOut(&out)
		root.SetArgs([]string{"--help"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	before, after := help(true), help(false)
	if after == "" || strings.Join(strings.Fields(after), " ") != strings.Join(strings.Fields(before), " ") {
		t.Fatal("wrapping changed the words in the help")
	}
	column := 25 // Command descriptions.
	for _, line := range strings.Split(after, "\n") {
		if line == "Flags:" {
			column = 28
		}
		if indent := len(line) - len(strings.TrimLeft(line, " ")); indent > 6 && indent != column {
			t.Errorf("continuation starts after %d spaces, want %d: %q", indent, column, line)
		}
		if len(line) > 80 {
			t.Errorf("help line exceeds 80 columns: %q", line)
		}
	}
}
