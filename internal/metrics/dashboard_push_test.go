// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/kubeneuron/kubeneuron/internal/gpucatalog"
)

var (
	// The start of the form gpucatalog.Current writes.
	currentRe = regexp.MustCompile(`\((kubeneuron_[a-z0-9_]+(?:\{[^}]*\})?) and timestamp\(`)
	// An aggregation or function name directly before its parenthesis.
	beforeParenRe = regexp.MustCompile(`\b([a-z_]+)\s*(?:(?:by|without)\s*\([^)]*\)\s*)?$`)
	addingRe      = regexp.MustCompile(`^(?:sum|count|avg|stddev|stdvar|quantile|topk|bottomk|group|count_values)$`)
	// A quoted label name in a grouping or matching list.
	quotedGroupingRe = regexp.MustCompile(`\b(?:by|without|on|ignoring|group_left|group_right)\s*\([^)]*["'][^)]*\)`)
)

// processGauges returns the index of every KubeNeuron gauge read in expr.
// Counters and histogram series hold what one process counted, so adding
// those of two processes counts nothing twice. kubeneuron_gpu_* comes from
// the DCGM exporter, not from a controller or an agent.
func processGauges(expr string) [][]int {
	var out [][]int
	for _, m := range dashboardMetricRe.FindAllStringIndex(expr, -1) {
		name := expr[m[0]:m[1]]
		// kubeneuron_shadow and kubeneuron_installation are labels.
		if strings.HasPrefix(name, "kubeneuron_gpu_") || name == "kubeneuron_shadow" || name == "kubeneuron_installation" {
			continue
		}
		counted := false
		for _, suffix := range []string{"_total", "_bucket", "_sum", "_count"} {
			counted = counted || strings.HasSuffix(name, suffix)
		}
		if !counted {
			out = append(out, m)
		}
	}
	return out
}

// oneNumber lists the panel queries that read a gauge outside the Current
// form. None of them adds: a maximum, a minimum or the time of the last push.
var oneNumber = map[string]bool{
	`count(max by (from_node, cluster) (label_replace(label_replace(up{job="kubeneuron-agent"} == 0,"from_node","$1","instance","(.+)"),"from_node","$1","node","(.+)")) or (time() - max by (from_node, cluster) (label_replace(label_replace(label_replace(label_replace(max_over_time((timestamp(kubeneuron_agent_spool_depth{"service.name"="kubeneuron-agent","k8s.node.name"!=""}) or timestamp(kubeneuron_agent_spool_depth{service_name="kubeneuron-agent",k8s_node_name!=""}) or timestamp(target_info{job="kubeneuron-agent"}) or timestamp(kubeneuron_agent_spool_depth{job="kubeneuron-agent",node!=""}) or ((timestamp(kubeneuron_agent_spool_depth{"service.name"="kubeneuron-agent","k8s.node.name"=""}) or timestamp(kubeneuron_agent_spool_depth{service_name="kubeneuron-agent",k8s_node_name=""})) unless on() present_over_time(target_info{job="kubeneuron-agent"}[1h])))[1h:1m]),"from_node","$1","instance","(.+)"),"from_node","$1","node","(.+)"),"from_node","$1","k8s.node.name","(.+)"),"from_node","$1","k8s_node_name","(.+)"))) > 120 unless on (from_node, cluster) max by (from_node) (label_replace(label_replace(label_replace(label_replace(max_over_time(timestamp(target_info{job="kubeneuron-agent",cluster!=""})[1h:1m]),"from_node","$1","instance","(.+)"),"from_node","$1","node","(.+)"),"from_node","$1","k8s.node.name","(.+)"),"from_node","$1","k8s_node_name","(.+)"))) or on() vector(0)`: true,
	`(min(kubeneuron_tls_certificate_not_after_seconds) - time()) / 86400`: true,
	`max(kubeneuron_cordon_state_unreadable_nodes)`:                        true,
}

// adds reports whether an aggregation around the text at index i of expr adds
// or counts series, however many parentheses and functions are in between.
func adds(expr string, i int) bool {
	depth := 0
	for i--; i >= 0; i-- {
		switch expr[i] {
		case ')':
			depth++
		case '(':
			if depth > 0 {
				depth--
				continue
			}
			if m := beforeParenRe.FindStringSubmatch(expr[:i]); m != nil && addingRe.MatchString(m[1]) {
				return true
			}
		}
	}
	return false
}

// twoPushes returns the gauges in expr that can be read from a replaced
// process and its successor at once. A panel (strict) must read a gauge in
// the Current form or be listed in oneNumber; a rule may also compare the
// plain series, but not add or count it.
func twoPushes(expr string, strict bool) []string {
	if strict && oneNumber[expr] {
		return nil
	}
	for _, m := range currentRe.FindAllStringSubmatch(expr, -1) {
		expr = strings.ReplaceAll(expr, gpucatalog.Current(m[1]), "(CURRENT)")
	}
	var bad []string
	for _, m := range processGauges(expr) {
		if strict || adds(expr, m[0]) {
			bad = append(bad, expr[m[0]:m[1]])
		}
	}
	return bad
}

