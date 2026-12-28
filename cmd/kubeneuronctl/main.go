// SPDX-License-Identifier: Apache-2.0

// Command kubeneuronctl is the operator CLI for KubeNeuron.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var version = "dev"

func main() {
	if err := newRootCommand().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// newRootCommand assembles the full operator CLI. It is separate from main so
// tests can assert which commands ship without executing any of them.
func newRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "kubeneuronctl",
		Short:         "Operator CLI for KubeNeuron",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().String("server", "http://localhost:8080", "controller base URL")
	root.PersistentFlags().String("token", "", "bearer token (prefer --token-file or KUBENEURONCTL_TOKEN)")
	root.PersistentFlags().String("token-file", "", "file containing the bearer token")
	root.PersistentFlags().String("ca-file", "", "PEM file with the CA that signed the controller's certificate, added to the system roots (or KUBENEURONCTL_CA_FILE)")

	root.AddCommand(
		cmdStatus(), cmdNodes(), cmdIncidents(), cmdReport(), cmdApprove(),
		cmdReject(), cmdAcknowledge(), cmdResolve(), cmdRemediate(), cmdPause(), cmdResume(),
		cmdPasswd(), cmdReadiness(), cmdCandidates(), cmdPreview(), cmdHealthCheck(),
		cmdSimulate(), cmdAutonomy(), cmdAuditEvents(), cmdRuntimeContracts(),
		cmdRuntimeQualifications(), cmdHealth(), cmdPools(),
	)
	// Set argument rules on the assembled commands before Cobra adds its
	// help command, which takes a variable-length command path.
	root.InitDefaultCompletionCmd()
	requireDeclaredArgs(root)
	wrapRootHelp(root)
	return root
}

// Commands that take operands declare their Args alongside their usage.
// Groups still show help when called alone. Cobra otherwise skips argument
// validation on a group without a Run function.
func requireDeclaredArgs(parent *cobra.Command) {
	for _, cmd := range parent.Commands() {
		if cmd.Args == nil {
			cmd.Args = cobra.NoArgs
		}
		if !cmd.Runnable() {
			cmd.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
		}
		requireDeclaredArgs(cmd)
	}
}

func cmdPasswd() *cobra.Command {
	cost := 0
	cmd := &cobra.Command{
		Use:   "passwd",
		Short: "Generate a bcrypt password hash for the panel users Secret",
		Long: `Reads a password (without echo when stdin is a terminal) and prints its
bcrypt hash — the value format for spec.auth.users Secret entries.

"Change a panel password" in docs/install.md shows a pipeline that passes
the hash to kubectl on standard input.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			password, err := readPassword(cmd)
			if err != nil {
				return err
			}
			if len(password) == 0 {
				return fmt.Errorf("password is empty")
			}
			if len(password) > 72 {
				return fmt.Errorf("bcrypt limits passwords to 72 bytes")
			}
			hash, err := bcrypt.GenerateFromPassword(password, cost)
			if err != nil {
				return err
			}
			fmt.Println(string(hash))
			return nil
		},
	}
	cmd.Flags().IntVar(&cost, "cost", 12, "bcrypt cost factor (10-14 is sensible)")
	return cmd
}

func readPassword(cmd *cobra.Command) ([]byte, error) {
	stdin := int(os.Stdin.Fd())
	if term.IsTerminal(stdin) {
		fmt.Fprint(os.Stderr, "Password: ")
		password, err := term.ReadPassword(stdin)
		fmt.Fprintln(os.Stderr)
		return password, err
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
	if err != nil {
		return nil, err
	}
	return []byte(strings.TrimRight(string(raw), "\r\n")), nil
}

// releaseTag is the form of a published release tag. Only a controller
// version of this form goes into the release link, so the controller's answer
// cannot choose the URL the CLI prints.
var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$`)

// storeOlderStatus follows "automation paused: true" when the controller
// paused because the store is older than the one it last used.
const storeOlderStatus = "Automation was paused by the controller: the workflow store is older than the one this controller last used (restored from a backup or replaced). A pause and approval decisions made after that point are not in this store. Check the incidents waiting for approval and the cordons on your nodes: kubeneuronctl incidents --state AWAITING_APPROVAL\nWhen you have checked them, resume automation: kubeneuronctl resume"

// storeOtherStatus follows "automation paused: true" when the controller
// paused because the store is not the one it last used.
const storeOtherStatus = "Automation was paused by the controller: this is not the workflow store this controller last used (the store's ID differs from the one recorded on the controller's Lease). This store may not hold the incidents, approval decisions, pause and cooldowns of the store used before. Check which database or file the controller is configured to use. Then check the incidents waiting for approval and the cordons on your nodes: kubeneuronctl incidents --state AWAITING_APPROVAL\nWhen you have checked them, resume automation: kubeneuronctl resume"

// pausedByLine says who paused automation and when, so a person can tell why
// it stands: an operator, the controller, or startup, which is how the
// controller pauses when it starts or takes the lead with executionMode
// Paused. "" while automation runs, or when the controller does not say.
func pausedByLine(pause httpapi.PauseInfo) string {
	if !pause.Paused || pause.ChangedAt == nil {
		return ""
	}
	if pause.Actor == "" {
		return "  paused at " + humanTime(*pause.ChangedAt)
	}
	return "  paused by " + pause.Actor + " at " + humanTime(*pause.ChangedAt)
}

// versionDiffersLine says when this CLI and the controller report different
// versions. It compares only what the controller returned; a development
// build of the CLI, or a controller that reports no version, says nothing.
func versionDiffersLine(cli, controller string, reported bool) string {
	if !reported || cli == "" || cli == "dev" || cli == controller {
		return ""
	}
	line := fmt.Sprintf("This kubeneuronctl is %s, the controller is %s. Commands and their output can differ between versions", cli, controller)
	if releaseTag.MatchString(controller) {
		line += ". Use the kubeneuronctl of the controller's version: https://github.com/kubeneuron/kubeneuron/releases/tag/" + controller
	}
	return line
}

func cmdStatus() *cobra.Command {
	return &cobra.Command{Use: "status", Short: "Fleet health summary", RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := newClient(cmd)
		if err != nil {
			return err
		}
		var build struct {
			Version string `json:"version"`
		}
		reported := true
		// An empty answer says no more than null: the version is not reported.
		if err := c.do("GET", "/api/v1/version", nil, &build); err != nil && !errors.As(err, new(emptyAnswer)) {
			var response *responseError
			if !errors.As(err, &response) || response.code != http.StatusNotFound {
				return err
			}
			build.Version = "version not reported (this controller is from a release that does not report it)"
			reported = false
		} else if build.Version == "" {
			build.Version = "version not reported"
			reported = false
		}
		// Every controller release answers with "paused"; an answer without
		// it would print the automation as running.
		var pauseAnswer json.RawMessage
		err = holdsObject(c.do("GET", "/api/v1/pause", nil, &pauseAnswer), "GET", "/api/v1/pause", "pause state", func() bool {
			var fields map[string]json.RawMessage
			return json.Unmarshal(pauseAnswer, &fields) == nil && (string(fields["paused"]) == "true" || string(fields["paused"]) == "false")
		})
		if err != nil {
			return err
		}
		var pause httpapi.PauseInfo
		if err := json.Unmarshal(pauseAnswer, &pause); err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		// The pause line is printed also when the controller fails to list
		// the incidents: a pause or resume that could not be stored sends the
		// person here, and the store is then likely failing for the list too.
		// An answer that is not a list is refused with nothing printed.
		printPause := func() {
			_, _ = fmt.Fprintln(out, "controller:", build.Version)
			if line := versionDiffersLine(version, build.Version, reported); line != "" {
				_, _ = fmt.Fprintln(out, line)
			}
			_, _ = fmt.Fprintf(out, "automation paused: %v\n", pause.Paused)
			if line := pausedByLine(pause); line != "" {
				_, _ = fmt.Fprintln(out, line)
			}
			if pause.Paused && pause.StoreOlder {
				_, _ = fmt.Fprintln(out, storeOlderStatus)
			}
			if pause.Paused && pause.StoreOther {
				_, _ = fmt.Fprintln(out, storeOtherStatus)
			}
		}
		var incidents []*types.Incident
		if err := holdsShape(c.do("GET", "/api/v1/incidents", nil, &incidents), "GET", "/api/v1/incidents", "list of incidents"); err != nil {
			if errors.As(err, new(*responseError)) {
				printPause()
			}
			return err
		}
		incidents = slices.DeleteFunc(incidents, func(inc *types.Incident) bool { return inc == nil })
		// An incident that only records a GPU's lifetime count of errors can
		// stay open for months; it is counted on a line of its own.
		byState, lifetimeCounts := map[types.IncidentState]int{}, 0
		for _, inc := range incidents {
			if detect.ObservedLifetimeCount(inc) {
				lifetimeCounts++
				continue
			}
			byState[inc.State]++
		}
		// The summary is read before the first line is printed, so that an
		// answer without one is refused with nothing printed. A summary that
		// cannot be read is said in its line below, as before.
		var data map[string]string
		summaryErr := c.do("GET", "/api/v1/inventory-summary", nil, &data)
		if summaryErr == nil || errors.As(summaryErr, new(emptyAnswer)) {
			if err := holdsObject(summaryErr, "GET", "/api/v1/inventory-summary", "inventory summary", func() bool { return data["schemaVersion"] != "" }); err != nil {
				return err
			}
		}
		printPause()
		if line := unloadedConfigLine(c, time.Now()); line != "" {
			_, _ = fmt.Fprintln(out, line)
		}
		unread := 0
		for _, inc := range incidents {
			if held, err := statusHold(c, inc); err != nil {
				unread++
			} else if held != nil {
				_, _ = fmt.Fprintf(out, "incident %s waits: %s\n", inc.ID, held.Result)
			}
			if line := types.RemoveFirstHeld(inc); line != "" {
				_, _ = fmt.Fprintln(out, line)
			}
			if line := types.RemoveFirstUnsettledLine(inc); line != "" {
				_, _ = fmt.Fprintln(out, line)
			}
		}
		if unread > 0 {
			_, _ = fmt.Fprintf(out, "wait reasons of %d %s could not be read; run kubeneuronctl incidents show <id> for one of them\n",
				unread, inventory.Plural(unread, "incident", "incidents"))
		}
		_, _ = fmt.Fprint(out, providerHoldLines(c))
		_, _ = fmt.Fprint(out, notificationDropLines(c))
		_, _ = fmt.Fprintf(out, "incidents: %d total\n", len(incidents)-lifetimeCounts)
		for _, state := range []types.IncidentState{
			types.StateOpen, types.StateObserving, types.StateEvaluating,
			types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying,
			types.StateNeedsHuman, types.StateResolved, types.StateExpired, types.StateSuperseded,
		} {
			if n := byState[state]; n > 0 {
				_, _ = fmt.Fprintf(out, "  %-18s %d\n", state, n)
			}
		}
		if lifetimeCounts > 0 {
			_, _ = fmt.Fprintln(out, detect.LifetimeCountLine(lifetimeCounts))
		}
		_, _ = fmt.Fprint(out, storeRetentionLines(c))
		if summaryErr != nil {
			_, _ = fmt.Fprintln(out, "GPU inventory unknown: controller summary unavailable")
			return nil
		}
		s, err := inventory.Parse(data, time.Now())
		if err != nil {
			return err
		}
		switch {
		case s.Diagnostic != "":
			_, _ = fmt.Fprintln(out, "GPU inventory:", inventory.DiagnosticText(s))
		case s.ReportingNodes == 0:
			_, _ = fmt.Fprintf(out, "GPU inventory unknown: no fresh agent reports (%d %s accelerator resources)\n", s.AdvertisedNodes, inventory.Plural(s.AdvertisedNodes, "node advertises", "nodes advertise"))
		case s.GPUs == 0 && s.AdvertisedNodes == 0:
			_, _ = fmt.Fprintln(out, "GPU inventory: agents report zero GPUs and no node advertises an accelerator resource")
		case s.GPUs == 0:
			_, _ = fmt.Fprintln(out, "GPU inventory: agents report zero GPUs; check the driver and nvidia-smi on the selected nodes")
		default:
			_, _ = fmt.Fprintf(out, "GPU inventory: %d %s across %d reporting %s\n", s.GPUs, inventory.Plural(s.GPUs, "GPU", "GPUs"), s.ReportingNodes, inventory.Plural(s.ReportingNodes, "node", "nodes"))
		}
		if s.UnselectedNodes > 0 {
			_, _ = fmt.Fprintln(out, inventory.UnselectedNodesText(s.UnselectedNodes))
		}
		if s.ResetConfirmed {
			_, _ = fmt.Fprintln(out, "Reset attested on at least one GPU")
		} else if s.NodeLevelActions != inventory.ActionsDisabled {
			_, _ = fmt.Fprintln(out, "Reset unconfirmed: no fresh DCGM reset attestation. See docs/quickstart.md#check-gpu-visibility.")
		}

		return nil
	}}
}

