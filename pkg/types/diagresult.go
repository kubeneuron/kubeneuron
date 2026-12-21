// SPDX-License-Identifier: Apache-2.0

package types

import (
	"slices"
	"strconv"
	"strings"
)

// AgentDiagResultHeader carries what the agent read from a run_diag result:
// whether the DCGM diagnostic passed or failed, the names of the tests that
// failed and DCGM's error codes for each. It is a header for the same reason
// as AgentActionRefusalHeader: the result route strict-decodes its body, and
// an unknown header is ignored by every version in both directions.
//
// The value is the canonical form FormatDiagResult writes, for example
// "v1;result=fail;failed=memory,software:29" or
// "v1;result=fail;failed=pcie;unnamed=2". When the agent ran a diagnostic
// and could not read its result, the value says why, from a closed set:
// "v1;result=unread;reason=no-json". Nothing of dcgmi's message text
// travels in it.
const AgentDiagResultHeader = "X-KubeNeuron-Diag-Result"

// QuickPersistenceRetryParam opts a user-requested Quick action into a result
// the issuing controller understands, including during a rolling upgrade.
const QuickPersistenceRetryParam = "retry_without_persistence_requirement"

// Limits of a DiagResult. ParseDiagResult refuses a value beyond them, and
// the agent stays inside them.
const (
	MaxDiagResultBytes   = 1024
	MaxDiagFailedTests   = 16
	MaxDiagCodesPerTest  = 8
	MaxDiagTestNameBytes = 32
	MaxDiagErrorCode     = 9999
	MaxDiagUnnamed       = 999
)

// Why the agent could not read a diagnostic's result. The set is closed:
// a reader maps any other reason to DiagUnreadUnreadable and never repeats
// it.
const (
	// DiagUnreadNoJSON: the client's diag help does not list --json, so
	// the diagnostic ran without it.
	DiagUnreadNoJSON = "no-json"
	// DiagUnreadEmpty: the diagnostic printed nothing but white space.
	DiagUnreadEmpty = "empty"
	// DiagUnreadUnreadable: the output held no result the agent could
	// read.
	DiagUnreadUnreadable = "unreadable"
)

// DiagResult is the agent's reading of a DCGM diagnostic.
type DiagResult struct {
	// Runs counts diagnostic invocations for an opted-in Quick action.
	// Zero means the agent did not report a count.
	Runs int
	// Unread, when not empty, is why the agent could not read the result:
	// one of the DiagUnread reasons. Passed, Failed and Unnamed are then
	// empty.
	Unread string
	// Passed is true when at least one test passed and none failed or
	// warned. False means at least one test failed.
	Passed bool
	// Failed lists the failed tests by name, sorted. A name outside the
	// grammar of a test name is not listed: Unnamed records it.
	Failed []DiagFailedTest
	// Unnamed counts the failed tests whose names could not be carried:
	// outside the grammar, or beyond MaxDiagFailedTests.
	Unnamed int
}

// OnlyPersistenceModeFailure reports whether software failed with code 29 alone.
func (r DiagResult) OnlyPersistenceModeFailure() bool {
	return !r.Passed && r.Unread == "" && r.Unnamed == 0 && len(r.Failed) == 1 &&
		r.Failed[0].Name == "software" && slices.Equal(r.Failed[0].Codes, []int{29})
}

// DiagFailedTest is one failed test and DCGM's error codes for it.
type DiagFailedTest struct {
	Name string
	// Codes are DCGM's error codes (dcgmError_t) for the test, sorted and
	// distinct.
	Codes []int
}

// diagTestNames are the DCGM tests an outcome names, in DCGM's own spelling
// so that a user finds them in NVIDIA's documentation. A failed test outside
// the list is counted, not named: its name comes from the node.
var diagTestNames = map[string]bool{
	"context_create":   true,
	"diagnostic":       true,
	"eud":              true,
	"memory":           true,
	"memory_bandwidth": true,
	"nvbandwidth":      true,
	"pcie":             true,
	"pulse_test":       true,
	"software":         true,
	"targeted_power":   true,
	"targeted_stress":  true,
}

// KnownDiagTestName reports whether an outcome may show this name.
// The text table reader accepts only these exact names.
func KnownDiagTestName(name string) bool {
	return diagTestNames[name]
}

