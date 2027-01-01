// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/operations"
)

func operationKey() string { return "kubeneuronctl-" + uuid.NewString() }

func printOperationJSON(cmd *cobra.Command, value any) error {
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func cmdReadiness() *cobra.Command {
	command := &cobra.Command{
		Use:   "readiness [node]",
		Short: "Explain fleet or node remediation readiness",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			if len(args) == 1 {
				var item any
				path := "/api/v1/nodes/" + url.PathEscape(args[0]) + "/readiness"
				if err := holdsObject(client.do("GET", path, nil, &item), "GET", path, "readiness", func() bool { return holdsString(item, "node") }); err != nil {
					return err
				}
				return printOperationJSON(cmd, item)
			}
			fleet, err := readAllPages(cmd, client, "/api/v1/readiness", nil, "nodes", "Use the filters on the panel's Readiness page to narrow the fleet")
			if err != nil {
				return err
			}
			if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
				return printOperationJSON(cmd, fleet)
			}
			answer := make([]*readinessItem, len(fleet.Items))
			for i, raw := range fleet.Items {
				if err := json.Unmarshal(raw, &answer[i]); err != nil {
					return fmt.Errorf("readiness of the fleet: %w", err)
				}
			}
			items := withoutNull(answer)
			// A node with no GPUs detected has nothing to assess: it is named
			// at the bottom, not in the table, and counted there if no agent
			// reports from it.
			var assessed []readinessItem
			var noGPUs []string
			silent := 0
			for _, item := range items {
				if item.Decision.State == "NotApplicable" {
					noGPUs = append(noGPUs, item.Node)
					if item.Snapshot.AgentSilentSince != "" {
						silent++
					}
				} else {
					assessed = append(assessed, item)
				}
			}
			if len(items) == 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No nodes.")
				return nil
			}
			// With no node to assess there is no table: only the line about
			// the nodes with no GPUs.
			if len(assessed) > 0 {
				// PROFILE is the runtime profile that selects the node, as its
				// snapshot names it, or "-" where the snapshot names none: for
				// example where no profile selects the node or more than one
				// does, which the explanation under the table tells apart.
				w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
				_, _ = fmt.Fprintln(w, "NODE\tSTATE\tPROFILE\tREASONS")
				for _, item := range assessed {
					_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", item.Node, item.Decision.State, dash(item.Snapshot.Profile.Name), readinessReasons(item))
				}
				if err := w.Flush(); err != nil {
					return err
				}
				printReadinessExplanations(cmd, assessed)
			}
			printNodesWithNoGPUs(cmd, noGPUs, silent, len(assessed) > 0)
			return nil
		},
	}
	command.Flags().Bool("json", false, "print the fleet's readiness as JSON, up to 10000 nodes")
	return command
}

// noGPUsNamed is how many nodes with no GPUs detected the line under the
// readiness table names.
const noGPUsNamed = 10