// storeRetentionLines says how long the store keeps incidents and events, as
// the next retention pass applies it, and how the last pass stands. A window
// the controller raised names the configured one and what raised it.
func storeRetentionLines(c *client) string {
	var info httpapi.StoreRetentionInfo
	if err := c.do("GET", httpapi.StoreRetentionPath, nil, &info); err != nil {
		var response *responseError
		if errors.As(err, &response) && response.code == http.StatusNotFound {
			return "store retention: not reported (this controller is from a release that does not report it)\n"
		}
		return "store retention unknown: " + err.Error() + "\n"
	}
	window := func(w httpapi.RetentionWindowInfo) string {
		if w.AppliedSeconds == 0 {
			return "kept until the store is deleted"
		}
		line := store.InHours(time.Duration(w.AppliedSeconds) * time.Second)
		if w.ConfiguredSeconds != w.AppliedSeconds {
			line += " (raised from " + store.InHours(time.Duration(w.ConfiguredSeconds)*time.Second) + ": " + info.FloorReason + ")"
		}
		return line
	}
	lines := "store retention:\n  incidents: " + window(info.Incidents) + "\n  events: " + window(info.Events) + "\n"
	if pass := lastPassLine(info); pass != "" {
		lines += "  last pass: " + pass + "\n"
	}
	return lines
}

// lastPassLine says how the controller's last retention pass stands; "" when
// it does not say, as a standby does. A pass that finished with other windows
// than the ones that apply now says so: the next pass applies these.
func lastPassLine(info httpapi.StoreRetentionInfo) string {
	pass := info.LastPass
	if pass == nil {
		return ""
	}
	at := ""
	if pass.At != nil {
		at = humanTime(*pass.At)
	}
	switch pass.State {
	case "running":
		return "running since " + at + "; records older than these periods are still being deleted"
	case "interrupted":
		return "interrupted at " + at + "; it continues within the hour"
	case "failed":
		return "failed at " + at + "; the next pass, within the hour, tries again. If it keeps failing, see the controller log"
	case "finished":
		if pass.EventsSeconds == info.Events.AppliedSeconds && pass.IncidentsSeconds == info.Incidents.AppliedSeconds {
			return "finished " + at
		}
		return "finished " + at + " with earlier periods; the next pass, within the hour, applies the periods above"
	case "none":
		return "none yet since this controller became the leader"
	default:
		// A state this CLI does not know, from a newer controller.
		return strings.TrimSpace(pass.State + " " + at)
	}
}

// unloadedConfigThreshold is how long a published configuration may stay
// unloaded before status reports it: the kubelet refreshes the mounted copy
// a minute or two after the operator writes it.
const unloadedConfigThreshold = 5 * time.Minute

// unloadedConfigLine names changed configuration files the controller could
// not load, at once, a node pause set the leader could not write while the
// files load, and a configuration the operator published that the controller
// has not loaded for longer than the threshold; "" otherwise, also when the
// controller does not say what was published.
func unloadedConfigLine(c *client, now time.Time) string {
	var info struct {
		SourceDigest   string     `json:"source_digest"`
		ReloadFailedAt *time.Time `json:"reload_failed_at"`
		ReloadFailure  string     `json:"reload_failure"`
		PauseSetSince  *time.Time `json:"pause_set_not_written_since"`
		Published      *struct {
			Digest string    `json:"config_digest"`
			At     time.Time `json:"published_at"`
			Error  string    `json:"error"`
		} `json:"published"`
	}
	if err := c.do("GET", "/api/v1/runtime-config", nil, &info); err != nil {
		return ""
	}
	var lines []string
	if info.ReloadFailedAt != nil {
		format := configFilesNotLoadedStatus
		if info.ReloadFailure == httpapi.ReloadFailurePauseSetNotWritten {
			format = pauseSetNotWrittenStatus
		}
		lines = append(lines, fmt.Sprintf(format, info.ReloadFailedAt.UTC().Format(time.RFC3339)))
	} else if info.PauseSetSince != nil {
		lines = append(lines, fmt.Sprintf(pauseSetNotWrittenFilesLoadedStatus, info.PauseSetSince.UTC().Format(time.RFC3339)))
	}
	p := info.Published
	if p != nil && p.Error == "" && p.Digest != "" && !p.At.IsZero() && p.Digest != info.SourceDigest {
		if age := now.Sub(p.At); age > unloadedConfigThreshold {
			lines = append(lines, fmt.Sprintf("configuration published %s ago is not loaded by the controller", age.Round(time.Second)))
		}
	}
	return strings.Join(lines, "\n")
}

// configFilesNotLoadedStatus is the status line while the configuration
// files cannot be loaded; %s is when they first failed.
const configFilesNotLoadedStatus = "the controller has failed to load its configuration files since %s: it runs the configuration it loaded before and holds every step except notifications; see `runtime configuration reload failed` in the controller log"

// pauseSetNotWrittenStatus is the status line for that failure; %s is when
// the reload first failed.
const pauseSetNotWrittenStatus = "the controller has not put its configuration files in force since %s: at the last try it read them but could not write the node pause set to its store; it runs the configuration it loaded before and holds every step except notifications; see `runtime configuration reload failed` in the controller log"

// pauseSetNotWrittenFilesLoadedStatus is the status line, with leader
// election, while the leader cannot write the node pause set to its store but
// the files load; %s is when the write first failed.
const pauseSetNotWrittenFilesLoadedStatus = "the controller has not written the node pause set to its store since %s: its configuration files are loaded, but a pause removed from them still holds its node until the write succeeds; see `applying node configuration reload failed` in the controller log"

func cmdNodes() *cobra.Command {
	nodes := &cobra.Command{Use: "nodes", Short: "List nodes and their GPU state", RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := newClient(cmd)
		if err != nil {
			return err
		}
		var nodes []*nodeRow
		if err := holdsShape(c.do("GET", "/api/v1/nodes", nil, &nodes), "GET", "/api/v1/nodes", "list of nodes"); err != nil {
			return err
		}
		return printNodes(cmd.OutOrStdout(), withoutNull(nodes), time.Now())
	}}
	nodes.AddCommand(cmdNodeTopology(), cmdNodeGPUs())
	return nodes
}