// ValidDiagTestName reports whether name may be carried as a test name:
// 1 to MaxDiagTestNameBytes bytes of [a-z0-9_].
func ValidDiagTestName(name string) bool {
	if name == "" || len(name) > MaxDiagTestNameBytes {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// FormatDiagResult writes r in the header's canonical form. It returns ""
// for a result that ParseDiagResult would refuse.
func FormatDiagResult(r DiagResult) string {
	suffix := ""
	switch r.Runs {
	case 0:
	case 1:
		suffix = ";runs=1"
	case 2:
		if !r.Passed && !r.OnlyPersistenceModeFailure() {
			return ""
		}
		suffix = ";runs=2"
	default:
		return ""
	}
	var b strings.Builder
	b.WriteString("v1;result=")
	if r.Unread != "" {
		switch {
		case r.Passed || len(r.Failed) > 0 || r.Unnamed != 0:
			return ""
		case r.Unread == DiagUnreadNoJSON, r.Unread == DiagUnreadEmpty, r.Unread == DiagUnreadUnreadable:
			return "v1;result=unread;reason=" + r.Unread + suffix
		default:
			return ""
		}
	}
	if r.Passed {
		if len(r.Failed) > 0 || r.Unnamed != 0 {
			return ""
		}
		b.WriteString("pass")
		return b.String() + suffix
	}
	b.WriteString("fail")
	if len(r.Failed) == 0 && r.Unnamed == 0 || len(r.Failed) > MaxDiagFailedTests ||
		r.Unnamed < 0 || r.Unnamed > MaxDiagUnnamed {
		return ""
	}
	if len(r.Failed) > 0 {
		b.WriteString(";failed=")
		for i, test := range r.Failed {
			if !ValidDiagTestName(test.Name) || len(test.Codes) > MaxDiagCodesPerTest ||
				i > 0 && r.Failed[i-1].Name >= test.Name {
				return ""
			}
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(test.Name)
			for j, code := range test.Codes {
				if code < 0 || code > MaxDiagErrorCode || j > 0 && test.Codes[j-1] >= code {
					return ""
				}
				if j == 0 {
					b.WriteByte(':')
				} else {
					b.WriteByte('+')
				}
				b.WriteString(strconv.Itoa(code))
			}
		}
	}
	if r.Unnamed > 0 {
		b.WriteString(";unnamed=" + strconv.Itoa(r.Unnamed))
	}
	if b.Len() > MaxDiagResultBytes {
		return ""
	}
	return b.String() + suffix
}

// ParseDiagResult reads a header value. Only the canonical form of a result
// within the limits is accepted; anything else, including a later version's
// value, reads as no result, so the outcome is what it was before the
// header existed. The one exception is the reason of an unread result: a
// reason outside the closed set reads as DiagUnreadUnreadable, so a later
// agent's new reason still says the result was not read.
func ParseDiagResult(value string) (DiagResult, bool) {
	if value == "" || len(value) > MaxDiagResultBytes+len(";runs=2") {
		return DiagResult{}, false
	}
	base := value
	var r DiagResult
	if pos := strings.LastIndex(value, ";runs="); pos >= 0 {
		switch value[pos:] {
		case ";runs=1":
			r.Runs = 1
		case ";runs=2":
			r.Runs = 2
		default:
			return DiagResult{}, false
		}
		base = value[:pos]
	}
	if len(base) > MaxDiagResultBytes {
		return DiagResult{}, false
	}
	parts := strings.Split(base, ";")
	if len(parts) < 2 || parts[0] != "v1" {
		return DiagResult{}, false
	}
	switch parts[1] {
	case "result=unread":
		if r.Runs == 2 || len(parts) != 3 || !strings.HasPrefix(parts[2], "reason=") {
			return DiagResult{}, false
		}
		switch reason := strings.TrimPrefix(parts[2], "reason="); reason {
		case DiagUnreadNoJSON, DiagUnreadEmpty, DiagUnreadUnreadable:
			r.Unread = reason
		default:
			r.Unread = DiagUnreadUnreadable
		}
		return r, true
	case "result=pass":
		if len(parts) != 2 {
			return DiagResult{}, false
		}
		r.Passed = true
	case "result=fail":
		rest := parts[2:]
		if len(rest) > 0 && strings.HasPrefix(rest[0], "failed=") {
			for _, item := range strings.Split(strings.TrimPrefix(rest[0], "failed="), ",") {
				name, codes, hasCodes := strings.Cut(item, ":")
				test := DiagFailedTest{Name: name}
				if hasCodes {
					for _, c := range strings.Split(codes, "+") {
						n, err := strconv.Atoi(c)
						if err != nil || strconv.Itoa(n) != c {
							return DiagResult{}, false
						}
						test.Codes = append(test.Codes, n)
					}
				}
				r.Failed = append(r.Failed, test)
			}
			rest = rest[1:]
		}
		if len(rest) == 1 && strings.HasPrefix(rest[0], "unnamed=") {
			n, err := strconv.Atoi(strings.TrimPrefix(rest[0], "unnamed="))
			if err != nil {
				return DiagResult{}, false
			}
			r.Unnamed = n
			rest = nil
		}
		if len(rest) != 0 {
			return DiagResult{}, false
		}
	default:
		return DiagResult{}, false
	}
	// Formatting checks every limit and the order; a value that does not
	// come back byte for byte is not canonical.
	if FormatDiagResult(r) != value {
		return DiagResult{}, false
	}
	return r, true
}