// printNodesWithNoGPUs prints, at the bottom, one line for the nodes on which
// no GPU was detected: how many there are, the first noGPUsNamed of them,
// and how many of them have no agent that reports. Under a table, a blank
// line sets it apart.
func printNodesWithNoGPUs(cmd *cobra.Command, nodes []string, silent int, underTable bool) {
	if len(nodes) == 0 {
		return
	}
	names := strings.Join(nodes[:min(len(nodes), noGPUsNamed)], ", ")
	if rest := len(nodes) - noGPUsNamed; rest > 0 {
		names += fmt.Sprintf(" and %d more; --json lists them", rest)
	}
	if silent > 0 {
		names += fmt.Sprintf(" (%d without a reporting agent)", silent)
	}
	if underTable {
		_, _ = fmt.Fprintln(cmd.OutOrStdout())
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d %s with no GPUs detected — nothing to assess: %s\n", len(nodes), inventory.Plural(len(nodes), "node", "nodes"), names)
}

type readinessItem struct {
	Node     string `json:"node"`
	Snapshot struct {
		AgentSilentSince  string `json:"agent_silent_since"`
		AgentStartRefusal string `json:"agent_start_refusal"`
		Profile           struct {
			Name string `json:"name"`
		} `json:"profile"`
	} `json:"snapshot"`
	Decision struct {
		State        string   `json:"state"`
		ReasonCodes  []string `json:"reason_codes"`
		HumanSummary string   `json:"human_summary"`
		Explanation  string   `json:"explanation"`
	} `json:"decision"`
	// Hints are absent from an earlier controller.
	Hints []struct {
		Code string `json:"code"`
		Text string `json:"text"`
	} `json:"hints"`
}

// readinessReasons is the REASONS cell of a node: its decision's codes and,
// where they say that the node's agent does not start, why, from the cause
// that its snapshot names. The explanation under the table says the rest.
func readinessReasons(item readinessItem) string {
	reasons := strings.Join(item.Decision.ReasonCodes, ",")
	if slices.Contains(item.Decision.ReasonCodes, "AgentStartRefused") {
		if text := agentStartRefusalText(item.Snapshot.AgentStartRefusal); text != "" {
			reasons += " (" + text + ")"
		}
	}
	return reasons
}

// printReadinessExplanations prints, under the readiness table, what the
// decisions say beyond their state and codes: a text that several nodes
// share once, with its codes and the number of nodes, and any other after
// its node's name. For a decision without an explanation, the text is what
// follows " — " in its summary. The hints on the nodes follow in the same
// way, with a hint's code in place of the codes.
func printReadinessExplanations(cmd *cobra.Command, items []readinessItem) {
	type group struct {
		codes, text string
		nodes       []string
	}
	var groups []*group
	byText := map[string]*group{}
	add := func(node, codes, text string) {
		g := byText[codes+"\x00"+text]
		if g == nil {
			g = &group{codes: codes, text: text}
			byText[codes+"\x00"+text] = g
			groups = append(groups, g)
		}
		g.nodes = append(g.nodes, node)
	}
	for _, item := range items {
		text := item.Decision.Explanation
		if text == "" {
			_, text, _ = strings.Cut(item.Decision.HumanSummary, " — ")
		}
		if text != "" {
			add(item.Node, strings.Join(item.Decision.ReasonCodes, ","), text)
		}
	}
	for _, item := range items {
		for _, hint := range item.Hints {
			if hint.Text != "" {
				add(item.Node, "hint "+hint.Code, hint.Text)
			}
		}
	}
	if len(groups) == 0 {
		return
	}
	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintln(out)
	for _, g := range groups {
		if len(g.nodes) == 1 {
			_, _ = fmt.Fprintf(out, "%s: %s\n", g.nodes[0], g.text)
		} else {
			_, _ = fmt.Fprintf(out, "%s (%d nodes): %s\n", g.codes, len(g.nodes), g.text)
		}
	}
}

// cmdRuntimeContracts groups the read-only runtime contract views. Coverage
// explains how well the configured accelerator runtime profiles cover a node
// or the fleet for one vendor; it never changes what the controller admits.
func cmdRuntimeContracts() *cobra.Command {
	root := &cobra.Command{Use: "runtime-contracts", Short: "Inspect accelerator runtime contract coverage"}
	coverage := &cobra.Command{
		Use:   "coverage [node]",
		Short: "Explain fleet or node runtime contract coverage for one vendor",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			vendor, _ := cmd.Flags().GetString("vendor")
			vendor = strings.TrimSpace(vendor)
			if vendor == "" {
				return fmt.Errorf("--vendor is required")
			}
			query := url.Values{"vendor": []string{vendor}}
			if len(args) == 1 {
				for _, name := range []string{"tenant", "cluster", "cursor", "limit"} {
					if cmd.Flags().Changed(name) {
						return fmt.Errorf("--%s applies to the fleet list only: leave it out when you name a node", name)
					}
				}
				var item any
				path := "/api/v1/nodes/" + url.PathEscape(args[0]) + "/runtime-contract?" + query.Encode()
				if err := holdsObject(client.do("GET", path, nil, &item), "GET", path, "runtime contract coverage", func() bool { return holdsString(item, "version") }); err != nil {
					return err
				}
				return printOperationJSON(cmd, item)
			}
			for _, flag := range []string{"tenant", "cluster", "cursor"} {
				if value, _ := cmd.Flags().GetString(flag); strings.TrimSpace(value) != "" {
					query.Set(flag, value)
				}
			}
			if err := setPageLimit(cmd, query); err != nil {
				return err
			}
			type coverageItem struct {
				Node              string   `json:"node_name"`
				Selection         string   `json:"selection"`
				Attestation       string   `json:"attestation"`
				VerificationDepth string   `json:"verification_depth"`
				ProfileName       string   `json:"profile_name"`
				Reasons           []string `json:"reasons"`
			}
			var response struct {
				Items      []*coverageItem `json:"items"`
				NextCursor string          `json:"next_cursor"`
			}
			path := "/api/v1/runtime-contracts/coverage?" + query.Encode()
			if err := holdsShape(client.do("GET", path, nil, &response), "GET", path, "runtime contract coverage"); err != nil {
				return err
			}
			items := withoutNull(response.Items)
			if len(items) == 0 {
				// Say what was asked for, as incidents does; after a cursor
				// the empty page is the end of the list, not an empty fleet.
				none := "No nodes for vendor " + vendor
				if query.Has("cursor") {
					none = "No more nodes for vendor " + vendor
				}
				if tenant := query.Get("tenant"); tenant != "" {
					none += " in tenant " + tenant
				}
				if cluster := query.Get("cluster"); cluster != "" {
					none += " in cluster " + cluster
				}
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), none+".")
				return nil
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "NODE\tSELECTION\tATTESTATION\tVERIFICATION\tPROFILE\tREASONS")
			for _, item := range items {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", item.Node, item.Selection, item.Attestation, item.VerificationDepth, item.ProfileName, strings.Join(item.Reasons, ","))
			}
			if err := w.Flush(); err != nil {
				return err
			}
			if response.NextCursor != "" {
				// The table is the page; the cursor is how to ask for the next one.
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nnext page: --cursor %s\n", response.NextCursor)
			}
			return nil
		},
	}
	coverage.Flags().String("vendor", "", "accelerator vendor (nvidia, amd, intel, or google); required")
	coverage.Flags().String("tenant", "", "optional tenant scope (kubeneuron.io/tenant node label)")
	coverage.Flags().String("cluster", "", "optional cluster scope (kubeneuron.io/cluster node label)")
	coverage.Flags().String("cursor", "", "opaque cursor from a previous fleet page")
	coverage.Flags().Int("limit", 0, "maximum nodes per fleet page (1-500)")
	root.AddCommand(coverage)
	return root
}

