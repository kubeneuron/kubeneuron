// SPDX-License-Identifier: Apache-2.0

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// The product prints kubeneuronctl commands for a person to run: in its
// messages, its hints and its errors. Every one names a command that exists:
// the first word after kubeneuronctl is a command, and a word after a command
// that only groups others is one of them.
func TestPrintedKubeneuronctlCommandsExist(t *testing.T) {
	printed := regexp.MustCompile(`kubeneuronctl((?: [a-z][a-z-]*)+)`)
	// Sentences that name the binary itself, not a command.
	prose := map[string]bool{"against": true, "and": true, "binary": true, "command": true, "found": true, "here": true, "is": true, "of": true, "on": true, "runs": true, "says": true, "uses": true, "was": true}
	root := newRootCommand()
	seen := 0
	check := func(path, text string) {
		for _, match := range printed.FindAllStringSubmatch(text, -1) {
			words := strings.Fields(match[1])
			if prose[words[0]] {
				continue
			}
			seen++
			command := root
			for i, word := range words {
				child := subcommand(command, word)
				if child == nil {
					if i == 0 || !command.Runnable() {
						t.Errorf("%s: %q names no command: %q has no subcommand %q", path, match[0], command.CommandPath(), word)
					}
					break
				}
				command = child
			}
		}
	}
	// The panel and the installer print commands too.
	for _, path := range []string{"../../web/dist/index.html", "../../deploy/install.sh", "../../hack/tls-rotate.sh", "../../hack/tls-emergency-recover.sh"} {
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		check(path, string(text))
	}
	err := filepath.WalkDir("../..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == ".git" || entry.Name() == "vendor" || entry.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			literal, ok := node.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			text, err := strconv.Unquote(literal.Value)
			if err != nil {
				return true
			}
			check(path, text)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatal("found no printed kubeneuronctl command; the walk is broken")
	}
}

func subcommand(parent *cobra.Command, name string) *cobra.Command {
	for _, child := range parent.Commands() {
		if child.Name() == name || child.HasAlias(name) {
			return child
		}
	}
	return nil
}
