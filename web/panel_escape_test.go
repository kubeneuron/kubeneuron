// SPDX-License-Identifier: Apache-2.0

package web

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/impact"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// escapeVariants are the values the panel compares fields of these names
// with. Each variant pass gives every such field one of them, so the views
// render the branches behind those comparisons; the hostile pass gives the
// same fields markers.
var escapeVariants = map[string][]string{
	// AWAITING_APPROVAL twice: with and without an unavailable impact preview.
	"state":                       {"AWAITING_APPROVAL", "AWAITING_APPROVAL", "NEEDS_HUMAN", "EXECUTING", "OBSERVING", "RESOLVED", "blocked", "uploaded", "queued", "Paused", "Draft", "Eligible", "ObservedOnly", "NotApplicable"},
	"decision":                    {"withdrawn", "approved", "rejected"},
	"to_state":                    {"EXECUTING", "AWAITING_APPROVAL", "RESOLVED"},
	"from_state":                  {"AWAITING_APPROVAL", "EXECUTING", "OBSERVING"},
	"type":                        {"Ready", "MemoryPressure"},
	"status":                      {"False", "True", "Unknown"},
	"profile_selection":           {"none", "label"},
	"progress_status":             {"confirmed", "not_confirmed", "unknown"},
	"node_conditions_unavailable": {"NodeNotFound", "Forbidden"},
	"location":                    {"this-node", "other-node"},
	"device_actions":              {"eligible", "not-applicable", "unavailable"},
	"decision_channel":            {"reset-unavailable", "provider-unavailable", "panel"},
	"channel":                     {"reset-unavailable", "provider-unavailable", "slack"},
	"action":                      {"recovery-held", "approval-withdrawn", "approve"},
	"actor":                       {"system", "alice"},
}

// escapeAbsent are fields whose presence makes the panel render them instead
// of the rest of the answer; odd variant passes leave them out.
var escapeAbsent = []string{"unavailable"}

// mapKey stands for a key of a Go map in a generated answer; the harness
// replaces it with a marker, as it does every string.
const mapKey = "\x01key"

// escapeRoutes lists what each route the panel reads answers, by the Go type
// its handler encodes. Every string in an answer becomes a marker; numbers,
// booleans and times keep their JSON kind, as the handler writes them.
func escapeRoutes() map[string]any {
	page := func(item reflect.Type) map[string]any {
		return map[string]any{"items": []any{answer(item, 0)}, "next_cursor": "s"}
	}
	incident := answer(reflect.TypeFor[types.Incident](), 0).(map[string]any)
	incident["remove_first_held"] = "s"
	incident["observed_lifetime_count"] = true
	node := answer(reflect.TypeFor[types.Node](), 0).(map[string]any)
	node["outside_agent_selector"] = true
	node["agent_start_refusal"] = "s"
	node["agent_reporting"] = true
	readiness := page(reflect.TypeFor[operations.Readiness]())
	readiness["evaluator_version"] = "s"
	return map[string]any{
		"GET /api/v1/session":                                  map[string]any{"authenticated": true, "basic": true, "sso": true, "actor": "s", "method": "s"},
		"GET /api/v1/pause":                                    answer(reflect.TypeFor[httpapi.PauseInfo](), 0),
		"GET /api/v1/incidents":                                []any{incident},
		"GET /api/v1/incidents/{id}":                           answer(reflect.TypeFor[httpapi.IncidentDetail](), 0),
		"GET /api/v1/incidents/{id}/impact-preview":            answer(reflect.TypeFor[impact.Preview](), 0),
		"POST /api/v1/incidents/{id}/impact-preview/recompute": answer(reflect.TypeFor[impact.Preview](), 0),
		"GET /api/v1/nodes":                                    []any{node},
		"GET /api/v1/nodes/{node}/readiness":                   answer(reflect.TypeFor[operations.Readiness](), 0),
		"GET /api/v1/readiness":                                readiness,
		"GET /api/v1/inventory-summary":                        map[string]any{},
		"GET /api/v1/candidates":                               page(reflect.TypeFor[operations.CandidateConfiguration]()),
		"GET /api/v1/candidates/{id}/preview":                  answer(reflect.TypeFor[operations.PolicyImpactPreview](), 0),
		"POST /api/v1/candidates/{id}/preview":                 answer(reflect.TypeFor[operations.PolicyImpactPreview](), 0),
		"GET /api/v1/health-checks":                            page(reflect.TypeFor[operations.HealthCheckRun]()),
		"GET /api/v1/simulations":                              page(reflect.TypeFor[operations.RemediationSimulation]()),
		"GET /api/v1/autonomy/plans":                           page(reflect.TypeFor[operations.GPUAutonomyPlan]()),
		"GET /api/v1/autonomy/plans/{id}":                      answer(reflect.TypeFor[operations.GPUAutonomyPlan](), 0),
		"GET /api/v1/audit-events":                             page(reflect.TypeFor[types.OperationalAuditEvent]()),
		"GET /api/v1/report/recovery":                          answer(reflect.TypeFor[types.RecoveryReport](), 0),
		"GET /api/v1/notification-drops":                       answer(reflect.TypeFor[httpapi.NotificationDropsInfo](), 0),
		"GET /api/v1/provider-holds":                           answer(reflect.TypeFor[httpapi.ProviderHoldsInfo](), 0),
		"GET /api/v1/runtime-config":                           answer(reflect.TypeFor[httpapi.RuntimeConfigInfo](), 0),
	}
}