// cmdCandidates prints each candidate as the controller sends it, so a
// controller of another release, whose keys this one may not know, loses
// nothing in the output.
func cmdCandidates() *cobra.Command {
	root := &cobra.Command{Use: "candidates", Short: "Upload and inspect candidate configuration without applying it"}
	upload := &cobra.Command{
		Use:   "upload <file>",
		Short: "Upload a CandidateConfiguration or native candidate CR",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			contentType := "application/yaml"
			if strings.EqualFold(filepath.Ext(args[0]), ".json") {
				contentType = "application/json"
			}
			actor := actorOrLocalUser(cmd)
			query := url.Values{}
			for _, flag := range []string{"tenant", "cluster", "expires-at"} {
				if value, _ := cmd.Flags().GetString(flag); strings.TrimSpace(value) != "" {
					query.Set(strings.ReplaceAll(flag, "-", "_"), value)
				}
			}
			path := "/api/v1/candidates"
			request := url.URL{Path: path, RawQuery: query.Encode()}
			headers := map[string]string{"Idempotency-Key": operationKey(), httpapi.ActorHeader: url.PathEscape(actor)}
			var candidate json.RawMessage
			err = client.doBytes("POST", request.RequestURI(), data, contentType, &candidate, headers)
			if retryWithActorQuery(err) {
				// Preserve the original file, scope and idempotency key.
				query.Set("actor", actor)
				request.RawQuery = query.Encode()
				delete(headers, httpapi.ActorHeader)
				err = client.doBytes("POST", request.RequestURI(), data, contentType, &candidate, headers)
			}
			if err := holdsObject(err, "POST", path, "candidate", func() bool { return rawHoldsString(candidate, "id") }); err != nil {
				return err
			}
			return printOperationJSON(cmd, candidate)
		},
	}
	upload.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	upload.Flags().String("tenant", "", "optional tenant scope")
	upload.Flags().String("cluster", "", "optional cluster scope")
	upload.Flags().String("expires-at", "", "optional RFC3339 expiry (default: 24h)")
	list := &cobra.Command{Use: "list", Short: "List retained candidate configurations", RunE: func(cmd *cobra.Command, _ []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		list, err := readAllPages(cmd, client, "/api/v1/candidates", nil, "candidates", "")
		if err != nil {
			return err
		}
		return printOperationJSON(cmd, list)
	}}
	show := &cobra.Command{Use: "show <candidate-id>", Short: "Show one normalized candidate", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		var candidate json.RawMessage
		path := "/api/v1/candidates/" + url.PathEscape(args[0])
		if err := holdsObject(client.do("GET", path, nil, &candidate), "GET", path, "candidate", func() bool { return rawHoldsString(candidate, "id") }); err != nil {
			return err
		}
		return printOperationJSON(cmd, candidate)
	}}
	revoke := &cobra.Command{Use: "revoke <candidate-id>", Short: "Logically revoke a candidate without deleting its audit trail", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		reason, _ := cmd.Flags().GetString("reason")
		if strings.TrimSpace(reason) == "" {
			return fmt.Errorf("--reason is required")
		}
		actor, _ := cmd.Flags().GetString("actor")
		version, _ := cmd.Flags().GetInt("resource-version")
		var candidate json.RawMessage
		path := "/api/v1/candidates/" + url.PathEscape(args[0])
		err = client.doHeaders("DELETE", path, map[string]any{"actor": actorOrLocalUserValue(actor), "reason": reason, "resource_version": version}, &candidate, map[string]string{"Idempotency-Key": operationKey()})
		if err := holdsObject(err, "DELETE", path, "candidate", func() bool { return rawHoldsString(candidate, "id") }); err != nil {
			return err
		}
		return printOperationJSON(cmd, candidate)
	}}
	revoke.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	revoke.Flags().String("reason", "", "why this candidate is revoked")
	revoke.Flags().Int("resource-version", 0, "optimistic version from candidates show (0 reads current)")
	root.AddCommand(upload, list, show, revoke)
	return root
}