// cmdNodeGPUs prints the GPUs that one node's agent reported, with the index
// and UUID that remediate --gpu-uuid takes. It reads GET /api/v1/nodes/{node}
// and writes nothing.
func cmdNodeGPUs() *cobra.Command {
	c := &cobra.Command{
		Use:   "gpus <node>",
		Short: "List the GPUs that a node's agent reported, by index and UUID",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := newClient(cmd)
			if err != nil {
				return err
			}
			var node types.Node
			path := "/api/v1/nodes/" + url.PathEscape(args[0])
			if err := holdsObject(cl.do("GET", path, nil, &node), "GET", path, "node", func() bool { return node.Name != "" }); err != nil {
				return err
			}
			gpus := append([]types.GPUInfo{}, node.GPUs...)
			sort.SliceStable(gpus, func(i, j int) bool { return gpus[i].Index < gpus[j].Index })
			if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
				return printOperationJSON(cmd, gpus)
			}
			return printNodeGPUs(cmd.OutOrStdout(), args[0], node.AgentLastSeen.IsZero(), gpus)
		},
	}
	c.Flags().Bool("json", false, "print the GPUs as a JSON array of {index, uuid, model}")
	return c
}

// printNodeGPUs prints one line per GPU, or says why there is none.
func printNodeGPUs(out io.Writer, node string, neverSeen bool, gpus []types.GPUInfo) error {
	if len(gpus) == 0 {
		if neverSeen {
			_, err := fmt.Fprintf(out, "node %s: its agent has not registered, so no GPUs are known; \"kubeneuronctl nodes\" shows when the agent was last seen\n", node)
			return err
		}
		_, err := fmt.Fprintf(out, "node %s: its agent reported no GPUs, so there is no UUID for remediate --gpu-uuid; remediate without it opens an incident for the whole node\n", node)
		return err
	}
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "INDEX\tUUID\tMODEL")
	for _, g := range gpus {
		model := g.Model
		if model == "" {
			model = "-"
		}
		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\n", g.Index, g.UUID, model)
	}
	return w.Flush()
}

// nodeRow is a node as the node list sends it, with the cause that the
// controller names where the node's agent does not start.
type nodeRow struct {
	types.Node
	AgentStartRefusal string `json:"agent_start_refusal"`
}

// printNodes prints the node table at now. AGENT LAST SEEN says when the
// node's agent last reported and, where the agent does not start, why.
func printNodes(out io.Writer, nodes []nodeRow, now time.Time) error {
	if len(nodes) == 0 {
		_, err := fmt.Fprintln(out, "No nodes.")
		return err
	}
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tPLATFORM\tGPUS\tPAUSED\tAGENT LAST SEEN")
	for _, n := range nodes {
		lastSeen := "never"
		if !n.AgentLastSeen.IsZero() {
			lastSeen = now.Sub(n.AgentLastSeen).Round(time.Second).String() + " ago"
		}
		if text := agentStartRefusalText(n.AgentStartRefusal); text != "" {
			lastSeen += " (" + text + ")"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%v\t%s\n", n.Name, n.Platform, len(n.GPUs), n.Paused, lastSeen)
	}
	return w.Flush()
}

// agentStartRefusalText is the short text for why a node's agent does not
// start, from the cause that the controller names, never from the agent's own
// output. An earlier controller names no cause, and a cause this
// kubeneuronctl does not know gets no text.
func agentStartRefusalText(cause string) string {
	switch cause {
	case "SMIMissing":
		return "agent does not start: no nvidia-smi in host tooling"
	case "DriverUnavailable":
		return "agent does not start: nvidia-smi could not read the GPUs"
	}
	return ""
}

// cmdNodeTopology prints one node's read-only device topology classification
// (GET /api/v1/nodes/{node}/topology). It is read-only: nothing here can
// approve, change or request anything.
func cmdNodeTopology() *cobra.Command {
	topologyCmd := &cobra.Command{
		Use:   "topology <node>",
		Short: "Explain a node's device topology (whole-device, mig, time-sliced, dra-managed, mixed, unknown, none) and whether device-scoped actions are eligible",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd)
			if err != nil {
				return err
			}
			var item map[string]any
			path := "/api/v1/nodes/" + url.PathEscape(args[0]) + "/topology"
			if err := holdsObject(c.do("GET", path, nil, &item), "GET", path, "topology", func() bool { return holdsString(item, "version") }); err != nil {
				return err
			}
			if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
				return printOperationJSON(cmd, item)
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
			reasons := "-"
			if list, ok := item["reasons"].([]any); ok && len(list) > 0 {
				parts := make([]string, 0, len(list))
				for _, reason := range list {
					parts = append(parts, fmt.Sprint(reason))
				}
				reasons = strings.Join(parts, ",")
			}
			dra := "-"
			if summary, ok := item["dra"].(map[string]any); ok {
				dra = fmt.Sprint(summary["state"])
				if reason, ok := summary["reason"].(string); ok && reason != "" {
					dra += " (" + reason + ")"
				}
			}
			for _, row := range [][2]string{
				{"NODE", fmt.Sprint(item["node"])},
				{"TOPOLOGY", fmt.Sprint(item["topology"])},
				{"DEVICE ACTIONS", fmt.Sprint(item["device_actions"])},
				{"ATTRIBUTION", fmt.Sprint(item["attribution"])},
				{"REASONS", reasons},
				{"DRA", dra},
				{"OBSERVED AT", humanTimeText(fmt.Sprint(item["observed_at"]))},
				{"INPUTS DIGEST", fmt.Sprint(item["inputs_digest"])},
				{"VERSION", fmt.Sprint(item["version"])},
			} {
				_, _ = fmt.Fprintf(w, "%s\t%s\n", row[0], row[1])
			}
			return w.Flush()
		},
	}
	topologyCmd.Flags().Bool("json", false, "print the full topology-classification/v1 document as JSON")
	return topologyCmd
}

func openingMode(inc *types.Incident) string {
	if inc.DryRun {
		return "dry run"
	}
	return "live"
}

func incidentStepMode(inc *types.Incident) string {
	// Keep even an unfamiliar wire value in a single table cell.
	label := inc.StepMode.Label()
	for _, r := range label {
		if !strconv.IsPrint(r) {
			return strconv.Quote(label)
		}
	}
	return label
}

