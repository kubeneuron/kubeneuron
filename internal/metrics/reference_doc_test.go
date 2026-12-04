// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The metrics reference is what an operator builds panels and alerts from, so
// it is pinned to the source the same way the dashboards are: every metric
// this package and internal/telemetry declare has a row, every row names a
// declared metric, and the row's type and label set are the declared ones.

const referenceMetricsPath = "docs/reference-metrics.md"

// telemetrySource declares the OTLP export failure counter, the one metric
// outside this package.
const telemetrySource = repoRoot + "/internal/telemetry/telemetry.go"

// declaredTypeRe reads the metric type from the promauto constructor that
// opens a declaration, e.g. promauto.NewCounterVec( -> counter.
var declaredTypeRe = regexp.MustCompile(`New(Counter|Gauge|Histogram|Summary)(?:Vec|Func)?\(`)

// collectorDescRe finds the collector type a NewDesc declaration belongs to,
// e.g. &stateCollector{ desc: prometheus.NewDesc(.
var collectorDescRe = regexp.MustCompile(`&(\w+)\{\s*desc:\s*prometheus\.$`)

// constValueTypeRe reads the type a custom collector gives its samples.
var constValueTypeRe = regexp.MustCompile(`MustNewConstMetric\(\s*[^,]+,\s*prometheus\.(Counter|Gauge|Untyped)Value`)

var codeSpanRe = regexp.MustCompile("`([^`]+)`")

// referenceMetricsKnownGaps lists the differences between the page and the
// code that are known and not yet corrected. An entry that no longer matches a
// difference fails the test, so the list only shrinks.
var referenceMetricsKnownGaps = map[string]bool{
	"missing: kubeneuron_agent_health_source":               true,
	"missing: kubeneuron_agent_signal_source_unavailable":   true,
	"missing: kubeneuron_cordon_state_unreadable_nodes":     true,
	"missing: kubeneuron_forced_unmanaged_evictions_total":  true,
	"missing: kubeneuron_replacement_overlap_seconds":       true,
	"cells: kubeneuron_agent_detections_total":              true,
	"cells: kubeneuron_agent_detections_deduplicated_total": true,
	"cells: kubeneuron_agent_events_rejected_total":         true,
}

// declaredMetricTypesIn reads the type of every metric declared in files.
func declaredMetricTypesIn(t *testing.T, files []string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		text := string(src)
		for _, m := range declaredMetricRe.FindAllStringSubmatchIndex(text, -1) {
			name := text[m[2]:m[3]]
			if strings.HasPrefix(text[m[0]:], "NewDesc") {
				// A custom collector: the type is the value type of the
				// samples its Collect method builds.
				c := collectorDescRe.FindStringSubmatch(text[max(0, m[0]-80):m[0]])
				if c == nil {
					continue
				}
				_, collect, ok := strings.Cut(text, "func (c *"+c[1]+") Collect(")
				if !ok {
					continue
				}
				if v := constValueTypeRe.FindStringSubmatch(collect); v != nil {
					out[name] = strings.ToLower(v[1])
				}
				continue
			}
			before := text[max(0, m[0]-160):m[0]]
			if ts := declaredTypeRe.FindAllStringSubmatch(before, -1); ts != nil {
				out[name] = strings.ToLower(ts[len(ts)-1][1])
			}
		}
	}
	return out
}

// referenceRow is one metric row of a reference table.
type referenceRow struct {
	name       string
	typ        string
	labels     map[string]bool
	hasLabels  bool // the table has a Labels column; one without lists label-less metrics
	cellsMatch bool // the row has as many cells as the header
}

// referenceMetricRows parses every table on the page whose first column is
// "Series".
func referenceMetricRows(t *testing.T, page string) map[string]referenceRow {
	t.Helper()
	rows := map[string]referenceRow{}
	var header []string
	for _, line := range strings.Split(page, "\n") {
		if !strings.HasPrefix(line, "|") {
			header = nil
			continue
		}
		cells := splitTableRow(line)
		if header == nil {
			header = cells
			continue
		}
		if len(header) == 0 || header[0] != "Series" || strings.HasPrefix(cells[0], "---") {
			continue
		}
		name := strings.Trim(cells[0], "`")
		if _, dup := rows[name]; dup {
			t.Errorf("%s has two rows on %s", name, referenceMetricsPath)
		}
		row := referenceRow{name: name, labels: map[string]bool{}, cellsMatch: len(cells) == len(header)}
		for i, h := range header {
			if i >= len(cells) {
				break
			}
			switch h {
			case "Type":
				row.typ = cells[i]
			case "Labels":
				row.hasLabels = true
				// Values in parentheses, e.g. `api` (`operator`, …), are not labels.
				for _, s := range codeSpanRe.FindAllStringSubmatch(stripParenthesised(cells[i]), -1) {
					row.labels[s[1]] = true
				}
			}
		}
		rows[name] = row
	}
	if len(rows) < 10 {
		t.Fatalf("only found %d metric rows on %s; the table shape changed and this test stopped checking anything", len(rows), referenceMetricsPath)
	}
	return rows
}