func cmdPreview() *cobra.Command {
	command := &cobra.Command{
		Use:   "preview <candidate-id>",
		Short: "Create a deterministic policy-impact preview for a candidate",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			actor, _ := cmd.Flags().GetString("actor")
			var preview operations.PolicyImpactPreview
			path := "/api/v1/candidates/" + url.PathEscape(args[0]) + "/preview"
			err = client.doHeaders("POST", path, map[string]string{"actor": actorOrLocalUserValue(actor)}, &preview, map[string]string{"Idempotency-Key": operationKey()})
			if err := holdsObject(err, "POST", path, "preview", func() bool { return preview.ID != "" }); err != nil {
				return err
			}
			return printOperationJSON(cmd, preview)
		},
	}
	command.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	return command
}

func cmdHealthCheck() *cobra.Command {
	command := &cobra.Command{
		Use:   "health-check <node>",
		Short: "Request a bounded passive, quick, or extended health check",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			profile, _ := cmd.Flags().GetString("profile")
			reason, _ := cmd.Flags().GetString("reason")
			if reason == "" {
				return fmt.Errorf("--reason is required")
			}
			actor, _ := cmd.Flags().GetString("actor")
			deviceID, _ := cmd.Flags().GetString("device-id")
			body := map[string]any{"actor": actorOrLocalUserValue(actor), "node": args[0], "device_id": deviceID, "profile": profile, "reason": reason}
			var run operations.HealthCheckRun
			err = client.doHeaders("POST", "/api/v1/health-checks", body, &run, map[string]string{"Idempotency-Key": operationKey()})
			if err := holdsObject(err, "POST", "/api/v1/health-checks", "health check", func() bool { return run.ID != "" }); err != nil {
				return err
			}
			if strings.TrimSpace(deviceID) != "" {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "--device-id is recorded with the run; the diagnostic runs on the whole node")
			}
			if err := printOperationJSON(cmd, run); err != nil {
				return err
			}
			printHealthCheckLine(cmd, run, true)
			return nil
		},
	}
	command.Flags().String("profile", string(operations.HealthCheckPassive), "Passive, Quick, or Extended")
	command.Flags().String("reason", "", "why this check is required")
	command.Flags().String("device-id", "", "device from one of the node's accelerator reports, recorded with the run (the diagnostic runs on the whole node)")
	command.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	command.AddCommand(
		&cobra.Command{Use: "list", Short: "List retained health-check runs", RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			list, err := readAllPages(cmd, client, "/api/v1/health-checks", nil, "health checks", "")
			if err != nil {
				return err
			}
			return printOperationJSON(cmd, list)
		}},
		&cobra.Command{Use: "show <run-id>", Short: "Show one health-check run", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			var run operations.HealthCheckRun
			path := "/api/v1/health-checks/" + url.PathEscape(args[0])
			if err := holdsObject(client.do("GET", path, nil, &run), "GET", path, "health check", func() bool { return run.ID != "" }); err != nil {
				return err
			}
			if err := printOperationJSON(cmd, run); err != nil {
				return err
			}
			printHealthCheckLine(cmd, run, false)
			return nil
		}},
		healthCancelCommand(),
	)
	return command
}

