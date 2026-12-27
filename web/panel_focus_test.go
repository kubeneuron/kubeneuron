// SPDX-License-Identifier: Apache-2.0

package web

import (
	"bytes"
	"html"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The incident drawer and the lists worked with the keyboard: what takes the
// focus, where Tab and Escape lead, what a refresh does to it, and that a
// closed drawer sends nothing. The cases are in testdata/panel_focus.js.
func TestPanelFocus(t *testing.T) {
	page, err := dist.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	node := lookNode(t, "the panel is not run")
	names, err := nodeCommand(t, node, "testdata/panel_focus.js").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range strings.Split(string(names), "\n") {
		t.Run(name, func(t *testing.T) {
			cmd := nodeCommand(t, node, "testdata/panel_focus.js", name)
			cmd.Stdin = bytes.NewReader(page)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}

// The browser scrolls to what gets the focus. The page lets it do so only for
// what a person just did: a Health button, Tab in the drawer, and closing the
// drawer. Every other call can follow an answer or a refresh.
func TestPanelMovesTheFocusWithoutAScroll(t *testing.T) {
	raw, err := dist.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	asked := map[string]int{
		`if(focusWhenShown){ $(focusWhenShown).focus(); focusWhenShown = ""; }`:                          1,
		`if(missing){ toast(missing, "bad"); $(node ? "healthReason" : "healthNode").focus(); return; }`: 1,
		`(e.shiftKey ? stops[stops.length - 1] : stops[0]).focus();`:                                     1,
		`if(id) (incidentLink(viewBox(), id) || viewHeading()).focus();`:                                 1,
	}
	call := regexp.MustCompile(`\bfocus\b["'\]]*\s*(?:\?\.\s*)?\(|\.focus\b`)
	without := 0
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		calls := len(call.FindAllString(line, -1))
		if calls == 0 {
			continue
		}
		if asked[line] > 0 {
			asked[line]--
			continue
		}
		if calls != strings.Count(line, ".focus({preventScroll: true})") {
			t.Errorf("line %d can scroll the page to what gets the focus: %s", i+1, line)
		}
		without += calls
	}
	for line, left := range asked {
		if left > 0 {
			t.Errorf("the page has no line %s", line)
		}
	}
	if without == 0 {
		t.Error("found no call that moves the focus without a scroll")
	}
}

// On a narrow screen the rows of a table with controls are blocks, and the
// style names each cell. The names are those of the column heads.
func TestPanelStackedTablesNameTheirColumns(t *testing.T) {
	raw, err := dist.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	tables := regexp.MustCompile(`(?s)<table class="card acts"><thead>(.*?)</thead><tbody id="(\w+)">`).FindAllStringSubmatch(page, -1)
	if len(tables) != 5 {
		t.Fatalf("found %d tables with controls, want 5", len(tables))
	}
	for _, table := range tables {
		var heads, names []string
		for _, th := range regexp.MustCompile(`(?s)<th[^>]*>(.*?)</th>`).FindAllStringSubmatch(table[1], -1) {
			heads = append(heads, html.UnescapeString(th[1]))
		}
		for _, rule := range regexp.MustCompile(`#`+table[2]+` td:nth-child\(\d+\)::before\{content:"([^"]*)"\}`).FindAllStringSubmatch(page, -1) {
			names = append(names, rule[1])
		}
		if len(heads) == 0 || strings.Join(heads, "|") != strings.Join(names, "|") {
			t.Errorf("%s: cells are named %q, the heads are %q", table[2], names, heads)
		}
	}
}

// In the incident list and the drawer the results of decisions stay in sight,
// in the list unless they are marked to stay in the page. In the other views
// they scroll with the page. Nothing here lays it out.
func TestPanelDecisionResultsScrollWithTheOtherViews(t *testing.T) {
	raw, err := dist.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	style := page[strings.Index(page, "<style>"):strings.Index(page, "</style>")]
	all := strings.Index(style, "\n.decisionResults{flex:none;position:sticky;top:0;")
	view := strings.Index(style, "\n#viewDecisionResult,.decisionResults.inflow{position:static}\n")
	if all < 0 || view < all {
		t.Error("the results do not stay in sight in the list, or do in the other views")
	}
	if !strings.Contains(style, "\nhtml:has(#incDecisionResult .decisionResult:not(:empty)){scroll-padding-top:") {
		t.Error("a control that gets the focus can stop below the results of the list")
	}
}

// The Operations fields are wide enough for their hints, which hold the only
// examples. The widths were measured in a browser for these words and nothing
// here lays the page out, so a new hint or width has to be measured again.
func TestPanelOperationsFieldsFitTheirHints(t *testing.T) {
	raw, err := dist.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	style := page[strings.Index(page, "<style>"):strings.Index(page, "</style>")]
	for _, rule := range []string{
		`#view-operations .opsgrid{grid-template-columns:repeat(auto-fit,minmax(min(100%,300px),1fr))}`,
		`#opsTenant,#opsCluster{width:min(100%,170px)}`,
		`#simulationAction,#simulationScope{flex:1 0 min(100%,185px)}`,
		`#simulationClass,#simulationDevice{flex:1 0 min(100%,115px)}`,
	} {
		if !strings.Contains(style, "\n"+rule+"\n") {
			t.Errorf("no rule %s", rule)
		}
		// A second rule for the same place could take the width back.
		for _, selector := range strings.Split(rule[:strings.Index(rule, "{")], ",") {
			if n := strings.Count(style, selector); n != 1 {
				t.Errorf("%d rules for %s, want 1", n, selector)
			}
		}
	}
	if !regexp.MustCompile(`\.row\{[^}]*flex-wrap:wrap`).MatchString(style) {
		t.Error("the fields of a row do not wrap")
	}

	view := page[strings.Index(page, `id="view-operations"`):strings.Index(page, `id="view-autonomy"`)]
	var hints []string
	for _, m := range regexp.MustCompile(`<input id="(\w+)"[^<>]* placeholder="([^"]*)"`).FindAllStringSubmatch(view, -1) {
		hints = append(hints, m[1]+": "+m[2])
	}
	want := []string{
		"opsTenant: tenant scope (optional)",
		"opsCluster: cluster scope (optional)",
		"candidateActor: audited actor (required with shared token)",
		"healthNode: node (required)",
		"healthReason: reason (required)",
		"healthDevice: device ID",
		"healthActor: audited actor",
		"simulationNode: node",
		"simulationClass: problem class",
		"simulationAction: action, e.g. reset-device",
		"simulationScope: scope, e.g. physical-device",
		"simulationDevice: device ID",
		"simulationRationale: operator rationale",
		"simulationActor: audited actor",
	}
	if got := strings.Join(hints, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("the hints are not the measured ones:\n%s", got)
	}
}

// The rows become blocks at a window width of 1200 px and less. The width was
// chosen from measurements in a browser; this test only keeps it.
func TestPanelTablesStackAtTheMeasuredWidth(t *testing.T) {
	raw, err := dist.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	block := regexp.MustCompile(`(?s)\n@media \(max-width:1200px\)\{\n(.*?)\n\}\n`).FindStringSubmatch(page)
	if block == nil {
		t.Fatal("no rules for 1200 px and less")
	}
	for _, rule := range []string{
		`.acts,.acts tbody{display:block}`,
		`.acts thead{display:none}`,
		`.acts tr{display:grid;`,
		`.acts td:not([colspan])::before{display:block;`,
	} {
		if !strings.Contains(block[1], rule) || strings.Count(page, rule) != 1 {
			t.Errorf("%s is not a rule for 1200 px and less only", rule)
		}
	}
}

// On the narrow layout a cell is named after its column. A message that spans
// the row (loading, denied, failed, empty) belongs to no column and gets no
// name; a data cell keeps its own. Above that width no cell is named. The test
// weighs the rules as a browser does: more IDs first, then more classes,
// attributes and pseudo-classes.
func TestPanelSpanningMessagesCarryNoColumnName(t *testing.T) {
	raw, err := dist.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	block := regexp.MustCompile(`(?s)\n@media \(max-width:(\d+)px\)\{\n(  \.acts,.*?)\n\}\n`).FindStringSubmatch(page)
	if block == nil {
		t.Fatal("no rules for the narrow layout")
	}
	limit, err := strconv.Atoi(block[1])
	if err != nil {
		t.Fatal(err)
	}
	const spanning = ".acts td[colspan]:not(#_)::before"
	column := regexp.MustCompile(`^#(\w+) td:nth-child\((\d+)\)::before$`)
	type rule struct {
		table        string // empty: every table with controls
		child        int
		ids, classes int
		content      string
	}
	var rules []rule
	for _, m := range regexp.MustCompile(`(?m)^\s*([^\n{}]+)\{content:([^;{}]+)\}$`).FindAllStringSubmatch(block[2], -1) {
		if m[1] == spanning {
			rules = append(rules, rule{ids: 1, classes: 2, content: m[2]})
			continue
		}
		c := column.FindStringSubmatch(m[1])
		if c == nil {
			t.Fatalf("this test cannot weigh %s", m[1])
		}
		child, _ := strconv.Atoi(c[2])
		rules = append(rules, rule{c[1], child, 1, 1, strings.Trim(m[2], `"`)})
	}
	if n := strings.Count(block[2], "content:"); n != len(rules) {
		t.Fatalf("read %d of %d names", len(rules), n)
	}
	name := func(width int, table string, child int, spans bool) string {
		won := rule{content: "none"}
		for _, r := range rules {
			applies := r.table == table && r.child == child || r.table == "" && spans
			if width > limit || !applies {
				continue
			}
			if r.ids > won.ids || r.ids == won.ids && r.classes >= won.classes {
				won = r
			}
		}
		return won.content
	}
	for _, view := range []struct {
		table, first string
		columns      int
	}{
		{"incRows", "Incident", 7},
		{"candidateRows", "ID", 6},
		{"healthRows", "ID", 5},
		{"simulationRows", "ID", 5},
		{"autonomyRows", "Plan", 6},
	} {
		if !regexp.MustCompile(`<table class="card acts">.*?(?s:.{0,400}?)<tbody id="` + view.table + `">`).MatchString(page) {
			t.Errorf("%s is not in a table with controls", view.table)
		}
		for _, width := range []int{390, 1200, 1201} {
			if got := name(width, view.table, 1, true); got != "none" {
				t.Errorf("%s at %d px: a message across the row starts with %q", view.table, width, got)
			}
			want := view.first
			if width == 1201 {
				want = "none"
			}
			if got := name(width, view.table, 1, false); got != want {
				t.Errorf("%s at %d px: the first cell of a data row is named %q, want %q", view.table, width, got, want)
			}
			for child := 2; child <= view.columns; child++ {
				if got := name(width, view.table, child, false); (got == "none") != (width == 1201) {
					t.Errorf("%s at %d px: cell %d of a data row is named %q", view.table, width, child, got)
				}
			}
		}
	}
}

// Every select and file field of the panel has a name of its own. A text field
// without a label is named by its placeholder.
func TestPanelFieldsHaveNames(t *testing.T) {
	raw, err := dist.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	fields := regexp.MustCompile(`<select\b[^<>]*>|<input\b[^<>]*type="file"[^<>]*>`).FindAllString(page[:strings.Index(page, "<script>")], -1)
	if len(fields) < 5 {
		t.Fatalf("found %d fields", len(fields))
	}
	for _, field := range fields {
		id := regexp.MustCompile(` id="(\w+)"`).FindStringSubmatch(field)
		if strings.Contains(field, "aria-label=") || (id != nil && strings.Contains(page, `<label for="`+id[1]+`"`)) {
			continue
		}
		t.Errorf("no label for %s", field)
	}
}

// The overview says in words what a GPU's square says by colour: every square
// is named with its index and state, and the GPUs with an active incident are
// also listed as text. A closed incident and one whose fault count has no
// known date give no state.
func TestPanelOverviewNamesTheGPUStates(t *testing.T) {
	type gpu struct {
		Index int    `json:"index"`
		UUID  string `json:"uuid"`
		Model string `json:"model"`
	}
	type node struct {
		Name      string `json:"name"`
		Reporting bool   `json:"agent_reporting"`
		GPUs      []gpu  `json:"gpus"`
	}
	type target struct {
		Node string `json:"node"`
		UUID string `json:"gpu_uuid"`
	}
	type incident struct {
		State    string `json:"state"`
		Target   target `json:"target"`
		Lifetime int    `json:"observed_lifetime_count,omitempty"`
	}
	gpus := func(prefix string) (out []gpu) {
		for i := range 5 {
			out = append(out, gpu{Index: i, UUID: prefix + string(rune('0'+i)), Model: "m"})
		}
		return out
	}
	view := struct {
		Nodes     []node     `json:"nodes"`
		Incidents []incident `json:"incidents"`
	}{
		[]node{{"live", true, gpus("a")}, {"silent", false, gpus("b")}},
		[]incident{
			{State: "AWAITING_APPROVAL", Target: target{"live", "a0"}},
			{State: "EXECUTING", Target: target{"live", "a1"}},
			{State: "NEEDS_HUMAN", Target: target{"live", "a1"}},
			{State: "EXECUTING", Target: target{"live", "a1"}},
			{State: "RESOLVED", Target: target{"live", "a2"}},
			{State: "NEEDS_HUMAN", Target: target{"live", "a3"}, Lifetime: 9},
			{State: "EXECUTING", Target: target{"silent", "b4"}},
		},
	}
	var grid string
	panelScript(t, []string{"statCard", "agentReporting", "agentLive", "gpuCounts", "lastKnownCaption", "agentStartRefusalText", "agentStartRefusalLink", "removeFirstHeld", "lifetimeCountLine", "gpuClassFor", "gpuState", "utcTime", "renderOverview"}, `
const cache = JSON.parse(process.argv[1]);
const elements = {};
const $ = id => elements[id] || (elements[id] = {style: {}});
const topoSeen = {};
renderOverview();
process.stdout.write(JSON.stringify($("fleetGrid").innerHTML));
`, view, &grid)
	find := func(pattern string) (out []string) {
		for _, m := range regexp.MustCompile(pattern).FindAllStringSubmatch(grid, -1) {
			out = append(out, m[1])
		}
		return out
	}
	for _, check := range []struct {
		what      string
		got, want []string
	}{
		{"names of the squares", find(`role="img" aria-label="([^"]*)"`), []string{
			"GPU 0 · Awaiting approval", "GPU 1 · Executing, Needs human", "GPU 2 · No active incident",
			"GPU 3 · No active incident", "GPU 4 · No active incident",
			"GPU 0 · No active incident · last known", "GPU 1 · No active incident · last known",
			"GPU 2 · No active incident · last known", "GPU 3 · No active incident · last known",
			"GPU 4 · Executing · last known"}},
		{"listed GPUs", find(`<div>(GPU [^<]*)</div>`), []string{
			"GPU 0 · Awaiting approval", "GPU 1 · Executing, Needs human", "GPU 4 · Executing · last known"}},
	} {
		if strings.Join(check.got, "\n") != strings.Join(check.want, "\n") {
			t.Errorf("%s:\n got %q\nwant %q", check.what, check.got, check.want)
		}
	}
}