func cmdIncidents() *cobra.Command {
	c := &cobra.Command{Use: "incidents", Short: "List incidents", RunE: func(cmd *cobra.Command, _ []string) error {
		cl, err := newClient(cmd)
		if err != nil {
			return err
		}
		if kept, _ := cmd.Flags().GetBool("kept-machines"); kept {
			return listKeptMachines(cmd, cl)
		}
		state, _ := cmd.Flags().GetString("state")
		node, _ := cmd.Flags().GetString("node")
		class, _ := cmd.Flags().GetString("class")
		query := url.Values{}
		if state != "" {
			query.Set("state", strings.ToUpper(state))
		}
		if node != "" {
			query.Set("node", node)
		}
		path := "/api/v1/incidents"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		var incidents []*types.Incident
		if err := holdsShape(cl.do("GET", path, nil, &incidents), "GET", path, "list of incidents"); err != nil {
			return err
		}
		incidents = slices.DeleteFunc(incidents, func(inc *types.Incident) bool { return inc == nil })
		// The API has no class filter: the list is read whole and filtered here.
		if class != "" {
			kept := incidents[:0]
			for _, inc := range incidents {
				if string(inc.Class) == class {
					kept = append(kept, inc)
				}
			}
			incidents = kept
		}
		if len(incidents) == 0 {
			// Say what was asked for, so that a mistyped node or class does
			// not read as a fleet with nothing wrong.
			none := "No incidents"
			if class != "" {
				none += " of class " + class
			}
			if node != "" {
				none += " for node " + node
			}
			if state != "" {
				none += " in state " + strings.ToUpper(state)
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), none+".")
			return nil
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "ID\tSTATE\tCLASS\tNODE\tGPU\tPLAYBOOK\tSIGNALS\tAGE\tStep mode so far")
		for _, inc := range incidents {
			mode := incidentStepMode(inc)
			if inc.StepMode == "" || inc.StepMode == types.StepNotRecorded {
				mode += " · Mode at open · " + openingMode(inc)
			}
			if inc.RecoveryNotChecked {
				mode += " · Recovery not checked"
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
				inc.ID, inc.State, inc.Class, inc.Target.Node, inc.Target.GPUUUID,
				playbookName(inc), inc.SignalSeen, time.Since(inc.OpenedAt).Round(time.Second), mode)
		}
		return w.Flush()
	}}
	c.Flags().StringP("state", "s", "", "filter by state (comma-separated)")
	c.Flags().String("node", "", "list only the incidents of this node, by its exact name")
	c.Flags().String("class", "", "list only the incidents of this class, such as ecc-dbe-history; the controller sends the whole list and this command filters it")
	c.Flags().Bool("kept-machines", false, "list the machines KubeNeuron added and left running for an operator; each is billed for as long as it runs, and stays in this list until you settle its incident")
	c.MarkFlagsMutuallyExclusive("state", "kept-machines")
	c.MarkFlagsMutuallyExclusive("node", "kept-machines")
	c.MarkFlagsMutuallyExclusive("class", "kept-machines")

	show := &cobra.Command{Use: "show <id>", Short: "Incident detail with audit trail", Args: incidentIDArg, RunE: func(cmd *cobra.Command, args []string) error {
		cl, err := newClient(cmd)
		if err != nil {
			return err
		}
		var detail struct {
			RecoveryAvailability      *types.RecoveryAvailability  `json:"recovery_availability"`
			Incident                  *types.Incident              `json:"incident"`
			Audit                     []*types.AuditEntry          `json:"audit"`
			Evidence                  *types.IncidentEvidence      `json:"evidence"`
			NodeConditions            *types.NodeConditionSnapshot `json:"node_conditions"`
			NodeConditionsUnavailable string                       `json:"node_conditions_unavailable"`
			ApprovalStep              string                       `json:"approval_step"`
			ApprovalDeadline          time.Time                    `json:"approval_deadline"`
			ImpactPreviewDigest       string                       `json:"impact_preview_digest"`
			ImpactPreviewUnavailable  string                       `json:"impact_preview_unavailable"`
			Decision                  string                       `json:"decision"`
			DecisionChannel           string                       `json:"decision_channel"`
			AffectedJobs              []types.AffectedJob          `json:"affected_jobs"`
			ObserveOnly               string                       `json:"observe_only"`
		}
		path := "/api/v1/incidents/" + url.PathEscape(args[0])
		details, _ := cmd.Flags().GetBool("details")
		if details {
			path += "/diagnostics"
		}
		if err := holdsObject(cl.do("GET", path, nil, &detail), "GET", path, "incident", func() bool { return detail.Incident != nil }); err != nil {
			return incidentNotFound(cmd, args[0], err)
		}
		detail.Audit = slices.DeleteFunc(detail.Audit, func(e *types.AuditEntry) bool { return e == nil })
		out := cmd.OutOrStdout()
		inc := detail.Incident
		gpu := inc.Target.GPUUUID
		if gpu == "" && (inc.Vendor != "" || inc.Target.PCIAddr != "") {
			gpu = "-"
		}
		state := string(inc.State)
		if inc.RecoveryNotChecked {
			state += " · Recovery not checked"
		}
		_, _ = fmt.Fprintf(out, "id:        %s\nstate:     %s\nclass:     %s\nnode:      %s\n", inc.ID, state, inc.Class, inc.Target.Node)
		// A node-scoped incident names no device.
		if gpu != "" {
			_, _ = fmt.Fprintf(out, "gpu:       %s\n", gpu)
		}
		if inc.Target.GPUUUID == "" {
			if inc.Vendor != "" {
				_, _ = fmt.Fprintf(out, "vendor:    %s\n", inc.Vendor)
			}
			if inc.Target.PCIAddr != "" {
				_, _ = fmt.Fprintf(out, "pci:       %s\n", inc.Target.PCIAddr)
			}
		}
		playbook := playbookName(inc)
		if inc.Playbook != "" {
			playbook += fmt.Sprintf(" (step %d, attempt %d)", inc.StepIndex, inc.Attempt)
		}
		_, _ = fmt.Fprintf(out, "playbook:  %s\nStep mode so far · %s\n", playbook, incidentStepMode(inc))
		if inc.StepMode != types.StepUnreadable {
			_, _ = fmt.Fprintln(out, "Mode at open · "+openingMode(inc))
		}
		_, _ = fmt.Fprintf(out, "signals:   %d\nopened:    %s\n", inc.SignalSeen, humanTime(inc.OpenedAt))
		if alert := openedByAlert(detail.Audit); alert != "" {
			_, _ = fmt.Fprintf(out, "opened by: alert %s\n", alert)
		}
		// The round is what approve, reject and incidents impact bind to; without
		// a notification channel this is the only place an operator can read it.
		// incidents impact is named only when the round has a preview to read.
		// The controller records a preview, or why it could not compute one,
		// for every round when previews are on, so a round with neither means
		// they are off.
		if inc.State == types.StateAwaitingApproval && inc.ApprovalEpoch > 0 && detail.Decision == string(types.ApprovalWithdrawn) &&
			detail.DecisionChannel == types.ApprovalChannelResetUnavailable {
			_, _ = fmt.Fprintf(out, "approval:  round %d withdrawn: the step cannot succeed, because a GPU reset is not possible on this node; the incident goes to a person and no decision is needed\n", inc.ApprovalEpoch)
		} else if inc.State == types.StateAwaitingApproval && inc.ApprovalEpoch > 0 && detail.Decision == string(types.ApprovalWithdrawn) &&
			detail.DecisionChannel == types.ApprovalChannelProviderUnavailable {
			_, _ = fmt.Fprintf(out, "approval:  round %d withdrawn: the step cannot run while the incident waits for its cloud provider (the reason is below); no decision is needed, and a new request follows when the step can run if it still needs approval\n", inc.ApprovalEpoch)
		} else if inc.State == types.StateAwaitingApproval && inc.ApprovalEpoch > 0 && detail.Decision == string(types.ApprovalWithdrawn) {
			_, _ = fmt.Fprintf(out, "approval:  round %d withdrawn: the fault was confirmed on the node, so the Automatic policy decides the step again; no decision is needed\n", inc.ApprovalEpoch)
		} else if inc.State == types.StateAwaitingApproval && inc.ApprovalEpoch > 0 &&
			(detail.Decision == string(types.ApprovalApproved) || detail.Decision == string(types.ApprovalRejected)) {
			// A decided round asks no one: the incident waits for the
			// controller to act on the decision, which a hold on the step can
			// delay past the request's deadline.
			_, _ = fmt.Fprintf(out, "approval:  %s\n", decidedRound(inc, detail.Decision, detail.DecisionChannel, detail.Audit,
				printedCommand(cmd, "kubeneuronctl resolve "+shellWord(inc.ID))))
		} else if inc.State == types.StateAwaitingApproval && inc.ApprovalEpoch > 0 {
			hint := "approve, reject and incidents impact"
			switch {
			case detail.ImpactPreviewDigest != "":
			case detail.ImpactPreviewUnavailable != "":
				hint = "approve and reject; no impact preview for this round: " + detail.ImpactPreviewUnavailable
			default:
				hint = "approve and reject; " + types.ImpactPreviewOff
			}
			_, _ = fmt.Fprintf(out, "approval:  round %d (use --round %d with %s)\n", inc.ApprovalEpoch, inc.ApprovalEpoch, hint)
			if detail.ApprovalStep != "" {
				ac := notify.ApprovalContext{Deadline: detail.ApprovalDeadline}
				if _, err := fmt.Fprintln(out, ac.Guidance(detail.ApprovalStep)); err != nil {
					return err
				}
			}
			digest := detail.ImpactPreviewDigest
			if detail.ImpactPreviewUnavailable != "" {
				digest = ""
			}
			approve, reject := notify.ApprovalCommands(inc.ID, inc.ApprovalEpoch, digest)
			if _, err := fmt.Fprintln(out, printedCommand(cmd, approve)); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(out, printedCommand(cmd, reject)); err != nil {
				return err
			}
		}
		if held := currentHold(inc, detail.Decision, detail.Audit); held != nil {
			_, _ = fmt.Fprintf(out, "waits:     %s (recorded %s)\n", held.Result, humanTime(held.Time))
		}
		// The current reason recovery is held comes first, before the evidence.
		withheld := slices.ContainsFunc(detail.Audit, func(e *types.AuditEntry) bool { return e.DetailsWithheld })
		recovery := detail.RecoveryAvailability
		if recovery == nil {
			recovery = types.RecoveryAvailabilityFromAudit(detail.Audit)
		}
		if recovery != nil {
			_, _ = fmt.Fprintf(out, "recovery:  %s [%s] (assessed %s)\nreason:    %s\n", recovery.Status, recovery.Source, humanTime(recovery.ObservedAt), recovery.Reason)
		} else if withheld {
			_, _ = fmt.Fprintln(out, "recovery:  unknown")
		}
		if snap := detail.NodeConditions; snap != nil {
			for _, condition := range snap.Conditions {
				if condition.Type == "Ready" && condition.Status == "False" {
					_, _ = fmt.Fprintln(out, "Node NotReady")
				}
			}
			_, _ = fmt.Fprintf(out, "Node conditions observed %s\n", humanTime(snap.ObservedAt))
			for _, condition := range snap.Conditions {
				_, _ = fmt.Fprintf(out, "  %s: %s\n", condition.Type, condition.Status)
			}
		} else if detail.NodeConditionsUnavailable == "NodeNotFound" {
			// The controller cannot tell a deleted node from one that never
			// existed, such as the quickstart's.
			_, _ = fmt.Fprintln(out, "Node conditions: node not found in the cluster")
		} else if detail.NodeConditionsUnavailable != "" {
			_, _ = fmt.Fprintf(out, "Node conditions unavailable (%s)\n", detail.NodeConditionsUnavailable)
		}
		printEvidence(out, detail.Evidence)
		printTrainingRecovery(out, detail.AffectedJobs)
		if detail.ObserveOnly != "" {
			_, _ = fmt.Fprintf(out, "observe:   %s\n", detail.ObserveOnly)
		}
		for _, line := range authorisations(detail.Audit) {
			_, _ = fmt.Fprintln(out, line)
		}
		settlement := inc.PendingCloudSettlement()
		for _, line := range successorLines(inc.Successor, time.Now(), settlement) {
			_, _ = fmt.Fprintln(out, line)
		}
		if notice := types.RemoveFirstNotice(inc); notice != "" {
			_, _ = fmt.Fprintf(out, "notice:    %s\n", notice)
		}
		if line := replacementLine(detail.Audit); line != "" {
			_, _ = fmt.Fprintln(out, line)
		}
		_, _ = fmt.Fprintln(out, "\naudit trail:")
		w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "TIME\tFROM\tTO\tACTOR\tACTION\tRESULT")
		for _, e := range detail.Audit {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
				humanTime(e.Time), e.FromState, e.ToState, e.Actor, e.Action, e.Result)
			if cause := e.Params[types.AuditCauseParam]; cause != "" {
				_, _ = fmt.Fprintf(w, "  cause: %s\n", cause)
			}
			if text := e.Params[types.AuditDetailParam]; text != "" {
				_, _ = fmt.Fprintf(w, "  detail: %s\n", text)
			}
		}
		if err := w.Flush(); err != nil {
			return err
		}
		if withheld {
			_, _ = fmt.Fprintf(out, "\nSome audit details are left out here. To read them, run: %s\nIt needs the operator API token, or a Kubernetes identity allowed get on the subresource kubeneurons/diagnostics.\n",
				printedCommand(cmd, "kubeneuronctl incidents show "+args[0]+" --details"))
		}
		// What to do comes last, so the command is the final line.
		if settlement != nil {
			_, err = fmt.Fprintf(out, "\n%s\n%s\n%s\n", settlement.Blocked, settlement.Check, printedCommand(cmd, settlement.Command))
		}
		return err
	}}
	show.Flags().Bool("details", false, "also print the details kept with the records: the output of a step that succeeded, KubeNeuron's explanation of a failure and, in records written by an earlier version, error text from a cloud provider, Kubernetes or an agent; step output and that error text can name cloud accounts, roles, node addresses or GPU serials; needs the operator API token or get on the subresource kubeneurons/diagnostics")
	c.AddCommand(show)
	c.AddCommand(cmdIncidentImpact())
	return c
}