// stderrIsTerminal reports whether w, the command's error stream, is a
// terminal. Tests replace it.
var stderrIsTerminal = func(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// printHealthCheckLine prints, after the JSON record and only to a terminal,
// one line for a person: the run's id and state and, when the record has a
// one-line outcome, its outcome. The fields are printed as the record holds
// them; a field with a line break or another control character is not
// printed, and a run without a state prints no line. Its write error is
// ignored, so the exit code stays the record's. A queued request names the
// command that reads its result. A timed-out run with a late result gets a
// second line with that result, under the same rules.
func printHealthCheckLine(cmd *cobra.Command, run operations.HealthCheckRun, request bool) {
	errOut := cmd.ErrOrStderr()
	if !stderrIsTerminal(errOut) || !oneLine(run.ID) || !oneLine(run.State) || strings.TrimSpace(run.State) == "" {
		return
	}
	line := "health check " + run.ID + ": "
	switch outcome := run.Outcome; {
	case outcome == "" || !oneLine(outcome):
		line += run.State
		if outcome == "" && request && run.State == "queued" {
			line += "; read the result with: " + printedCommand(cmd, "kubeneuronctl health-check show "+shellWord(run.ID))
		}
	case startsWithState(outcome, run.State):
		line += outcome
	default:
		line += run.State + " — " + outcome
	}
	_, _ = fmt.Fprintln(errOut, line)
	if late := run.LateResult; late != nil && run.State == "timed_out" && strings.TrimSpace(late.State) != "" && oneLine(late.State) {
		result := late.State
		if late.Outcome != "" && oneLine(late.Outcome) {
			result += " — " + late.Outcome
		}
		_, _ = fmt.Fprintln(errOut, "LATE RESULT: "+result+" (received "+late.ReceivedAt.UTC().Format(time.RFC3339)+"); the check itself stays timed_out")
	}
}

// startsWithState reports whether outcome begins with state and a colon,
// ignoring ASCII letter case: a blocked run's outcome begins "Blocked:".
func startsWithState(outcome, state string) bool {
	if len(outcome) <= len(state) || outcome[len(state)] != ':' {
		return false
	}
	for i := 0; i < len(state); i++ {
		if lowerASCII(outcome[i]) != lowerASCII(state[i]) {
			return false
		}
	}
	return true
}

func lowerASCII(b byte) byte {
	if 'A' <= b && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}

// oneLine reports whether s is valid UTF-8 without a control, format or line
// or paragraph separator character, so that a terminal shows it as it is, on
// one line.
func oneLine(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

func healthCancelCommand() *cobra.Command {
	command := &cobra.Command{Use: "cancel <run-id>", Short: "Cancel an unleased health-check action", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		actor, _ := cmd.Flags().GetString("actor")
		version, _ := cmd.Flags().GetInt("resource-version")
		var run operations.HealthCheckRun
		path := "/api/v1/health-checks/" + url.PathEscape(args[0]) + "/cancel"
		err = client.doHeaders("POST", path, map[string]any{"actor": actorOrLocalUserValue(actor), "resource_version": version}, &run, map[string]string{"Idempotency-Key": operationKey()})
		if err := holdsObject(err, "POST", path, "health check", func() bool { return run.ID != "" }); err != nil {
			return err
		}
		return printOperationJSON(cmd, run)
	}}
	command.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	command.Flags().Int("resource-version", 0, "optimistic version from health-check show (0 reads current)")
	return command
}

func cmdSimulate() *cobra.Command {
	command := &cobra.Command{
		Use:   "simulate <node>",
		Short: "Build a no-side-effect remediation simulation from frozen evidence",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			class, _ := cmd.Flags().GetString("class")
			rationale, _ := cmd.Flags().GetString("rationale")
			if class == "" || rationale == "" {
				return fmt.Errorf("--class and --rationale are required")
			}
			actor, _ := cmd.Flags().GetString("actor")
			action, _ := cmd.Flags().GetString("action")
			scope, _ := cmd.Flags().GetString("scope")
			deviceID, _ := cmd.Flags().GetString("device-id")
			body := map[string]any{"actor": actorOrLocalUserValue(actor), "node": args[0], "class": class, "rationale": rationale,
				"action": action, "scope": scope, "device_id": deviceID}
			var simulation operations.RemediationSimulation
			err = client.doHeaders("POST", "/api/v1/simulations", body, &simulation, map[string]string{"Idempotency-Key": operationKey()})
			if err := holdsObject(err, "POST", "/api/v1/simulations", "simulation", func() bool { return simulation.ID != "" }); err != nil {
				return err
			}
			return printOperationJSON(cmd, simulation)
		},
	}
	command.Flags().String("class", "", "problem class selected by the policy")
	command.Flags().String("rationale", "", "operator rationale recorded in audit")
	command.Flags().String("action", "", "requested semantic accelerator action")
	command.Flags().String("scope", "", "node, physical-device, or partition")
	command.Flags().String("device-id", "", "target device ID")
	command.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	command.AddCommand(
		&cobra.Command{Use: "list", Short: "List frozen remediation simulations", RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			list, err := readAllPages(cmd, client, "/api/v1/simulations", nil, "simulations", "")
			if err != nil {
				return err
			}
			return printOperationJSON(cmd, list)
		}},
		&cobra.Command{Use: "show <simulation-id>", Short: "Show one frozen remediation simulation", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			var simulation operations.RemediationSimulation
			path := "/api/v1/simulations/" + url.PathEscape(args[0])
			if err := holdsObject(client.do("GET", path, nil, &simulation), "GET", path, "simulation", func() bool { return simulation.ID != "" }); err != nil {
				return err
			}
			return printOperationJSON(cmd, simulation)
		}},
		simulationIncidentCommand(),
	)
	return command
}

