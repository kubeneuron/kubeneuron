// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// The CLI reference is pinned to the command tree: every command and flag
// kubeneuronctl ships is on the page, in the row of its command, and every
// command and flag the page names exists.

const referenceCLIPath = "../../docs/reference-cli.md"

var (
	cliCodeSpanRe = regexp.MustCompile("`([^`]+)`")
	cliFlagRe     = regexp.MustCompile("(?:^|[\\s\\[|(`/])--([a-z][a-z0-9-]*)")
	cliWordRe     = regexp.MustCompile(`^[a-z][a-z0-9-]*(?:\|[a-z][a-z0-9-]*)*$`)
)

// sharedFlags are documented once, in the prose after the command table,
// for every command that accepts them: "`--actor` defaults to `$USER`" and
// "For mutations that accept `--resource-version`".
var sharedFlags = []string{"actor", "resource-version"}

// proseFlags are documented for named commands in prose: "Decision commands
// also take `--reason`", "`remediate` targets a GPU with `--gpu-uuid`/`--gpu`"
// and "For `audit-events`, … pass a page size from 1 to 500 with `--limit`".
var proseFlags = map[string][]string{
	"audit-events": {"limit"},
	"approve":      {"reason"},
	"reject":       {"reason"},
	"remediate":    {"gpu-uuid", "gpu"},
}

// referenceCLIKnownGaps lists the differences between the page and the
// command tree that are known and not yet corrected. An entry that no longer
// matches a difference fails the test, so the list only shrinks.
var referenceCLIKnownGaps = map[string]bool{
	"flag not in its row: acknowledge --reason":       true,
	"flag not in its row: audit-events --action":      true,
	"flag not in its row: audit-events --decision-id": true,
	"flag not in its row: audit-events --resource-id": true,
	"flag not in its row: audit-events --since":       true,
	"flag not in its row: audit-events --until":       true,
	"flag not in its row: autonomy approve --role":    true,
	"flag not in its row: autonomy pause --reason":    true,
	"flag not in its row: autonomy resume --reason":   true,
	"flag not in its row: autonomy rollback --reason": true,
	"flag not in its row: health-check --device-id":   true,
	"flag not in its row: passwd --cost":              true,
	"flag not in its row: reject --impact-digest":     true,
	"no row: completion":                              true,
	"no row: completion bash":                         true,
	"no row: completion fish":                         true,
	"no row: completion powershell":                   true,
	"no row: completion zsh":                          true,
}

// cliPage is what the reference page documents: the flags named in each
// command's rows, and every flag and command path named anywhere.
type cliPage struct {
	rowFlags map[string]map[string]bool // command path -> flags in its rows
	named    []string                   // problems with names the page uses
	anyFlag  map[string]bool            // every flag named anywhere
}

// shippedCommands walks the tree for every command an operator can run.
// Cobra's own help command is not ours to document.
func shippedCommands(root *cobra.Command) map[string]*cobra.Command {
	out := map[string]*cobra.Command{}
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			if sub.Hidden || sub.Name() == "help" {
				continue
			}
			out[commandPath(sub)] = sub
			walk(sub)
		}
	}
	walk(root)
	return out
}

func commandPath(c *cobra.Command) string {
	return strings.TrimPrefix(c.CommandPath(), "kubeneuronctl ")
}

// resolveCommands reads the command path at the start of words, starting
// from parent, and returns the commands it names (more than one for an
// `a|b` alternative) and the words after the path. A word that is neither a
// subcommand nor an operand placeholder is reported through bad.
func resolveCommands(parent *cobra.Command, words []string, bad func(string)) ([]*cobra.Command, []string) {
	cur := []*cobra.Command{parent}
	i := 0
	for ; i < len(words); i++ {
		w := words[i]
		if !cliWordRe.MatchString(w) || !hasSubcommands(cur[0]) {
			break
		}
		var next []*cobra.Command
		for _, alt := range strings.Split(w, "|") {
			sub := findSubcommand(cur[0], alt)
			if sub == nil {
				bad(commandPath(cur[0]) + " has no subcommand " + alt)
				return nil, nil
			}
			next = append(next, sub)
		}
		cur = next
		if len(cur) > 1 {
			i++
			break
		}
	}
	return cur, words[i:]
}

func hasSubcommands(c *cobra.Command) bool {
	for _, sub := range c.Commands() {
		if !sub.Hidden && sub.Name() != "help" {
			return true
		}
	}
	return false
}

func findSubcommand(c *cobra.Command, name string) *cobra.Command {
	for _, sub := range c.Commands() {
		if sub.Name() == name || sub.HasAlias(name) {
			return sub
		}
	}
	return nil
}

func flagsIn(s string) []string {
	var out []string
	for _, m := range cliFlagRe.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}

// hasFlag reports whether c accepts --name, its own or inherited.
func hasFlag(c *cobra.Command, name string) bool {
	if name == "help" {
		return true
	}
	return c.Flags().Lookup(name) != nil || c.InheritedFlags().Lookup(name) != nil ||
		c.Root().PersistentFlags().Lookup(name) != nil
}