// cmdIncidentImpact reads one approval round's impact preview: what the
// pending step and the disruptions downstream of it would touch, and the
// digest an approve may bind to.
func cmdIncidentImpact() *cobra.Command {
	c := &cobra.Command{Use: "impact <incident-id>", Short: "Impact preview of the pending approval round", Args: incidentIDArg, RunE: func(cmd *cobra.Command, args []string) error {
		cl, err := newClient(cmd)
		if err != nil {
			return err
		}
		round, _ := cmd.Flags().GetInt("round")
		if round < 0 {
			return fmt.Errorf("--round must be the round number shown by \"incidents show\", not %d", round)
		}
		var preview map[string]any
		path := impactPreviewPath(args[0], round)
		// A stored preview is sent as its document, which names the incident;
		// one without a document is sent as its record, which has incident_id.
		holds := func() bool { return holdsString(preview, "incident") || holdsString(preview, "incident_id") }
		if err := holdsObject(cl.do("GET", path, nil, &preview), "GET", path, "impact preview", holds); err != nil {
			if handlerNotFound(err) {
				return noImpactPreview(cmd, cl, args[0], round, err)
			}
			return err
		}
		if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
			return printOperationJSON(cmd, preview)
		}
		printImpactPreview(cmd.OutOrStdout(), preview)
		return nil
	}}
	c.Flags().Int("round", 0, "approval round (default: the incident's current round)")
	c.Flags().Bool("json", false, "print the full impact-preview/v1 document")
	return c
}

// noImpactPreview says why a preview read found nothing and what to run
// next. The controller answers 404 both for an incident it does not know and
// for a round without a preview, so the incident is read to tell them apart.
func noImpactPreview(cmd *cobra.Command, cl *client, id string, round int, notFound error) error {
	var detail struct {
		Incident *types.Incident `json:"incident"`
	}
	if err := cl.do("GET", "/api/v1/incidents/"+url.PathEscape(id), nil, &detail); err != nil {
		if handlerNotFound(err) {
			return guidanceError(fmt.Sprintf("No incident %s. To list incidents, run: %s", id, printedCommand(cmd, "kubeneuronctl incidents")))
		}
		return err
	}
	inc := detail.Incident
	if inc == nil {
		return notFound
	}
	show := printedCommand(cmd, "kubeneuronctl incidents show "+inc.ID)
	if inc.ApprovalEpoch == 0 {
		return guidanceError(fmt.Sprintf("Incident %s has not waited for approval, so it has no impact preview. A preview is computed when a step waits for approval. To see the incident, run: %s", inc.ID, show))
	}
	if round <= 0 {
		round = inc.ApprovalEpoch
	}
	return guidanceError(fmt.Sprintf("No impact preview is recorded for round %d of incident %s: either the preview is turned off or the incident has no such round. To see its rounds, run: %s", round, inc.ID, show))
}

// guidanceError tells the reader what to try next. It is printed as it
// stands, without the HTTP status that led to it.
type guidanceError string

func (e guidanceError) Error() string { return string(e) }

// incidentIDArg accepts exactly one incident ID and refuses an empty one
// before any request: the controller has no route for an empty ID, and the
// 404 of a missing route reads as an older controller.
func incidentIDArg(cmd *cobra.Command, args []string) error {
	if err := cobra.ExactArgs(1)(cmd, args); err != nil {
		return err
	}
	if strings.TrimSpace(args[0]) == "" {
		return guidanceError("incident ID is empty. List incidents and pass one of their IDs: " + printedCommand(cmd, "kubeneuronctl incidents"))
	}
	return nil
}

// incidentNotFound explains the controller's "incident not found" for id and
// returns any other error unchanged.
func incidentNotFound(cmd *cobra.Command, id string, err error) error {
	if handlerNotFound(err) && strings.HasSuffix(err.Error(), ": incident not found") {
		return guidanceError(fmt.Sprintf("No incident %s. To list incidents, run: %s", id, printedCommand(cmd, "kubeneuronctl incidents")))
	}
	return err
}

// handlerNotFound reports a 404 from a handler that looked for something and
// did not find it. A route the controller does not have also answers 404, and
// that is already explained as an older controller.
func handlerNotFound(err error) bool {
	var response *responseError
	if !errors.As(err, &response) || response.code != http.StatusNotFound {
		return false
	}
	_, older := response.error.(*connectError)
	return !older
}

func impactPreviewPath(id string, round int) string {
	path := "/api/v1/incidents/" + url.PathEscape(id) + "/impact-preview"
	if round > 0 {
		path += "?round=" + strconv.Itoa(round)
	}
	return path
}

// printImpactPreview renders the summary table: identity, node and topology,
// the counts, groups, warnings, and the digest to approve with.
func printImpactPreview(out io.Writer, p map[string]any) {
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	get := func(path ...string) any {
		var cur any = p
		for _, key := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil
			}
			cur = m[key]
		}
		return cur
	}
	str := func(v any) string {
		switch t := v.(type) {
		case nil:
			return "—"
		case float64:
			return strconv.FormatFloat(t, 'f', -1, 64)
		case bool:
			return strconv.FormatBool(t)
		case []any:
			parts := make([]string, 0, len(t))
			for _, item := range t {
				parts = append(parts, fmt.Sprint(item))
			}
			if len(parts) == 0 {
				return "—"
			}
			return strings.Join(parts, ", ")
		default:
			return fmt.Sprint(t)
		}
	}
	rows := [][2]string{
		{"INCIDENT", str(get("incident"))},
		{"ROUND", str(get("round"))},
		{"COMPUTED AT", humanTimeText(str(get("computed_at")))},
		{"DIGEST", str(get("digest"))},
		{"NODE", str(get("node", "name"))},
		{"TOPOLOGY", str(get("node", "topology", "topology")) + " / device actions " + str(get("node", "topology", "device_actions"))},
		{"PENDING STEP", str(get("pending_step"))},
		{"DOWNSTREAM", str(get("downstream_disruptions"))},
		{"WORKLOADS", str(get("workloads", "total")) + " total, " + str(get("workloads", "gpu_holders")) + " GPU holders, " + str(get("workloads", "namespaces")) + " namespaces"},
		{"CHECKPOINT", str(get("workloads", "eligible_for_checkpoint")) + " eligible; not eligible: " + impactIneligible(get("workloads", "ineligible"))},
		{"GROUPS", impactGroups(get("workloads", "groups"))},
		{"ATTRIBUTION", str(get("devices", "attribution"))},
		{"WARNINGS", str(get("warnings"))},
	}
	if unavailable := get("unavailable"); unavailable != nil {
		rows = append(rows, [2]string{"UNAVAILABLE", str(get("unavailable", "reason"))})
	}
	for _, row := range rows {
		_, _ = fmt.Fprintf(w, "%s\t%s\n", row[0], row[1])
	}
	_ = w.Flush()
	if get("unavailable") == nil {
		items, _ := get("workloads", "items").([]any)
		truncated, _ := get("limits", "items_truncated").(bool)
		total, _ := get("workloads", "total").(float64)
		printImpactItems(out, items, total, truncated, str(get("limits", "max_items")))
	}
}

// impactItemsShown is how many workloads the text output lists, as many as
// the panel shows before "show all".
const impactItemsShown = 12

// impactIneligible renders the reasons workloads cannot checkpoint, in the
// panel's order (by reason).
func impactIneligible(v any) string {
	m, _ := v.(map[string]any)
	if len(m) == 0 {
		return "—"
	}
	reasons := make([]string, 0, len(m))
	for reason := range m {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	parts := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		parts = append(parts, reason+" "+numberOr(m[reason]))
	}
	return strings.Join(parts, ", ")
}