func simulationIncidentCommand() *cobra.Command {
	command := &cobra.Command{Use: "incident <simulation-id>", Short: "Create or attach the incident represented by a permitted simulation", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		rationale, _ := cmd.Flags().GetString("rationale")
		if strings.TrimSpace(rationale) == "" {
			return fmt.Errorf("--rationale is required")
		}
		actor, _ := cmd.Flags().GetString("actor")
		version, _ := cmd.Flags().GetInt("resource-version")
		var incident any
		err = client.doHeaders("POST", "/api/v1/incidents/from-simulation", map[string]any{"actor": actorOrLocalUserValue(actor), "simulation_id": args[0], "rationale": rationale, "resource_version": version}, &incident, map[string]string{"Idempotency-Key": operationKey()})
		if err := holdsObject(err, "POST", "/api/v1/incidents/from-simulation", "incident", func() bool { return holdsString(incident, "id") }); err != nil {
			return err
		}
		return printOperationJSON(cmd, incident)
	}}
	command.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	command.Flags().String("rationale", "", "why the simulation should become an incident")
	command.Flags().Int("resource-version", 0, "optimistic version from simulate show (0 reads current)")
	return command
}

func cmdAutonomy() *cobra.Command {
	root := &cobra.Command{Use: "autonomy", Short: "Manage bounded GPU autonomy plans"}
	root.AddCommand(
		&cobra.Command{Use: "list", Short: "List autonomy plans", RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			list, err := readAllPages(cmd, client, "/api/v1/autonomy/plans", nil, "autonomy plans", "")
			if err != nil {
				return err
			}
			return printOperationJSON(cmd, list)
		}},
		autonomyShowCommand(), autonomyCreateCommand(), autonomyMutationCommand("approve <plan-id>", "Approve an autonomy plan for one required role", "approve", true),
		autonomyAttachSimulationCommand(), autonomyRolloutCommand(),
		autonomyMutationCommand("pause <plan-id>", "Pause an autonomy plan before further effects", "pause", false),
		autonomyMutationCommand("resume <plan-id>", "Resume a paused plan at a fresh canary", "resume", false),
		autonomyMutationCommand("rollback <plan-id>", "Roll back an autonomy plan", "rollback", false),
	)
	return root
}

