// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"net/url"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// cmdHealth prints what the controller last read from every accelerator
// health source (GET /api/v1/accelerator-health).
func cmdHealth() *cobra.Command {
	c := &cobra.Command{
		Use:   "health [node]",
		Short: "Show each node's accelerator health per source (healthy, fault, unknown, ignored, no-signal) with the rule and why",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd)
			if err != nil {
				return err
			}
			path := types.AcceleratorHealthPath
			node, _ := cmd.Flags().GetString("node")
			if len(args) != 0 {
				if node != "" && node != args[0] {
					return fmt.Errorf("the node argument and --node must name the same node")
				}
				node = args[0]
			}
			if node != "" {
				path += "?node=" + url.QueryEscape(node)
			}
			var answer struct {
				types.AcceleratorHealthView
				Rows []*types.AcceleratorHealthRow `json:"rows"`
			}
			if err := holdsObject(holdsShape(c.do("GET", path, nil, &answer), "GET", path, "accelerator health"), "GET", path, "accelerator health", func() bool { return answer.ProfileVersion != "" }); err != nil {
				return err
			}
			view := answer.AcceleratorHealthView
			view.Rows = withoutNull(answer.Rows)
			if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
				return printOperationJSON(cmd, view)
			}
			printHealth(cmd.OutOrStdout(), view)
			return nil
		},
	}
	c.Flags().String("node", "", "show only this node (exact name)")
	c.Flags().Bool("json", false, "print the view as JSON")
	return c
}

// The table explains the missing source; JSON retains the reported condition names.
const missingGPUConditions = "No GPU health condition is reported on this node. This source needs a platform component that publishes one (on EKS, the node monitoring agent; on AKS, node problem detector). Other sources are not affected."

func printHealth(out io.Writer, view types.AcceleratorHealthView) {
	if len(view.Rows) == 0 {
		_, _ = fmt.Fprintln(out, "No accelerator health read yet.")
		return
	}
	// A node without an accelerator is one line after the table.
	var table, bare []types.AcceleratorHealthRow
	for _, r := range view.Rows {
		if r.Source == "agent" && (r.Reason == "agent-report-unavailable" || r.Reason == "agent-report-stale") {
			node := r.Node
			if len(validation.IsDNS1123Subdomain(node)) != 0 {
				node = "<node>"
			}
			r.Why += " Check the agent Pod: kubectl -n <namespace> get pods -o wide --field-selector spec.nodeName=" + node
			bare = append(bare, r)
		} else if r.State == types.HealthRowNoAccelerator {
			bare = append(bare, r)
		} else {
			table = append(table, r)
		}
	}
	if len(table) != 0 {
		printHealthTable(out, table)
	}
	for _, r := range bare {
		_, _ = fmt.Fprintf(out, "%s: %s\n", r.Node, r.Why)
	}
	if view.Truncated {
		_, _ = fmt.Fprintf(out, "Truncated at %d %s; use --node to see one node.\n", len(view.Rows), inventory.Plural(len(view.Rows), "row", "rows"))
	}
}

func printHealthTable(out io.Writer, rows []types.AcceleratorHealthRow) {
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NODE\tSOURCE\tPROFILE\tRULE\tCLASS\tDEVICE\tSTATE\tREASON\tREAD\tWHY")
	for _, r := range rows {
		read := "-"
		if !r.ReadAt.IsZero() {
			read = humanTime(r.ReadAt)
		}
		why := r.Why
		if r.Source == "kubernetes-node" && r.Profile == "nvidia" && r.Rule == "conditions" && r.State == "unknown" {
			why = missingGPUConditions
		}
		node := r.Node
		if node == "" {
			node = "(all)"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			node, r.Source, dash(r.Profile), dash(r.Rule), dash(string(r.Class)), dash(r.Device), r.State, dash(r.Reason), read, dash(why))
	}
	_ = w.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