// After an upgrade the pushed gauges of the replaced controller stay readable
// for the store's look-back window. A panel that adds them to the new ones
// shows a number that was never true.
func TestQueriesReadOneProcessPerGauge(t *testing.T) {
	seen := 0
	for _, d := range loadAll(t) {
		eachTarget(d, func(p panel, tg target) {
			seen += len(processGauges(tg.Expr))
			for _, name := range twoPushes(tg.Expr, true) {
				t.Errorf("%s: %s: %s can be read from two versions at once: %s", d.Path, p.Title, name, tg.Expr)
			}
		})
	}
	if seen < 15 {
		t.Fatalf("found only %d gauge reads on the boards; the probe no longer sees them", seen)
	}
	paths, err := filepath.Glob(filepath.Join(repoRoot, "configs/vmalert/*rules.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("finding alert and recording rules: %v", err)
	}
	for _, path := range append(paths, filepath.Join(repoRoot, "deploy/kubernetes/dependencies/observability/rules.yaml")) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range twoPushes(string(raw), false) {
			t.Errorf("%s: adds or counts %s across versions", path, name)
		}
	}
}

// PromQL before Prometheus 3 refuses a quoted label name in a grouping, and
// the panel then shows an error instead of a number.
func TestQueriesGroupByPlainLabelNames(t *testing.T) {
	for _, d := range loadAll(t) {
		eachTarget(d, func(p panel, tg target) {
			if bad := quotedGroupingRe.FindString(tg.Expr); bad != "" {
				t.Errorf("%s: %s: Prometheus 2 refuses %s", d.Path, p.Title, bad)
			}
		})
	}
	for expr, bad := range map[string]bool{
		`max by ("k8s.node.name") (x)`:                              true,
		`max without (job, "service.version") (x)`:                  true,
		`x == ignoring ('service.version') y`:                       true,
		`x * on (node) group_left ("service.version") y`:            true,
		`max by (from_node) (x{"service.name"="kubeneuron-agent"})`: false,
		`label_replace(x,"from_node","$1","k8s.node.name","(.+)")`:  false,
		`count(x) OR on() vector(0)`:                                false,
	} {
		if got := quotedGroupingRe.MatchString(expr); got != bad {
			t.Errorf("quoted grouping in %s = %v, want %v", expr, got, bad)
		}
	}
}

// hack/check-rules.sh runs the filtered queries of the hand-maintained
// board on promtool and vmalert-tool. The copies there must be the board's.
func TestUpgradeCasesUseTheBoardQueries(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot, "configs/vmalert/gpu-promql-rules.test.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	board := map[string]bool{}
	for _, d := range loadAll(t) {
		if d.Path == legacyDashboardPath {
			eachTarget(d, func(_ panel, tg target) { board[tg.Expr] = true })
		}
	}
	cases := 0
	for _, line := range strings.Split(string(raw), "\n") {
		expr, ok := strings.CutPrefix(strings.TrimSpace(line), "- expr: ")
		if !ok || !strings.Contains(expr, "scalar(") && !strings.Contains(expr, "vector(0)") {
			continue
		}
		cases++
		if !board[strings.Trim(expr, "'")] {
			t.Errorf("no panel of %s has this query: %s", legacyDashboardPath, expr)
		}
	}
	if cases < 20 {
		t.Fatalf("found %d cases, want at least 20", cases)
	}
}

// oneSpelling returns the labels of a pushed series that expr looks up under
// only one of the names a store may give them. VictoriaMetrics keeps
// service.name and k8s.node.name, or service_name and k8s_node_name when it
// is told to. Prometheus writes service.name to job, and k8s_node_name only
// to target_info unless it is told to promote it.
func oneSpelling(expr string) []string {
	var bad []string
	for _, m := range serviceRe.FindAllStringSubmatch(expr, -1) {
		if !strings.Contains(expr, m[1]+`{"service.name"="`+m[2]+`"`) ||
			!strings.Contains(expr, m[1]+`{service_name="`+m[2]+`"`) ||
			!strings.Contains(expr, m[1]+`{job="`+m[2]+`"`) && !strings.Contains(expr, `target_info{job="`+m[2]+`"`) {
			bad = append(bad, m[2])
		}
	}
	if strings.Contains(expr, `"k8s.node.name"`) &&
		(!strings.Contains(expr, `"k8s_node_name"`) || !strings.Contains(expr, `target_info{`)) {
		bad = append(bad, "k8s.node.name")
	}
	return bad
}

var serviceRe = regexp.MustCompile(`([a-z_]+)\{(?:"service\.name"|service_name)="([a-z-]+)"`)

// jobRe finds a process looked up by job, the name Prometheus gives.
var jobRe = regexp.MustCompile(`([a-z_]+)\{job="([a-z-]+)"`)