func autonomyAttachSimulationCommand() *cobra.Command {
	command := &cobra.Command{Use: "attach-simulation <plan-id> <simulation-id>", Short: "Bind a permitted frozen simulation to a draft autonomy plan", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		actor, _ := cmd.Flags().GetString("actor")
		version, _ := cmd.Flags().GetInt("resource-version")
		var plan operations.GPUAutonomyPlan
		path := "/api/v1/autonomy/plans/" + url.PathEscape(args[0]) + "/simulation"
		err = client.doHeaders("POST", path, map[string]any{"actor": actorOrLocalUserValue(actor), "simulation_id": args[1], "resource_version": version}, &plan, map[string]string{"Idempotency-Key": operationKey()})
		if err := holdsObject(err, "POST", path, "plan", func() bool { return plan.ID != "" }); err != nil {
			return err
		}
		return printOperationJSON(cmd, plan)
	}}
	command.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	command.Flags().Int("resource-version", 0, "optimistic version from autonomy show (0 reads current)")
	return command
}

func autonomyRolloutCommand() *cobra.Command {
	return &cobra.Command{Use: "rollout <plan-id>", Short: "Show canary, bake, expansion and effect observations", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		var rollout operations.AutonomyRollout
		path := "/api/v1/autonomy/plans/" + url.PathEscape(args[0]) + "/rollout"
		if err := holdsObject(client.do("GET", path, nil, &rollout), "GET", path, "rollout", func() bool { return rollout.ID != "" }); err != nil {
			return err
		}
		return printOperationJSON(cmd, rollout)
	}}
}

func autonomyShowCommand() *cobra.Command {
	return &cobra.Command{Use: "show <plan-id>", Short: "Show plan, approvals and rollout link", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		var plan operations.GPUAutonomyPlan
		path := "/api/v1/autonomy/plans/" + url.PathEscape(args[0])
		if err := holdsObject(client.do("GET", path, nil, &plan), "GET", path, "plan", func() bool { return plan.ID != "" }); err != nil {
			return err
		}
		return printOperationJSON(cmd, plan)
	}}
}