// impactGroups renders the checkpoint groups as the panel does. The on-node
// count is a lower bound and is never presented as the total.
func impactGroups(v any) string {
	groups, _ := v.([]any)
	parts := make([]string, 0, len(groups))
	for _, raw := range groups {
		g, _ := raw.(map[string]any)
		total := "total unknown"
		if known, _ := g["members_total_known"].(bool); known {
			total = "total " + numberOr(g["members_total"])
		}
		var flags []string
		if cross, _ := g["cross_node_requested"].(bool); cross {
			flags = append(flags, "cross-node requested")
		}
		if large, _ := g["too_large"].(bool); large {
			flags = append(flags, "too large")
		}
		detail := fmt.Sprintf("%s on node, %s", numberOr(g["members_on_node"]), total)
		if len(flags) > 0 {
			detail += ", " + strings.Join(flags, ", ")
		}
		parts = append(parts, fmt.Sprintf("%s/%s (%s)", dashOr(g["namespace"]), dashOr(g["name"]), detail))
	}
	if len(parts) == 0 {
		return "—"
	}
	return strings.Join(parts, ", ")
}

// printImpactItems lists the workloads on the node, the same items the panel
// shows from the same preview.
func printImpactItems(out io.Writer, items []any, total float64, truncated bool, maxItems string) {
	_, _ = fmt.Fprintln(out)
	if len(items) == 0 {
		// "none" only when the counts agree; a listing the controller left
		// empty is not evidence that nothing runs on the node.
		if total > 0 {
			_, _ = fmt.Fprintln(out, "WORKLOADS ON THE NODE  not listed")
		} else {
			_, _ = fmt.Fprintln(out, "WORKLOADS ON THE NODE  none")
		}
		return
	}
	_, _ = fmt.Fprintln(out, "WORKLOADS ON THE NODE")
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	for i, raw := range items {
		if i == impactItemsShown {
			break
		}
		it, _ := raw.(map[string]any)
		cp, _ := it["checkpoint"].(map[string]any)
		gpu := ""
		if uses, _ := it["uses_gpu"].(bool); uses {
			gpu = "GPU"
		}
		verdict := stringOr(cp["ineligibility"])
		if eligible, _ := cp["eligible"].(bool); eligible {
			verdict = strings.TrimSpace("eligible for a checkpoint request " + stringOr(cp["effective_wait"]))
		}
		if group := stringOr(cp["group"]); group != "" {
			verdict += " (group " + group + ")"
		}
		_, _ = fmt.Fprintf(w, "  %s/%s\t%s\t%s\t%s\n", dashOr(it["namespace"]), dashOr(it["name"]), stringOr(it["kind"]), gpu, verdict)
	}
	_ = w.Flush()
	if rest := len(items) - impactItemsShown; rest > 0 {
		if truncated {
			_, _ = fmt.Fprintf(out, "  … and %d more; --json lists them\n", rest)
		} else {
			_, _ = fmt.Fprintf(out, "  … and %d more; --json lists them all\n", rest)
		}
	}
	if truncated {
		_, _ = fmt.Fprintf(out, "  The controller listed the first %s workloads only.\n", maxItems)
	}
}

func stringOr(v any) string {
	s, _ := v.(string)
	return s
}

// dashOr and numberOr render a field the document left out as "—".
func dashOr(v any) string {
	if s := stringOr(v); s != "" {
		return s
	}
	return "—"
}

func numberOr(v any) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return "—"
}

func closedIncidentResult(cmd *cobra.Command, id string, err error, plainResolve bool) error {
	var terminal *types.TerminalIncidentError
	if !errors.As(err, &terminal) {
		return err
	}
	message := fmt.Sprintf("Incident %s is already %s. Nothing was changed.", id, terminal.State)
	if plainResolve && terminal.State == types.StateResolved {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), message)
		return err
	}
	return errors.New(message)
}

func decisionCommand(use, short, route string, withRound bool) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short, Args: incidentIDArg, RunE: func(cmd *cobra.Command, args []string) error {
		cl, err := newClient(cmd)
		if err != nil {
			return err
		}
		reason, _ := cmd.Flags().GetString("reason")
		body := map[string]any{"actor": actorOrLocalUser(cmd)}
		if reason != "" {
			body["reason"] = reason
		}
		if withRound {
			// Pin the decision to the approval round the notification showed:
			// the controller refuses it if a re-park has since replaced the
			// request, instead of binding the click to content the human
			// never saw. Omitted (0) keeps bind-to-current.
			round, _ := cmd.Flags().GetInt("round")
			if round < 0 {
				return fmt.Errorf("--round must be the round number shown by \"incidents show\", not %d", round)
			}
			if round > 0 {
				body["park_epoch"] = round
			}
			// The impact digest pins the decision to the preview the human
			// read. It is never taken from the server at
			// approve time: an approve that fetched "the current preview"
			// and bound to it would approve whatever is current — a preview
			// another operator recomputed after this one was read — which is
			// the substitution the digest exists to refuse. With --round and
			// no --impact-digest, an approve reads the round's current
			// preview, prints it and STOPS, naming the exact command to
			// re-run; the notification's hint already carries the digest.
			digest, _ := cmd.Flags().GetString("impact-digest")
			if digest == "" && round > 0 && route == "/approve" {
				if err := approveWithoutDigest(cmd, cl, args[0], round); err != nil {
					return err
				}
			}
			if digest != "" {
				body["impact_digest"] = digest
			}
		}
		// Read before the approval is sent: once it is recorded, it ends the
		// hold shown until then. A failed read does not stop the approval.
		var held *types.AuditEntry
		if route == "/approve" {
			held = undecidedHold(cl, args[0])
		}
		if err := cl.do("POST", "/api/v1/incidents/"+url.PathEscape(args[0])+route, body, nil); err != nil {
			return closedIncidentResult(cmd, args[0], err, false)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", strings.TrimPrefix(route, "/"), args[0])
		switch route {
		case "/approve":
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Approval recorded. The controller will check the step again before it runs it."); err != nil {
				return err
			}
			if held != nil {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "waits:     %s (recorded %s, read before the approval was sent)\n", held.Result, humanTime(held.Time)); err != nil {
					return err
				}
			}
		case "/reject":
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Rejection recorded. The controller will stop this repair and hand the incident to the operator."); err != nil {
				return err
			}
		}
		return nil
	}}
	c.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	c.Flags().String("reason", "", "reason recorded in the audit trail")
	if withRound {
		c.Flags().Int("round", 0, "approval round from the notification; refused if the request changed since")
		if route == "/reject" {
			c.Flags().String("impact-digest", "", "digest of the impact preview that was read (from the notification or 'incidents impact'); recorded with the rejection when it is the round's current preview, and a stale one does not stop the rejection")
		} else {
			c.Flags().String("impact-digest", "", "digest of the impact preview that was read (from the notification or 'incidents impact'); with --round, an approve without it reads the round's preview, prints it and stops, and stops too when the preview cannot be read")
		}
	}
	return c
}