// A query that knows one spelling selects nothing in the other stores, and
// "or on() vector(0)" then shows 0 as if it had been counted.
func TestQueriesFindAProcessInEveryStore(t *testing.T) {
	seen := 0
	for _, d := range loadAll(t) {
		eachTarget(d, func(p panel, tg target) {
			seen += len(serviceRe.FindAllString(tg.Expr, -1))
			for _, name := range oneSpelling(tg.Expr) {
				t.Errorf("%s: %s: %s is looked up in one spelling only: %s", d.Path, p.Title, name, tg.Expr)
			}
		})
	}
	if seen < 2 {
		t.Fatalf("found %d queries by service.name, want at least 2", seen)
	}
	paths, err := filepath.Glob(filepath.Join(repoRoot, "configs/vmalert/*rules.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("finding alert and recording rules: %v", err)
	}
	inRules := 0
	for _, path := range append(paths, filepath.Join(repoRoot, "deploy/kubernetes/dependencies/observability/rules.yaml")) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Groups []struct {
				Rules []struct{ Alert, Record, Expr string }
			}
		}
		if err := yaml.Unmarshal(raw, &file); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, g := range file.Groups {
			for _, r := range g.Rules {
				bad := oneSpelling(r.Expr)
				// The other files are for a store that scrapes /metrics,
				// where job is the only name. This one is for pushed series.
				if filepath.Base(path) == "gpu-alert-rules.yaml" {
					inRules += len(serviceRe.FindAllString(r.Expr, -1))
					for _, m := range jobRe.FindAllStringSubmatch(r.Expr, -1) {
						if !strings.Contains(r.Expr, `{"service.name"="`+m[2]+`"`) {
							bad = append(bad, m[2])
						}
					}
				}
				for _, name := range bad {
					t.Errorf("%s: %s%s: %s is looked up in one spelling only", path, r.Alert, r.Record, name)
				}
			}
		}
	}
	if inRules < 6 {
		t.Fatalf("found %d lookups by service name in gpu-alert-rules.yaml, want at least 6", inRules)
	}
	for expr, bad := range map[string]bool{
		`x{"service.name"="a"}`:                                                true,
		`x{"service.name"="a"} or x{service_name="a"}`:                         true,
		`x{"service.name"="a"} or x{job="a"}`:                                  true,
		`x{service_name="a"} or x{job="a"}`:                                    true,
		`x{"service.name"="a"} or x{service_name="b"} or x{job="a"}`:           true,
		`x{"service.name"="a"} or x{service_name="a"} or x{job="a"}`:           false,
		`x{"service.name"="a"} or x{service_name="a"} or target_info{job="a"}`: false,
		`label_replace(x,"n","$1","k8s.node.name","(.+)")`:                     true,
		`label_replace(x or target_info{job="a"},"n","$1","k8s.node.name","")`: true,
		`max(up{job="a"})`: false,
	} {
		if got := oneSpelling(expr); (len(got) > 0) != bad {
			t.Errorf("oneSpelling(%s) = %v, want a finding: %v", expr, got, bad)
		}
	}
}

func TestTwoPushesFindsTheForm(t *testing.T) {
	good := "sum by (state) " + gpucatalog.Current("kubeneuron_incidents")
	agent := "sum" + gpucatalog.Current("kubeneuron_agent_spool_depth")
	for name, c := range map[string]struct {
		expr   string
		strict bool
		bad    bool
	}{
		"current":                {good, true, false},
		"current in a rule":      {good, false, false},
		"current of an agent":    {agent, true, false},
		"plain series":           {`kubeneuron_incidents`, true, true},
		"plain series in a rule": {`kubeneuron_incidents{state="NEEDS_HUMAN"} > 0`, false, false},
		"sum":                    {`sum(kubeneuron_incidents{state="NEEDS_HUMAN"})`, true, true},
		"sum in a rule":          {`sum by (state) (kubeneuron_incidents) > 0`, false, true},
		"grouped sum":            {`sum by (state) (kubeneuron_incidents)`, true, true},
		"max":                    {`max(kubeneuron_incidents)`, true, true},
		"sum of a max":           {`sum(max by (state) (kubeneuron_incidents))`, true, true},
		"max in a rule":          {`max(kubeneuron_incidents) > 0`, false, false},
		"sum of a max in a rule": {`sum(max by (state) (kubeneuron_incidents))`, false, true},
		"sum in parentheses":     {`sum((kubeneuron_incidents))`, false, true},
		"sum of a product":       {`sum(1 * kubeneuron_incidents)`, false, true},
		"sum over time":          {`sum by (state) (last_over_time(kubeneuron_incidents[5m]))`, false, true},
		"next to a sum":          {`sum(up) > 0 and kubeneuron_incidents > 0`, false, false},
		"listed":                 {`max(kubeneuron_cordon_state_unreadable_nodes)`, true, false},
		"counter":                {`sum(rate(kubeneuron_steps_total[5m]))`, true, false},
		"exporter series":        {`count(kubeneuron_gpu_temperature_celsius)`, true, false},
		"different series":       {strings.Replace(good, "(kubeneuron_incidents and", `(kubeneuron_incidents{state="X"} and`, 1), true, true},
		"longer limit":           {strings.Replace(good, "- 180", "- 1800", 1), true, true},
	} {
		if got := twoPushes(c.expr, c.strict); (len(got) > 0) != c.bad {
			t.Errorf("%s: twoPushes(%s) = %v, want a finding: %v", name, c.expr, got, c.bad)
		}
	}
}
