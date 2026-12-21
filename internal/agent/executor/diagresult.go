// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// maxDiagJSONBytes bounds the output the diagnostic reader parses. A larger
// output is not read, and the outcome is what it was before the reader.
const maxDiagJSONBytes = 4 << 20

// diagJSONMembers are the root members `dcgmi diag -j` puts its tests under:
// "DCGM Diagnostic" in DCGM 4, "DCGM GPU Diagnostic" in DCGM 3.
var diagJSONMembers = []string{"DCGM Diagnostic", "DCGM GPU Diagnostic"}

type diagJSON struct {
	TestCategories []struct {
		Tests []diagJSONTest `json:"tests"`
	} `json:"test_categories"`
}

type diagJSONTest struct {
	Name    string `json:"name"`
	Results []struct {
		Status   string            `json:"status"`
		Warnings []diagJSONWarning `json:"warnings"`
	} `json:"results"`
	Summary *struct {
		Status   string            `json:"status"`
		Warnings []diagJSONWarning `json:"warnings"`
	} `json:"test_summary"`
}

// diagJSONWarning is read for its error code only. The warning's text is
// DCGM's and never leaves the restricted evidence.
type diagJSONWarning struct {
	ErrorID *int `json:"error_id"`
}

// readDiagResult reads the full output of `dcgmi diag -j`, before it is cut
// to the captured size, into the header's canonical form. It reads the shape
// of the JSON only: test names, each result's status and DCGM's error codes.
// It returns "" when there is nothing it can stand behind: no JSON, a layout
// it does not know, no test that passed or failed, or a status other than
// Pass, Fail, Skip and Not Run, in a result or a test's summary, without a
// Fail.
func readDiagResult(out []byte, strict bool) string {
	if len(out) > maxDiagJSONBytes {
		return ""
	}
	// The client's output is combined with its standard error, so a line
	// may come before the JSON: it starts at the first line that opens an
	// object.
	start := -1
	for i := 0; i < len(out); i++ {
		if (i == 0 || out[i-1] == '\n') && out[i] == '{' {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	var root map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(out[start:]))
	if err := decoder.Decode(&root); err != nil {
		return ""
	}
	if strict && len(bytes.TrimSpace(out[start+int(decoder.InputOffset()):])) > 0 {
		return ""
	}
	var raw json.RawMessage
	for _, member := range diagJSONMembers {
		if v, ok := root[member]; ok {
			if raw != nil {
				return ""
			}
			raw = v
		}
	}
	var diag diagJSON
	if raw == nil || json.Unmarshal(raw, &diag) != nil {
		return ""
	}
	var (
		result  types.DiagResult
		passed  bool
		unknown bool
	)
	failed := map[string][]int{}
	for _, category := range diag.TestCategories {
		for _, test := range category.Tests {
			if strict && len(test.Results) == 0 && test.Summary == nil {
				return ""
			}
			fail := false
			var codes []int
			for _, r := range test.Results {
				if strict && !retryWarningsOK(r.Status, r.Warnings, false) {
					return ""
				}
				switch diagStatus(r.Status) {
				case "pass":
					passed = true
				case "fail":
					fail = true
					codes = appendCodes(codes, r.Warnings)
				case "skip", "not_run":
				default:
					unknown = true
				}
			}
			if test.Summary != nil {
				if strict && !retryWarningsOK(test.Summary.Status, test.Summary.Warnings, fail) {
					return ""
				}
				// The summary's status counts as a row's does, so a Warn
				// there keeps the result from reading as passed.
				switch diagStatus(test.Summary.Status) {
				case "fail":
					fail = true
					codes = appendCodes(codes, test.Summary.Warnings)
				case "pass", "skip", "not_run":
				default:
					unknown = true
				}
			}
			if !fail {
				continue
			}
			if strict && !strings.EqualFold(strings.TrimSpace(test.Name), "software") {
				return ""
			}
			name := diagTestName(test.Name)
			if !types.ValidDiagTestName(name) {
				result.Unnamed++
				continue
			}
			failed[name] = append(failed[name], codes...)
		}
	}
	if strict && unknown {
		return ""
	}
	switch {
	case len(failed) > 0 || result.Unnamed > 0:
	case passed && !unknown:
		return types.FormatDiagResult(types.DiagResult{Passed: true})
	default:
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(failed)) {
		if len(result.Failed) == types.MaxDiagFailedTests {
			result.Unnamed++
			continue
		}
		codes := slices.Compact(slices.Sorted(slices.Values(failed[name])))
		if len(codes) > types.MaxDiagCodesPerTest {
			// More codes than the header carries: dropping some could
			// make the rest read as the whole story, so the test keeps
			// its name and none of them.
			codes = nil
		}
		result.Failed = append(result.Failed, types.DiagFailedTest{Name: name, Codes: codes})
	}
	result.Unnamed = min(result.Unnamed, types.MaxDiagUnnamed)
	return types.FormatDiagResult(result)
}

// The compact stock reading can discard unknown warning codes. The retry
// must account for each failed row. A summary can repeat that row's failure
// without listing its warnings a second time.
func retryWarningsOK(status string, warnings []diagJSONWarning, failedRow bool) bool {
	if diagStatus(status) != "fail" {
		return len(warnings) == 0
	}
	if len(warnings) == 0 {
		return failedRow
	}
	for _, w := range warnings {
		if w.ErrorID == nil || *w.ErrorID != 29 {
			return false
		}
	}
	return true
}

func appendCodes(codes []int, warnings []diagJSONWarning) []int {
	for _, w := range warnings {
		if w.ErrorID != nil && *w.ErrorID >= 0 && *w.ErrorID <= types.MaxDiagErrorCode {
			codes = append(codes, *w.ErrorID)
		}
	}
	return codes
}

// diagStatus folds a status to lower case with "_" for its spaces, so
// "Not Run" reads as "not_run".
func diagStatus(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), " ", "_")
}