var timeType = reflect.TypeFor[time.Time]()

// answer builds a JSON value of Go type t with every field present: strings
// "s", numbers 1, booleans true, times as the encoder writes them, one element
// per slice and one entry per map.
func answer(t reflect.Type, depth int) any {
	if depth > 12 {
		return nil
	}
	if t == timeType {
		return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Format(time.RFC3339Nano)
	}
	if t.Implements(reflect.TypeFor[json.Marshaler]()) || reflect.PointerTo(t).Implements(reflect.TypeFor[json.Marshaler]()) {
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
			return nil // json.RawMessage: no structure of its own
		}
	}
	switch t.Kind() {
	case reflect.Pointer:
		return answer(t.Elem(), depth+1)
	case reflect.String:
		return "s"
	case reflect.Bool:
		return true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return 1
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return "s" // []byte encodes as a base64 string
		}
		return []any{answer(t.Elem(), depth+1)}
	case reflect.Map:
		return map[string]any{mapKey: answer(t.Elem(), depth+1)}
	case reflect.Interface:
		return "s"
	case reflect.Struct:
		out := map[string]any{}
		addFields(out, t, depth)
		return out
	}
	return nil
}

func addFields(out map[string]any, t reflect.Type, depth int) {
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		name, _, _ := strings.Cut(tag, ",")
		if name == "-" || (!f.IsExported() && !f.Anonymous) {
			continue
		}
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct && ft != timeType {
				addFields(out, ft, depth)
				continue
			}
		}
		if name == "" {
			name = f.Name
		}
		if strings.Contains(tag, ",string") {
			out[name] = "1"
			continue
		}
		out[name] = answer(f.Type, depth+1)
	}
}

// keptPaths lists the strings of the answers that are no free text: times the
// encoder writes. The harness leaves them as they are.
func keptPaths(prefix string, v any, out *[]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			keptPaths(prefix+"."+k, e, out)
		}
	case []any:
		for _, e := range x {
			keptPaths(prefix+"[]", e, out)
		}
	case string:
		if _, err := time.Parse(time.RFC3339Nano, x); err == nil {
			*out = append(*out, prefix)
		}
	}
}

type escapeResult struct {
	Fatal   string              `json:"fatal"`
	Errors  []string            `json:"errors"`
	Leaks   []escapeFinding     `json:"leaks"`
	Unsafe  []escapeFinding     `json:"unsafe"`
	Reached map[string][]string `json:"reached"`
	Reads   []string            `json:"reads"`
	Toasts  []string            `json:"toasts"`
	Fetches []string            `json:"fetches"`
	Sinks   int                 `json:"sinks"`
}

type escapeFinding struct {
	Path    string `json:"path"`
	Sink    string `json:"sink"`
	Where   string `json:"where"`
	Snippet string `json:"snippet"`
	Context any    `json:"context"`
}