// splitTableRow splits a Markdown table row into trimmed cells. A pipe inside
// a code span is part of the cell.
func splitTableRow(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	var cells []string
	var cell strings.Builder
	inCode := false
	for _, r := range line {
		switch {
		case r == '`':
			inCode = !inCode
		case r == '|' && !inCode:
			cells = append(cells, strings.TrimSpace(cell.String()))
			cell.Reset()
			continue
		}
		cell.WriteRune(r)
	}
	return append(cells, strings.TrimSpace(cell.String()))
}

func stripParenthesised(s string) string {
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch {
		case r == '(':
			depth++
		case r == ')' && depth > 0:
			depth--
		case depth == 0:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// referenceMetricsDifferences compares the page with the declared metrics.
func referenceMetricsDifferences(rows map[string]referenceRow, declared map[string]map[string]bool, types map[string]string) []string {
	var diffs []string
	for name, labels := range declared {
		row, ok := rows[name]
		switch {
		case !ok:
			diffs = append(diffs, "missing: "+name)
			continue
		case !row.cellsMatch:
			diffs = append(diffs, "cells: "+name)
			continue
		case !sameSet(row.labels, labels):
			where := "page "
			if !row.hasLabels {
				where = "page has no Labels column "
			}
			diffs = append(diffs, "labels: "+name+" "+where+setString(row.labels)+", code "+setString(labels))
		}
		if row.typ != types[name] {
			diffs = append(diffs, "type: "+name+" page "+row.typ+", code "+types[name])
		}
	}
	for name := range rows {
		if _, ok := declared[name]; !ok {
			diffs = append(diffs, "not declared: "+name)
		}
	}
	sort.Strings(diffs)
	return diffs
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func setString(s map[string]bool) string {
	keys := make([]string, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return "[" + strings.Join(keys, ",") + "]"
}

func TestReferenceMetricsPageMatchesDeclaredMetrics(t *testing.T) {
	page, err := os.ReadFile(filepath.Join(repoRoot, referenceMetricsPath))
	if err != nil {
		t.Fatal(err)
	}
	sources := append(packageSources(t), telemetrySource)
	declared := declaredMetricsIn(t, sources)
	types := declaredMetricTypesIn(t, sources)
	if _, ok := declared["kubeneuron_telemetry_export_failures_total"]; !ok {
		t.Fatalf("%s declares no export failure counter; the declaration moved and this test stopped checking it", telemetrySource)
	}
	for name := range declared {
		if types[name] == "" {
			t.Fatalf("cannot tell the type of %s from its declaration; the declaration shape changed", name)
		}
	}
	diffs := referenceMetricsDifferences(referenceMetricRows(t, string(page)), declared, types)
	seen := map[string]bool{}
	for _, d := range diffs {
		seen[d] = true
		if !referenceMetricsKnownGaps[d] {
			t.Errorf("%s: %s", referenceMetricsPath, d)
		}
	}
	for gap := range referenceMetricsKnownGaps {
		if !seen[gap] {
			t.Errorf("known gap %q is no longer a difference; remove it from referenceMetricsKnownGaps", gap)
		}
	}
}

// Every kubeneuron_ name the page puts in code is a declared metric, a series
// the GPU catalog records, or a label the shipped rules use.
func TestReferenceMetricsPageNamesOnlyRealSeries(t *testing.T) {
	page, err := os.ReadFile(filepath.Join(repoRoot, referenceMetricsPath))
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{
		// A label the shadow alerts carry, not a series.
		"kubeneuron_shadow": true,
	}
	for name := range declaredMetricsIn(t, append(packageSources(t), telemetrySource)) {
		known[name] = true
	}
	for name := range catalogSeries(t) {
		known[name] = true
	}
	for _, s := range codeSpanRe.FindAllStringSubmatch(string(page), -1) {
		for _, name := range dashboardMetricRe.FindAllString(s[1], -1) {
			// A family prefix such as kubeneuron_gpu_* names no single series.
			if strings.HasSuffix(name, "_") || known[trimHistogramSuffix(name)] {
				continue
			}
			t.Errorf("%s names %s, which no binary declares and no rule records", referenceMetricsPath, name)
		}
	}
}