// diagTestName folds a test name to the header's grammar: lower case, with
// every run of other characters as one "_". DCGM 4 names are already in it;
// DCGM 3 names such as "GPU Memory" become "gpu_memory".
func diagTestName(s string) string {
	var b strings.Builder
	under := false
	for _, c := range strings.ToLower(strings.TrimSpace(s)) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			b.WriteRune(c)
			under = false
		} else if !under && b.Len() > 0 {
			b.WriteByte('_')
			under = true
		}
	}
	return strings.TrimSuffix(b.String(), "_")
}

// diagReading is what the agent reports of a diagnostic's output: the
// result readDiagResult read, or why none was read. The reason is one of a
// closed set and nothing of the output travels with it. No JSON output is
// the reason only when the client answered its help without --json; a help
// that failed, printed nothing or did not answer gives unreadable.
func diagReading(useJSON, helpRead bool, out []byte) string {
	reason := types.DiagUnreadUnreadable
	switch {
	case useJSON:
		if diag := readDiagResult(out, false); diag != "" {
			return diag
		}
		if len(bytes.TrimSpace(out)) == 0 {
			reason = types.DiagUnreadEmpty
		}
	case helpRead:
		reason = types.DiagUnreadNoJSON
	}
	return types.FormatDiagResult(types.DiagResult{Unread: reason})
}

// quickTableFailure reads only named global Fail rows from a complete
// dcgmi text table. Device rows, warnings and group headings cannot name
// a failed test. Text never establishes a pass or a retryable error code.
func quickTableFailure(out []byte) string {
	if len(out) > maxDiagJSONBytes {
		return ""
	}
	const border = "+---------------------------+------------------------------------------------+"
	inside, done := false, false
	seen := make(map[string]bool)
	var failed []string
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSpace(line)
		if inside && line == border {
			inside, done = false, true
			continue
		}
		if !strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|") || strings.Count(line, "|") != 3 {
			continue
		}
		name, status, _ := strings.Cut(line[1:len(line)-1], "|")
		name, status = strings.TrimSpace(name), strings.TrimSpace(status)
		if name == "Diagnostic" && status == "Result" {
			if inside || done {
				return ""
			}
			inside = true
			continue
		}
		if !inside || !types.KnownDiagTestName(name) {
			continue
		}
		if seen[name] {
			return ""
		}
		seen[name] = true
		if status == "Fail" {
			failed = append(failed, name)
		}
	}
	if !done || len(failed) == 0 {
		return ""
	}
	slices.Sort(failed)
	var result types.DiagResult
	for _, name := range failed {
		result.Failed = append(result.Failed, types.DiagFailedTest{Name: name})
	}
	return types.FormatDiagResult(result)
}
