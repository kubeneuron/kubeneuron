// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/kubeneuron/kubeneuron/pkg/types"
	"github.com/spf13/cobra"
)

func cmdPools() *cobra.Command {
	cmd := &cobra.Command{
		Use: "pools", Short: "Show add-first availability for accelerator node pools", Args: cobra.NoArgs,
		Long: "Show add-first availability for accelerator node pools. Mixed means that different remediation policies can apply to nodes in this pool, depending on fault class and accelerator vendor. Those policies use different replacement orders. Availability reflects the pool configuration at its last check. The cloud determines capacity for the extra node when it receives the request. ADD-FIRST also shows the last request for a new node that the cloud refused for lack of capacity or quota in the last 7 days, until a later replacement in the pool succeeds; it does not mean that the next request is refused too.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			var answer struct {
				types.PoolAvailabilityView
				Pools []*types.PoolAvailability `json:"pools"`
			}
			if err := holdsShape(client.do("GET", types.PoolAvailabilityPath, nil, &answer), "GET", types.PoolAvailabilityPath, "pool availability"); err != nil {
				return err
			}
			view := answer.PoolAvailabilityView
			view.Pools = withoutNull(answer.Pools)
			if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
				// An empty list is printed as [], as the other lists print it.
				if view.Pools == nil {
					view.Pools = []types.PoolAvailability{}
				}
				return printOperationJSON(cmd, view)
			}
			if len(view.Pools) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No accelerator pools.")
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
			if _, err := fmt.Fprintln(w, "POOL\tCLOUD\tACCELERATOR NODES\tREPLACEMENT POLICY\tCHECKED (UTC)\tREPLACEMENT\tADD-FIRST"); err != nil {
				return err
			}
			for _, row := range view.Pools {
				checked := "—"
				if row.CheckedAt != nil {
					checked = humanTime(*row.CheckedAt)
				}
				replacement := "—"
				if row.ReplacementPolicy != "none" {
					replacement = poolCell(row.ReplacementStatus, row.ReplacementReason, row.ReplacementAction, row.CheckedAt == nil)
				}
				if len(row.AutomaticQualificationReasons) > 0 {
					replacement += " — Automatic would wait for approval: " + strings.Join(row.AutomaticQualificationReasons, "; ")
				}
				if len(row.MissingQualifiedProfiles) > 0 && len(row.AutomaticQualificationReasons) == 0 {
					replacement += " — " + types.MissingProfileMessage(row.MissingQualifiedProfiles)
				}
				for _, note := range row.ReplacementHeld {
					replacement += " — " + note
				}
				if row.ReplacementRunning != "" {
					replacement += " — " + row.ReplacementRunning
				}
				if row.TagsRead != nil && !*row.TagsRead {
					replacement += " — " + poolTagsUnknown(row.TagsUnreadReason)
				}
				status := "not required"
				switch {
				case row.ReplacementPolicy == "RemoveFirst":
				case row.Reason != "" && row.Reason == row.ReplacementReason && row.ReasonCode == row.ReplacementReasonCode:
					status = cmp.Or(row.Status, "unknown") + " — see REPLACEMENT"
				default:
					status = poolCell(row.Status, row.Reason, row.Action, row.CheckedAt == nil)
					if row.Status == "available" && row.SuccessorZone == "AnyPoolZone" && len(row.Zones) > 1 && (row.Cloud == "EKS" || row.Cloud == "AKS") {
						status += " — the new node may join another zone of this pool; pods that need the original zone will not schedule on it"
					}
				}
				if refusal := row.LastCapacityRefusal; refusal != nil && row.ReplacementPolicy != "RemoveFirst" {
					status += " — the cloud refused the last request for a new node at " + humanTime(refusal.At) + ": " + refusal.Reason
				}
				if _, err := fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n", row.Pool, row.Cloud, row.AcceleratorNodes, row.ReplacementPolicy, checked, replacement, status); err != nil {
					return err
				}
			}
			return w.Flush()
		},
	}
	cmd.Flags().Bool("json", false, "print the pool assessments as JSON")
	return cmd
}

// poolTagsUnknown says that the last check did not read the pool's tags, and
// why.
func poolTagsUnknown(reason string) string {
	if reason == types.PoolTagsMachineUnknown {
		return "tags: unknown, the last check could not find the cloud machine of the pool's node"
	}
	return "tags: unknown, the last check could not read them"
}

// poolCell is a status with its reason and action; an unknown status that was
// never checked says so.
func poolCell(status, reason, action string, unchecked bool) string {
	status = cmp.Or(status, "unknown")
	if status == "unknown" && unchecked && reason == "" {
		status += " — not checked yet"
	}
	if reason != "" {
		status += " — " + reason
	}
	if action != "" {
		status += " — " + action
	}
	return status
}