func autonomyCreateCommand() *cobra.Command {
	command := &cobra.Command{Use: "create <json-file>", Short: "Create a time-bounded autonomy plan from JSON", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		payload, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		var raw map[string]any
		if err := json.Unmarshal(payload, &raw); err != nil {
			return fmt.Errorf("autonomy plan must be JSON: %w", err)
		}
		actor, _ := cmd.Flags().GetString("actor")
		if planActor, present := raw["actor"]; !present {
			raw["actor"] = actorOrLocalUserValue(actor)
		} else if cmd.Flags().Changed("actor") && planActor != actor {
			return fmt.Errorf("--actor %q and the plan's actor %q differ: remove one of them", actor, fmt.Sprint(planActor))
		}
		var plan operations.GPUAutonomyPlan
		err = client.doHeaders("POST", "/api/v1/autonomy/plans", raw, &plan, map[string]string{"Idempotency-Key": operationKey()})
		if err := holdsObject(err, "POST", "/api/v1/autonomy/plans", "plan", func() bool { return plan.ID != "" }); err != nil {
			return err
		}
		return printOperationJSON(cmd, plan)
	}}
	command.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	return command
}

func autonomyMutationCommand(use, short, operation string, needsRole bool) *cobra.Command {
	command := &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		actor, _ := cmd.Flags().GetString("actor")
		version, _ := cmd.Flags().GetInt("resource-version")
		body := map[string]any{"actor": actorOrLocalUserValue(actor), "resource_version": version}
		if needsRole {
			role, _ := cmd.Flags().GetString("role")
			if role == "" {
				return fmt.Errorf("--role is required")
			}
			body["role"] = role
		}
		if operation != "approve" {
			reason, _ := cmd.Flags().GetString("reason")
			if reason == "" {
				return fmt.Errorf("--reason is required")
			}
			body["reason"] = reason
		}
		var plan operations.GPUAutonomyPlan
		path := "/api/v1/autonomy/plans/" + url.PathEscape(args[0]) + "/" + operation
		err = client.doHeaders("POST", path, body, &plan, map[string]string{"Idempotency-Key": operationKey()})
		if err := holdsObject(err, "POST", path, "plan", func() bool { return plan.ID != "" }); err != nil {
			return err
		}
		return printOperationJSON(cmd, plan)
	}}
	command.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	command.Flags().Int("resource-version", 0, "optimistic version from autonomy show (0 reads current)")
	if needsRole {
		command.Flags().String("role", "", "required approval role")
	} else {
		command.Flags().String("reason", "", "audited lifecycle reason")
	}
	return command
}

func cmdAuditEvents() *cobra.Command {
	command := &cobra.Command{Use: "audit-events", Short: "Query immutable operational audit events", RunE: func(cmd *cobra.Command, _ []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		query := url.Values{}
		for _, flag := range []string{"kind", "tenant", "cluster", "resource-id", "decision-id", "request-id", "action", "since", "until", "cursor"} {
			if value, _ := cmd.Flags().GetString(flag); value != "" {
				query.Set(strings.ReplaceAll(flag, "-", "_"), value)
			}
		}
		if err := setPageLimit(cmd, query); err != nil {
			return err
		}
		var response any
		path := "/api/v1/audit-events"
		if encoded := query.Encode(); encoded != "" {
			path += "?" + encoded
		}
		var headers map[string]string
		if actor, _ := cmd.Flags().GetString("actor"); strings.TrimSpace(actor) != "" {
			headers = map[string]string{httpapi.AuditActorHeader: url.PathEscape(strings.TrimSpace(actor))}
		}
		if err := client.doHeaders("GET", path, nil, &response, headers); err != nil {
			return err
		}
		return printOperationJSON(cmd, response)
	}}
	for _, flag := range []string{"kind", "tenant", "cluster", "actor", "resource-id", "decision-id", "request-id", "action", "since", "until", "cursor"} {
		command.Flags().String(flag, "", "audit filter")
	}
	command.Flags().Int("limit", 0, "maximum audit events to return (1-500)")
	return command
}

func actorOrLocalUserValue(actor string) string {
	if strings.TrimSpace(actor) != "" {
		return actor
	}
	if user := os.Getenv("USER"); user != "" {
		return user
	}
	return "unknown"
}