// readCLIPage reads the command tables of the page. In a command row the
// first cell holds the command spans: the first names the full path after
// `kubeneuronctl`, a later one is either another full path or a sibling of
// the first (`kubeneuronctl candidates list`, `show <id>`). A flag in a span
// belongs to that span's command and must exist there; a flag in the purpose
// cell documents the row's commands when they accept it.
func readCLIPage(t *testing.T, root *cobra.Command, page string) cliPage {
	t.Helper()
	p := cliPage{rowFlags: map[string]map[string]bool{}, anyFlag: map[string]bool{}}
	bad := func(s string) { p.named = append(p.named, s) }
	document := func(c *cobra.Command, flag string) {
		path := commandPath(c)
		if p.rowFlags[path] == nil {
			p.rowFlags[path] = map[string]bool{}
		}
		p.rowFlags[path][flag] = true
	}
	for _, f := range flagsIn(page) {
		p.anyFlag[f] = true
	}
	for _, line := range strings.Split(page, "\n") {
		if !strings.HasPrefix(line, "| `kubeneuronctl ") {
			// Prose: a full command path must exist.
			for _, s := range cliCodeSpanRe.FindAllStringSubmatch(line, -1) {
				if rest, ok := strings.CutPrefix(s[1], "kubeneuronctl "); ok {
					resolveCommands(root, strings.Fields(rest), bad)
				}
			}
			continue
		}
		cells := splitCLIRow(line)
		var rowCommands []*cobra.Command
		var first []*cobra.Command
		for _, s := range cliCodeSpanRe.FindAllStringSubmatch(cells[0], -1) {
			var cmds []*cobra.Command
			var rest []string
			if after, ok := strings.CutPrefix(s[1], "kubeneuronctl "); ok {
				cmds, rest = resolveCommands(root, strings.Fields(after), bad)
				if first == nil {
					first = cmds
				}
			} else if first != nil {
				cmds, rest = resolveCommands(first[0].Parent(), strings.Fields(s[1]), bad)
			}
			for _, c := range cmds {
				if c == root {
					continue
				}
				rowCommands = append(rowCommands, c)
				for _, f := range flagsIn(strings.Join(rest, " ")) {
					if !hasFlag(c, f) {
						bad(commandPath(c) + " has no flag --" + f)
					}
					document(c, f)
				}
				if p.rowFlags[commandPath(c)] == nil {
					p.rowFlags[commandPath(c)] = map[string]bool{}
				}
			}
		}
		if len(cells) > 1 {
			for _, f := range flagsIn(strings.Join(cells[1:], " ")) {
				for _, c := range rowCommands {
					if hasFlag(c, f) {
						document(c, f)
					}
				}
			}
		}
	}
	if len(p.rowFlags) < 20 {
		t.Fatalf("only found %d documented commands on %s; the table shape changed and this test stopped checking anything", len(p.rowFlags), referenceCLIPath)
	}
	return p
}

// splitCLIRow splits a Markdown table row into cells; a pipe inside a code
// span is part of the cell.
func splitCLIRow(line string) []string {
	line = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "|"), "|")
	var cells []string
	var cell strings.Builder
	inCode := false
	for _, r := range line {
		if r == '`' {
			inCode = !inCode
		}
		if r == '|' && !inCode {
			cells = append(cells, strings.TrimSpace(cell.String()))
			cell.Reset()
			continue
		}
		cell.WriteRune(r)
	}
	return append(cells, strings.TrimSpace(cell.String()))
}

func referenceCLIDifferences(root *cobra.Command, p cliPage) []string {
	diffs := append([]string(nil), p.named...)
	for path, c := range shippedCommands(root) {
		documented, ok := p.rowFlags[path]
		if !ok {
			// A group that only holds subcommands is documented by its
			// subcommands' rows.
			if hasSubcommands(c) && !strings.ContainsAny(c.Use, "<[") && documentedBelow(p, path) {
				continue
			}
			diffs = append(diffs, "no row: "+path)
			continue
		}
		c.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
			if !f.Hidden && !documented[f.Name] && !documentedInProse(p, path, f.Name) {
				diffs = append(diffs, "flag not in its row: "+path+" --"+f.Name)
			}
		})
	}
	root.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		if !f.Hidden && !p.anyFlag[f.Name] {
			diffs = append(diffs, "global flag not on the page: --"+f.Name)
		}
	})
	for f := range p.anyFlag {
		if !anyCommandHasFlag(root, f) {
			diffs = append(diffs, "no command has flag --"+f)
		}
	}
	sort.Strings(diffs)
	return diffs
}

func documentedInProse(p cliPage, path, flag string) bool {
	if !p.anyFlag[flag] {
		return false
	}
	for _, f := range append(append([]string(nil), sharedFlags...), proseFlags[path]...) {
		if f == flag {
			return true
		}
	}
	return false
}

func documentedBelow(p cliPage, path string) bool {
	for documented := range p.rowFlags {
		if strings.HasPrefix(documented, path+" ") {
			return true
		}
	}
	return false
}

func anyCommandHasFlag(root *cobra.Command, name string) bool {
	if hasFlag(root, name) {
		return true
	}
	for _, c := range shippedCommands(root) {
		if hasFlag(c, name) {
			return true
		}
	}
	return false
}

func TestReferenceCLIPageMatchesCommandTree(t *testing.T) {
	page, err := os.ReadFile(referenceCLIPath)
	if err != nil {
		t.Fatal(err)
	}
	root := newRootCommand()
	diffs := referenceCLIDifferences(root, readCLIPage(t, root, string(page)))
	seen := map[string]bool{}
	for _, d := range diffs {
		seen[d] = true
		if !referenceCLIKnownGaps[d] {
			t.Errorf("%s: %s", referenceCLIPath, d)
		}
	}
	for gap := range referenceCLIKnownGaps {
		if !seen[gap] {
			t.Errorf("known gap %q is no longer a difference; remove it from referenceCLIKnownGaps", gap)
		}
	}
}
