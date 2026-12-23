// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

func renderHelp(t *testing.T, original bool, args ...string) string {
	t.Helper()
	root := newRootCommand()
	if original {
		root.SetHelpFunc(nil)
	}
	var out strings.Builder
	root.SetOut(&out)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestSubcommandHelpUnchanged(t *testing.T) {
	for _, args := range [][]string{{"nodes", "--help"}, {"help", "nodes"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			want := renderHelp(t, true, args...)
			if !strings.Contains(want, "kubeneuronctl nodes") {
				t.Fatal("expected Cobra to render the nodes help")
			}
			if got := renderHelp(t, false, args...); got != want {
				t.Error("root wrapping changed the nodes help")
			}
		})
	}
}

func TestRootHelpWidth(t *testing.T) {
	before := renderHelp(t, true, "--help")
	after := renderHelp(t, false, "--help")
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
