// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// Wrap only the top-level command and flag descriptions. Leave the command
// definitions alone: Cobra also uses them in completions and subcommand help.
func wrapRootHelp(root *cobra.Command) {
	render := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if cmd != root {
			render(cmd, args)
			return
		}
		out := cmd.OutOrStdout()
		var text strings.Builder
		cmd.SetOut(&text)
		render(cmd, args)
		cmd.SetOut(out)
		for line := range strings.SplitSeq(strings.TrimSuffix(text.String(), "\n"), "\n") {
			if _, err := fmt.Fprintln(out, wrapHelpLine(line)); err != nil {
				return
			}
		}
	})
}

func wrapHelpLine(line string) string {
	const width = 80
	if len(line) <= width {
		return line
	}

	// Cobra pads command names with at least one space. Flag names may
	// include a shorthand and type, then at least two spaces before usage.
	entry := strings.TrimLeft(line, " ")
	gap := " "
	if strings.HasPrefix(entry, "-") {
		gap = "  "
	}
	_, description, ok := strings.Cut(entry, gap)
	if !ok {
		return line
	}
	column := len(line) - len(strings.TrimLeft(description, " "))
	indent := strings.Repeat(" ", column)
	var result strings.Builder
	for len(line) > width {
		i := strings.LastIndexByte(line[:width+1], ' ')
		if i <= column {
			break // Never split an option or a word.
		}
		result.WriteString(line[:i])
		result.WriteByte('\n')
		line = indent + line[i+1:]
	}
	return result.String() + line
}