// approveWithoutDigest decides whether an approve with --round and no
// --impact-digest may be sent. A computed preview is printed and the approve
// stops, naming the bound command. It goes out unbound only when the
// controller has no preview route or the round has no computed preview, and
// then says so in one line. A preview that cannot be read stops it as well:
// nothing is sent, because an approve that cannot show the preview must not
// skip it silently.
func approveWithoutDigest(cmd *cobra.Command, cl *client, id string, round int) error {
	var preview map[string]any
	if err := cl.do("GET", impactPreviewPath(id, round), nil, &preview); err != nil {
		var response *responseError
		if !errors.As(err, &response) || response.code != http.StatusNotFound {
			return fmt.Errorf("could not read the impact preview of round %d of %s, so the approval was not sent: %w\nTry again, or read the preview with %s and approve with its --impact-digest",
				round, id, err, printedCommand(cmd, fmt.Sprintf("kubeneuronctl incidents impact %s --round %d", id, round)))
		}
		why := "this controller has no impact preview route"
		if handlerNotFound(err) {
			why = fmt.Sprintf("round %d has no impact preview", round)
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Approving without an impact digest: %s.\n", why)
		return err
	}
	if unavailable, ok := preview["unavailable"].(map[string]any); ok {
		why := fmt.Sprintf("round %d has no computed impact preview", round)
		if reason := stringOr(unavailable["reason"]); reason != "" {
			why += " (" + reason + ")"
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Approving without an impact digest: %s.\n", why)
		return err
	}
	d, _ := preview["digest"].(string)
	if d == "" || preview["unavailable"] != nil {
		return fmt.Errorf("could not read the impact preview of round %d of %s, so the approval was not sent: the controller's answer has neither a digest nor a reason why there is none\nTry again, or read the preview with %s",
			round, id, printedCommand(cmd, fmt.Sprintf("kubeneuronctl incidents impact %s --round %d", id, round)))
	}
	printImpactPreview(cmd.OutOrStdout(), preview)
	return fmt.Errorf("round %d of %s has impact preview %s; read it above and approve exactly that with:\n  %s",
		round, id, d, printedCommand(cmd, fmt.Sprintf("kubeneuronctl approve %s --round %d --impact-digest %s", id, round, d)))
}

// printedCommand is a kubeneuronctl command as this invocation prints it for
// a person to copy: with the --server it was given, when that is not the
// default, so the copy reaches the same controller. URL credentials are left
// out.
func printedCommand(cmd *cobra.Command, command string) string {
	server := cmd.Flags().Lookup("server")
	rest, ok := strings.CutPrefix(command, "kubeneuronctl ")
	if !ok || server == nil || server.Value.String() == server.DefValue {
		return command
	}
	return "kubeneuronctl --server " + shellWord(redactURL(server.Value.String())) + " " + rest
}

// shellWord quotes s for a POSIX shell unless every character is one a shell
// takes literally.
func shellWord(s string) string {
	const literal = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%+=:,./_-"
	if s != "" && !strings.ContainsFunc(s, func(r rune) bool { return !strings.ContainsRune(literal, r) }) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func cmdApprove() *cobra.Command {
	return decisionCommand("approve <incident-id>", "Approve a pending risky action", "/approve", true)
}

func cmdReject() *cobra.Command {
	return decisionCommand("reject <incident-id>", "Reject a pending risky action", "/reject", true)
}

func cmdAcknowledge() *cobra.Command {
	command := &cobra.Command{
		Use:   "acknowledge <incident-id>",
		Short: "Record ownership of an active incident without changing its state",
		Args:  incidentIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			reason, _ := cmd.Flags().GetString("reason")
			version, _ := cmd.Flags().GetInt("resource-version")
			body := map[string]any{"actor": actorOrLocalUser(cmd), "reason": reason, "resource_version": version}
			var incident types.Incident
			path := "/api/v1/incidents/" + url.PathEscape(args[0]) + "/acknowledge"
			err = client.doHeaders("POST", path, body, &incident, map[string]string{"Idempotency-Key": operationKey()})
			if err := holdsObject(err, "POST", path, "incident", func() bool { return incident.ID != "" }); err != nil {
				return incidentNotFound(cmd, args[0], err)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "acknowledged: %s (resource version %d)\n", incident.ID, incident.Version)
			return err
		},
	}
	command.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	command.Flags().String("reason", "", "acknowledgement rationale recorded in audit")
	command.Flags().Int("resource-version", 0, "optimistic version, as acknowledge and resolve print it and GET /api/v1/incidents/{id} returns it (0 reads current)")
	return command
}

func cmdResolve() *cobra.Command {
	command := &cobra.Command{
		Use:   "resolve <incident-id>",
		Short: "Manually resolve an incident",
		Args:  incidentIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newClient(cmd)
			if err != nil {
				return err
			}
			reason, _ := cmd.Flags().GetString("reason")
			version, _ := cmd.Flags().GetInt("resource-version")
			body := map[string]any{"actor": actorOrLocalUser(cmd), "reason": reason, "resource_version": version}
			settled, _ := cmd.Flags().GetBool("cloud-operation-settled")
			if settled {
				if strings.TrimSpace(reason) == "" {
					return fmt.Errorf("--cloud-operation-settled requires --reason")
				}
				body["cloud_operation_settled"] = true
			}
			var incident struct {
				types.Incident
				EarlierSuccessorSettled bool `json:"earlier_successor_settled"`
			}
			path := "/api/v1/incidents/" + url.PathEscape(args[0]) + "/resolve"
			err = client.doHeaders("POST", path, body, &incident, map[string]string{"Idempotency-Key": operationKey()})
			if err := holdsObject(err, "POST", path, "incident", func() bool { return incident.ID != "" }); err != nil {
				plain := !settled && reason == "" && version == 0 && !cmd.Flags().Changed("actor")
				return closedIncidentResult(cmd, args[0], incidentNotFound(cmd, args[0], err), plain)
			}
			if incident.EarlierSuccessorSettled {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Recorded: the replacement node left by an earlier attempt of incident %s is settled. The incident stays open; its current attempt continues.\n", incident.ID)
				return err
			}
			if settled && incident.State.Terminal() && incident.State != types.StateResolved {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Recorded: the cloud operation of incident %s is settled. The incident stays %s.\n", incident.ID, incident.State)
				return err
			}
			if hint := incident.CloudSettlementHint(); hint != "" {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Incident %s is closed.\n%s\n", incident.ID, hint)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "resolved: %s (resource version %d)\n", incident.ID, incident.Version)
			return err
		},
	}
	command.Flags().Bool("cloud-operation-settled", false, "Record that you verified the cloud operation completed or was canceled, and release the node for repair. KubeNeuron does not verify this. Include what you checked in --reason.")
	command.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	command.Flags().String("reason", "", "resolution rationale recorded in audit")
	command.Flags().Int("resource-version", 0, "optimistic version, as acknowledge and resolve print it and GET /api/v1/incidents/{id} returns it (0 reads current)")
	return command
}

func cmdRemediate() *cobra.Command {
	c := &cobra.Command{Use: "remediate <node>", Short: "Manually open an incident for a node", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cl, err := newClient(cmd)
		if err != nil {
			return err
		}
		class, _ := cmd.Flags().GetString("class")
		if class == "" {
			return fmt.Errorf("--class is required (the policy for that class selects the playbook)")
		}
		gpuUUID, _ := cmd.Flags().GetString("gpu-uuid")
		gpuUUID = strings.TrimSpace(gpuUUID)
		gpu, _ := cmd.Flags().GetInt("gpu")
		gpuGiven := cmd.Flags().Changed("gpu")
		if gpuGiven && gpuUUID == "" {
			return fmt.Errorf("--gpu needs --gpu-uuid: pass the UUID of the GPU, with or without its index, or neither for the whole node")
		}
		if gpuGiven && gpu < 0 {
			return fmt.Errorf("--gpu must be the index of the GPU that --gpu-uuid names, not %d", gpu)
		}
		// Without --gpu the index is read from the node, as its agent
		// reported it: a controller of an earlier version takes index 0 for
		// a UUID sent alone.
		if gpuUUID != "" && !gpuGiven {
			var node types.Node
			if err := cl.do("GET", "/api/v1/nodes/"+url.PathEscape(args[0]), nil, &node); err != nil {
				return err
			}
			gpu = -1
			for _, info := range node.GPUs {
				if strings.TrimSpace(info.UUID) == gpuUUID {
					gpu = info.Index
					break
				}
			}
			if gpu < 0 {
				return fmt.Errorf("GPU %q is not among the GPUs that the agent of node %q reported: take a UUID from \"kubeneuronctl nodes gpus %s\"", gpuUUID, args[0], args[0])
			}
		}
		body := map[string]any{
			"node": args[0], "class": class, "actor": actorOrLocalUser(cmd),
		}
		if gpuUUID != "" {
			body["gpu_uuid"] = gpuUUID
			body["gpu_index"] = gpu
		}
		if err := cl.do("POST", "/api/v1/incidents", body, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "manual signal accepted for %s (class %s)\n", args[0], class)
		return nil
	}}
	c.Flags().String("class", "", "problem class, e.g. ecc-dbe (required)")
	c.Flags().String("gpu-uuid", "", "GPU UUID (for gpu-scoped playbooks)")
	c.Flags().Int("gpu", -1, "GPU index (optional; must be the index of the GPU that --gpu-uuid names)")
	c.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	return c
}

func cmdPause() *cobra.Command {
	c := &cobra.Command{Use: "pause", Short: "Pause all automated remediation (big red button)", RunE: func(cmd *cobra.Command, _ []string) error {
		cl, err := newClient(cmd)
		if err != nil {
			return err
		}
		if err := cl.do("POST", "/api/v1/pause", map[string]string{"actor": actorOrLocalUser(cmd)}, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "automation paused")
		return nil
	}}
	c.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	return c
}

func cmdResume() *cobra.Command {
	c := &cobra.Command{Use: "resume", Short: "Resume automated remediation", RunE: func(cmd *cobra.Command, _ []string) error {
		cl, err := newClient(cmd)
		if err != nil {
			return err
		}
		// The actor goes in a header, not the URL: a proxy that logs request
		// lines would keep the name.
		actor := actorOrLocalUser(cmd)
		err = cl.doHeaders("DELETE", "/api/v1/pause", nil, nil, map[string]string{httpapi.ActorHeader: url.PathEscape(actor)})
		if retryWithActorQuery(err) {
			err = cl.do("DELETE", "/api/v1/pause?actor="+url.QueryEscape(actor), nil, nil)
		}
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "automation resumed")
		return nil
	}}
	c.Flags().String("actor", "", "audited actor when the shared operator token is used (default: $USER); ignored with a Kubernetes bearer token")
	return c
}

// playbookName is the playbook of the incident, or "none" for an incident
// without one, such as an incident of a class that no policy binds, which has
// no step or attempt either. The panel says the same.
func playbookName(inc *types.Incident) string {
	if inc.Playbook == "" {
		return "none"
	}
	return inc.Playbook
}

func auditRow(e *types.AuditEntry) auditrows.Row {
	return auditrows.Row{From: string(e.FromState), To: string(e.ToState), Actor: e.Actor, Action: e.Action, Result: e.Result, Params: e.Params}
}

// openedByAlert names the metric alert that opened the incident, from the
// open entry of its trail; "" when something else opened it.
func openedByAlert(trail []*types.AuditEntry) string {
	for _, e := range trail {
		if auditRow(e).Control("open") {
			return e.Params["alertname"]
		}
	}
	return ""
}