// runEscapeHarness renders the panel under node with the given answers and
// returns where every marker ended up.
func runEscapeHarness(t *testing.T, routes map[string]any, pass string) escapeResult {
	t.Helper()
	node := lookNode(t, "the panel is not rendered")
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	script := regexp.MustCompile(`(?s)<script>\n(.*?)</script>`).FindStringSubmatch(string(raw))
	if script == nil {
		t.Fatal("panel has no inline script")
	}
	var keep []string
	for key, v := range routes {
		_, pattern, _ := strings.Cut(key, " ")
		keptPaths(pattern, v, &keep)
	}
	fixtures, err := json.Marshal(map[string]any{"routes": routes, "keepAbsolute": keep, "mapKey": mapKey, "variants": escapeVariants, "absent": escapeAbsent})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "fixtures.json")
	if err := os.WriteFile(file, fixtures, 0o600); err != nil {
		t.Fatal(err)
	}
	harness, err := filepath.Abs("testdata/panel_escape.js")
	if err != nil {
		t.Fatal(err)
	}
	cmd := nodeCommand(t, node, harness, file, pass)
	cmd.Stdin = strings.NewReader(script[1])
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got escapeResult
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %.400s", err, out)
	}
	if got.Fatal != "" {
		t.Fatalf("harness: %s", got.Fatal)
	}
	return got
}

// Every value the API sends reaches the panel's markup only escaped: each
// string field of each route the panel reads, generated from the Go type its
// handler encodes, carries markup and quotes, and the panel renders every view,
// the drawer of an incident and the answers to its actions, accepted and
// refused. No such text appears in markup as written, none lands in a URL,
// style or event attribute or an unquoted one, and every field the panel reads
// is one the API sends.
func TestPanelEscapesEveryServerValue(t *testing.T) {
	lookNode(t, "the panel is not rendered")
	passes := []string{"hostile"}
	longest := 0
	for _, values := range escapeVariants {
		longest = max(longest, len(values))
	}
	for k := range longest {
		passes = append(passes, fmt.Sprintf("variant:%d", k))
	}
	var mu sync.Mutex
	reached := map[string]bool{}
	fetched := map[string]bool{}
	t.Run("passes", func(t *testing.T) {
		for _, pass := range passes {
			t.Run(pass, func(t *testing.T) {
				t.Parallel()
				got := runEscapeHarness(t, escapeRoutes(), pass)
				checkEscapeResult(t, pass, got)
				mu.Lock()
				defer mu.Unlock()
				for p := range got.Reached {
					reached[p] = true
				}
				for _, f := range got.Fetches {
					method, path, _ := strings.Cut(f, " ")
					fetched[method+" "+regexp.MustCompile(`kn\d+%3Ci%3E[^/?]*`).ReplaceAllString(strings.SplitN(path, "?", 2)[0], "{id}")] = true
				}
			})
		}
	})
	if t.Failed() || t.Skipped() {
		return
	}
	for route := range escapeRoutes() {
		pattern := regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(route, "{id}")
		if !fetched[pattern] {
			t.Errorf("the panel never read %s: no view or action of the harness reached it", route)
		}
	}
	if len(reached) < 120 {
		t.Errorf("only %d fields reached the markup: the harness did not render the panel", len(reached))
	}
	t.Logf("%d passes; %d fields of the API reached the markup, all escaped", len(passes), len(reached))
}

func checkEscapeResult(t *testing.T, pass string, got escapeResult) {
	t.Helper()
	for _, e := range got.Errors {
		t.Errorf("%s: rendering failed: %s", pass, e)
	}
	for _, e := range got.Toasts {
		t.Errorf("%s: an action failed in the panel: %s", pass, e)
	}
	for _, l := range got.Leaks {
		t.Errorf("%s: %s reaches %s %s unescaped: …%s…", pass, l.Path, l.Where, l.Sink, l.Snippet)
	}
	for _, u := range got.Unsafe {
		t.Errorf("%s: %s reaches %s in %v", pass, u.Path, u.Where, u.Context)
	}
	for _, r := range got.Reads {
		if !escapeReadsNotInType[r] {
			t.Errorf("%s: the panel reads %s, which the Go type of the answer does not have", pass, r)
		}
	}
}

// escapeReadsNotInType are fields the panel reads that the answer's Go type
// does not declare: the handler adds them by hand.
var escapeReadsNotInType = map[string]bool{
	"/api/v1/inventory-summary.diagnosticText": true,
	"/api/v1/inventory-summary.unselectedText": true,
}