// decidedRound is the approval line of a round a person approved or rejected
// while the incident still waits: who decided, how and when, as the
// decision's audit entry has them, that the controller has not acted on it
// yet, and resolve as the way out that needs no hold to end. An older
// controller sends no channel, so none is named.
func decidedRound(inc *types.Incident, decision, channel string, audit []*types.AuditEntry, resolve string) string {
	// The decision can be newer than the trail. parkRound writes the same
	// instant on the request and StateChangedAt, even on a repeated request.
	// Match that pair exactly, then use audit order, not the voter's clock.
	var entry *types.AuditEntry
	matched, current := false, false
	for _, e := range audit {
		if e == nil || e.ToState != types.StateAwaitingApproval {
			current = false
			continue
		}
		row := auditRow(e)
		if e.Actor == "system" && !row.ApprovalVote(decision) && (row.StepNamed() || e.DetailsWithheld) {
			round, named := e.Params["approval_round"]
			current = !inc.StateChangedAt.IsZero() && e.Time.Equal(inc.StateChangedAt) &&
				(!named || round == strconv.Itoa(inc.ApprovalEpoch))
			if current && matched {
				entry = nil // Two requests fit. Neither identifies the voter.
				break
			}
			matched = matched || current
		} else if current && row.ApprovalVote(decision) {
			entry = e
			current = false
		}
	}
	line := fmt.Sprintf("round %d %s", inc.ApprovalEpoch, decision)
	if entry != nil {
		line += " by " + entry.Actor
	}
	if channel != "" {
		line += " via " + channel
	}
	if entry != nil {
		line += " at " + humanTime(entry.Time)
	}
	if decision == string(types.ApprovalApproved) {
		line += "; the step has not started yet"
	} else {
		line += "; the controller has not acted on the rejection yet"
	}
	return line + ". Another approve or reject is refused. To end the repair instead of waiting, run " + resolve
}

// statusHold counts a failed detail read separately from a successful read
// showing that the incident has moved on or has no current hold.
func statusHold(c *client, inc *types.Incident) (*types.AuditEntry, error) {
	repeat := inc.State == types.StateExecuting && (inc.Successor.Open() || inc.RemoveFirst.Open())
	if inc.ID == "" || (!repeat && inc.State != types.StateOpen && inc.State != types.StateEvaluating &&
		inc.State != types.StateAwaitingApproval) {
		return nil, nil
	}
	d, err := incidentDetail(c, inc.ID)
	if err != nil {
		return nil, err
	}
	if got := d.Incident; got.ID != inc.ID || got.State != inc.State ||
		got.ApprovalEpoch != inc.ApprovalEpoch || got.Playbook != inc.Playbook ||
		got.StepIndex != inc.StepIndex || got.Attempt != inc.Attempt {
		return nil, nil
	}
	return currentHold(d.Incident, d.Decision, d.Audit), nil
}

// incidentDetail reads one incident with its decision and its audit trail.
func incidentDetail(c *client, id string) (*httpapi.IncidentDetail, error) {
	var d httpapi.IncidentDetail
	path := "/api/v1/incidents/" + url.PathEscape(id)
	if err := holdsObject(c.do("GET", path, nil, singleAnswer{&d}), "GET", path, "incident", func() bool {
		return d.Incident != nil && d.Incident.ID != ""
	}); err != nil {
		return nil, err
	}
	return &d, nil
}

// undecidedHold is the current hold of an approval round nobody has decided.
// It is nil when there is none, and also when the read fails: whoever approves
// is told what was read, and an approval does not depend on that read.
func undecidedHold(c *client, id string) *types.AuditEntry {
	d, err := incidentDetail(c, id)
	if err != nil || d.Incident.ID != id || d.Incident.State != types.StateAwaitingApproval || d.Decision != "" {
		return nil
	}
	return currentHold(d.Incident, d.Decision, d.Audit)
}

// currentHold returns the hold for the current step. A replacement that is
// executing can wait before repeating a change.
// An open approval round can show a wait for the step after approval.
func currentHold(inc *types.Incident, decision string, trail []*types.AuditEntry) *types.AuditEntry {
	switch inc.State {
	case types.StateExecuting:
		if h := types.CurrentHold(trail); h != nil && h.ToState == inc.State {
			return h
		}
		return nil
	case types.StateOpen, types.StateEvaluating:
		return types.CurrentHold(trail)
	case types.StateAwaitingApproval:
		if decision != string(types.ApprovalRejected) {
			held := types.CurrentHold(trail)
			// A legacy park can wait for its first numbered round.
			// A numbered request open for votes cannot be waiting for
			// its preview turn, even if the park text was withheld.
			if held != nil && held.Params[types.HeldForParam] == types.HeldForImpactPreview {
				if inc.ApprovalEpoch == 0 || decision != "" {
					return held
				}
			} else if inc.ApprovalEpoch > 0 {
				return held
			}
		}
	}
	return nil
}

// authorisations says who let each executed step run: a person's approval or
// an automatic policy. A step started by the controller on its own (one that
// needs no approval) is not listed.
func authorisations(trail []*types.AuditEntry) []string {
	var lines []string
	for _, e := range trail {
		if e.ToState != types.StateExecuting || e.FromState == types.StateExecuting || e.Actor == "" || e.Actor == "system" {
			continue
		}
		if name, ok := strings.CutPrefix(e.Actor, "policy:"); ok {
			lines = append(lines, fmt.Sprintf("step %-12s authorised by policy %s", e.Action, name))
			continue
		}
		lines = append(lines, fmt.Sprintf("step %-12s approved by %s", e.Action, e.Actor))
	}
	return lines
}

// successorLines prints an add-first successor's facts with their labels
// aligned, as the rest of incidents show is.
func successorLines(s *types.SuccessorRecord, now time.Time, settlement *types.CloudSettlement) []string {
	var lines []string
	for _, f := range s.Facts(now, settlement) {
		lines = append(lines, fmt.Sprintf("%-11s%s", f.Label+":", f.Text))
	}
	return lines
}

// The old controller ignores kept_machines. Its incident rows have "id"
// instead of "incident". Empty arrays look identical, but only a controller
// with the retained-machine handler rejects combining this filter with limit.
func checkKeptMachineSupport(cl *client, kept []types.KeptIncident) error {
	unsupported := errors.New("this controller does not support --kept-machines; upgrade the controller")
	for _, row := range kept {
		if row.Incident == "" {
			return unsupported
		}
	}
	if len(kept) != 0 {
		return nil
	}
	err := cl.do("GET", "/api/v1/incidents?kept_machines=true&limit=1", nil, nil)
	if err == nil {
		return unsupported
	}
	var response *responseError
	if errors.As(err, &response) && response.code == http.StatusBadRequest {
		return nil
	}
	return err
}

// listKeptMachines prints one line per machine that KubeNeuron left running
// for an operator and that is not settled yet.
func listKeptMachines(cmd *cobra.Command, cl *client) error {
	var answer []*types.KeptIncident
	path := "/api/v1/incidents?kept_machines=true"
	if err := holdsShape(cl.do("GET", path, nil, &answer), "GET", path, "list of kept machines"); err != nil {
		return err
	}
	kept := withoutNull(answer)
	if err := checkKeptMachineSupport(cl, kept); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(kept) == 0 {
		_, _ = fmt.Fprintln(out, "No kept machines.")
		return nil
	}
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "INCIDENT\tSTATE\tMACHINE\tPOOL\tSINCE\tNOTICE")
	for _, k := range kept {
		m := k.KeptMachine
		machine := "machine not identified"
		switch {
		case m.Node != "":
			machine = "node " + m.Node
		case m.Machine != "":
			machine = "machine " + m.Machine
		}
		since := ""
		if m.Since != nil {
			since = humanTime(*m.Since)
		}
		notice := types.SuccessorNoticeText(m.Notice, m.NoticeAt)
		if notice == "" {
			notice = fmt.Sprintf("in the incident (%s)", k.State)
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", k.Incident, k.State, machine, m.Pool, since, notice)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "To see what to do with a machine, run kubeneuronctl incidents show <id>")
	return nil
}

// replacementLine is the replaced line of incidents show.
func replacementLine(audit []*types.AuditEntry) string {
	if text := types.Replacement(audit); text != "" {
		return "replaced:  " + text
	}
	return ""
}

// printEvidence prints the evidence block of an incident. No block is
// printed as unknown: a missing observation is never shown as healthy.
func printEvidence(out io.Writer, ev *types.IncidentEvidence) {
	if ev == nil {
		_, _ = fmt.Fprintln(out, "fault:     unknown (no evidence recorded)")
		return
	}
	loc := ev.Location
	_, _ = fmt.Fprintf(out, "fault:     %s; rule: %s\n", loc.Location, loc.Rule)
	if loc.Group != "" {
		_, _ = fmt.Fprintf(out, "group:     %s; incidents: %s\n", loc.Group, strings.Join(loc.Members, ", "))
	}
	for _, line := range loc.Evidence {
		_, _ = fmt.Fprintf(out, "  %s\n", line)
	}
	_, _ = fmt.Fprintf(out, "software:  %s%s\n", ev.Software.State, reasonSuffix(ev.Software.Reason))
	for _, r := range ev.Software.Resources {
		_, _ = fmt.Fprintf(out, "  %s: %d of %d allocatable\n", r.Name, r.Allocatable, r.Capacity)
	}
	for _, comp := range ev.Software.Components {
		_, _ = fmt.Fprintf(out, "  %s: %s\n", comp.Name, comp.State)
	}
	_, _ = fmt.Fprintf(out, "network:   %s%s\n", ev.Network.State, reasonSuffix(ev.Network.Reason))
	for _, r := range ev.Network.Resources {
		_, _ = fmt.Fprintf(out, "  %s: %d of %d allocatable\n", r.Name, r.Allocatable, r.Capacity)
	}
	if p := ev.Network.Plugin; p != nil {
		_, _ = fmt.Fprintf(out, "  %s: %s\n", p.Name, p.State)
	}
}

func reasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return " (" + reason + ")"
}
