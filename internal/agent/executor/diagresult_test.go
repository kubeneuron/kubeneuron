// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/diagredact"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// diag4 builds output in the layout of `dcgmi diag -j` from DCGM 4, with our
// own text and made-up IDs. Each test is "name=Status" or
// "name=Status:code+code".
func diag4(tests ...string) string {
	var b strings.Builder
	b.WriteString(`{"DCGM Diagnostic":{"test_categories":[{"category":"Example","tests":[`)
	for i, t := range tests {
		if i > 0 {
			b.WriteByte(',')
		}
		name, rest, _ := strings.Cut(t, "=")
		status, codes, _ := strings.Cut(rest, ":")
		b.WriteString(`{"name":"` + name + `","results":[{"entity_group":"GPU","entity_group_id":1,"entity_id":0,"status":"` + status + `","warnings":[`)
		if codes != "" {
			for j, c := range strings.Split(codes, "+") {
				if j > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`{"error_category":1,"error_id":` + c + `,"error_severity":1,"warning":"an example warning"}`)
			}
		}
		b.WriteString(`]}],"test_summary":{"status":"` + status + `"}}`)
	}
	b.WriteString(`]}]},"entity_groups":[{"entity_group":"GPU","entity_group_id":1,"entities":[{"entity_id":0,"serial_num":"0000000000000"}]}],"metadata":{"version":"4.5.2"}}`)
	return b.String()
}

func TestReadDiagResult(t *testing.T) {
	persistence := diag4("software=Fail:29", "memory=Pass")
	for _, tt := range []struct {
		name, out, want string
	}{
		{"persistence mode", persistence, "v1;result=fail;failed=software:29"},
		{"pass", diag4("software=Pass", "memory=Pass", "pcie=Skip", "eud=Not Run"), "v1;result=pass"},
		{"multiple failures sorted", diag4("software=Fail:29", "pcie=Fail:44+12", "memory=Fail"),
			"v1;result=fail;failed=memory,pcie:12+44,software:29"},
		{"repeated codes kept once", diag4("software=Fail:29+29"), "v1;result=fail;failed=software:29"},
		{"unknown name is carried", diag4("future_test=Fail:7"), "v1;result=fail;failed=future_test:7"},
		{"name outside the grammar", diag4("~~~=Fail:7"), "v1;result=fail;unnamed=1"},
		{"name too long", diag4(strings.Repeat("a", 33) + "=Fail"), "v1;result=fail;unnamed=1"},
		{"unnamed tests counted", diag4("~~~=Fail", "pcie=Fail", "+++=Fail"), "v1;result=fail;failed=pcie;unnamed=2"},
		{"code out of range dropped", diag4("software=Fail:10000"), "v1;result=fail;failed=software"},
		{"too many codes", diag4("software=Fail:1+2+3+4+5+6+7+8+9"), "v1;result=fail;failed=software"},
		{"fail beside a warning", diag4("software=Fail:29", "memory=Warn"), "v1;result=fail;failed=software:29"},
		{"warning only is unread", diag4("software=Pass", "memory=Warn"), ""},
		{"warning in a summary is unread", strings.Replace(diag4("software=Pass"), `"test_summary":{"status":"Pass"}`, `"test_summary":{"status":"Warn"}`, 1), ""},
		{"fail in a summary", strings.Replace(diag4("software=Pass", "memory=Pass"), `"test_summary":{"status":"Pass"}`, `"test_summary":{"status":"Fail"}`, 1), "v1;result=fail;failed=software"},
		{"all skipped is unread", diag4("software=Skip", "memory=Not Run"), ""},
		{"no tests is unread", diag4(), ""},
		{"line before the JSON", "Warning: an example line\n" + persistence, "v1;result=fail;failed=software:29"},
		{"text after the JSON", persistence + "\ncommand terminated with exit code 226\n", "v1;result=fail;failed=software:29"},
		{"table output", "+---+\n| Deployment | Pass |\n+---+\n", ""},
		{"truncated JSON", persistence[:len(persistence)/2], ""},
		{"empty", "", ""},
		{"unknown root member", strings.Replace(persistence, "DCGM Diagnostic", "Something Else", 1), ""},
		{"both root members", `{"DCGM Diagnostic":{},"DCGM GPU Diagnostic":{}}`, ""},
		{"wrong shape", `{"DCGM Diagnostic":{"test_categories":"software"}}`, ""},
		{"too large", persistence + strings.Repeat(" ", maxDiagJSONBytes), ""},
		{"DCGM 3 layout", `{"DCGM GPU Diagnostic":{"test_categories":[{"category":"Integration","tests":[` +
			`{"name":"PCIe","results":[{"gpu_ids":"0","status":"Pass"}]},` +
			`{"name":"GPU Memory","results":[{"gpu_ids":"0","status":"Fail","warnings":[{"error_id":12,"warning":"an example warning"}]}]}]}]},` +
			`"version":"3.3.9"}`, "v1;result=fail;failed=gpu_memory:12"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := readDiagResult([]byte(tt.out), false); got != tt.want {
				t.Fatalf("readDiagResult = %q, want %q", got, tt.want)
			}
			// Removing the serial numbers leaves the reading as it is.
			if got := readDiagResult(diagredact.Bytes([]byte(tt.out)), false); got != tt.want {
				t.Fatalf("readDiagResult after removal = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReadDiagResultCapsTheFailedTests(t *testing.T) {
	var tests []string
	for i := range types.MaxDiagFailedTests + 1 {
		tests = append(tests, "t"+strings.Repeat("x", i)+"=Fail")
	}
	got, ok := types.ParseDiagResult(readDiagResult([]byte(diag4(tests...)), false))
	if !ok || len(got.Failed) != types.MaxDiagFailedTests || got.Unnamed != 1 {
		t.Fatalf("result = %+v, %v; want %d tests and 1 unnamed", got, ok, types.MaxDiagFailedTests)
	}
}

// TestRunDiagReadsTheJSONResult runs a client whose help lists --json: the
// diagnostic gets -j, and the result is read from the whole output even when
// the captured output is cut.
func TestRunDiagReadsTheJSONResult(t *testing.T) {
	long := strings.Replace(diag4("software=Fail:29"), "an example warning", strings.Repeat("x", 2*maxCapturedOutput), 1)
	run := &scripted{
		outputs: []string{"Usage: dcgmi diag\n  -j, --json  Print the output in a json format\n", long},
		errs:    []error{nil, errors.New("exit status 226")},
	}
	e := newTestExecutor(t, "boot-1", run)
	e.DCGMClientPath = "/host/nvidia/bin/dcgmi"
	res, err := e.Execute(context.Background(), types.Action{ID: "d1", Type: types.ActionRunDiag})
	if err == nil || res.OK {
		t.Fatalf("diag = %+v, %v; want a failure", res, err)
	}
	if want := []string{"/host/nvidia/bin/dcgmi diag --help", "/host/nvidia/bin/dcgmi diag -r 1 -j"}; strings.Join(run.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %q, want %q", run.calls, want)
	}
	if res.Diag != "v1;result=fail;failed=software:29" {
		t.Fatalf("diag result = %q", res.Diag)
	}
	if len(res.Output) >= len(long) {
		t.Fatalf("output was not cut: %d bytes", len(res.Output))
	}
}

// diagSerial is a made-up GPU serial number.
const diagSerial = "GPU-SERIAL-KNTEST-0042"

// TestRunDiagRemovesTheSerialNumbers: the output the result keeps names no
// serial, with or without -j, and the reading comes from DCGM's own bytes.
func TestRunDiagRemovesTheSerialNumbers(t *testing.T) {
	withSerial := strings.Replace(diag4("software=Fail:29"), "0000000000000", diagSerial, 1)
	withSerial = strings.Replace(withSerial, "an example warning", "an example warning for "+diagSerial, 1)
	for _, tt := range []struct {
		name, help, out, diag string
	}{
		{"json", "  -j, --json  Print the output in a json format\n", withSerial, "v1;result=fail;failed=software:29"},
		{"json cut short", "  -j, --json  Print the output in a json format\n", withSerial[:len(withSerial)-30], "v1;result=unread;reason=unreadable"},
		{"text", "Usage: dcgmi diag\n", "| GPU Device Serials | " + diagSerial + " |\n| Deployment | Fail |\n", "v1;result=unread;reason=no-json"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run := &scripted{outputs: []string{tt.help, tt.out}, errs: []error{nil, errors.New("exit status 226")}}
			e := newTestExecutor(t, "boot-1", run)
			res, _ := e.Execute(context.Background(), types.Action{ID: "d1", Type: types.ActionRunDiag})
			if res.Diag != tt.diag {
				t.Fatalf("diag result = %q, want %q", res.Diag, tt.diag)
			}
			for what, text := range map[string]string{"output": res.Output, "error": res.Error} {
				if strings.Contains(text, diagSerial) {
					t.Fatalf("the serial number is in the result's %s: %q", what, text)
				}
			}
			if !strings.Contains(res.Output, diagredact.Removed) {
				t.Fatalf("output = %q; want the serial marked removed", res.Output)
			}
		})
	}
}

// TestRunDiagReportsWhyNoResultWasRead: with -j, an output with nothing in
// it reads as empty and any other output without a result as unreadable,
// whatever the exit status; a readable failure is read as before.
func TestRunDiagReportsWhyNoResultWasRead(t *testing.T) {
	const help = "Usage: dcgmi diag\n  -j, --json  Print the output in a json format\n"
	for _, tt := range []struct {
		name, out string
		err       error
		diag      string
	}{
		{"empty", "", errors.New("exit status 226"), "v1;result=unread;reason=empty"},
		{"white space", " \n\t\n", errors.New("exit status 226"), "v1;result=unread;reason=empty"},
		{"truncated json", diag4("software=Fail:29")[:40], errors.New("exit status 226"), "v1;result=unread;reason=unreadable"},
		{"prose", "Error: not supported\n", errors.New("exit status 226"), "v1;result=unread;reason=unreadable"},
		{"empty, exit 0", "", nil, "v1;result=unread;reason=empty"},
		{"readable failure", diag4("software=Fail:29"), errors.New("exit status 226"), "v1;result=fail;failed=software:29"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run := &scripted{outputs: []string{help, tt.out}, errs: []error{nil, tt.err}}
			e := newTestExecutor(t, "boot-1", run)
			res, _ := e.Execute(context.Background(), types.Action{ID: "d1", Type: types.ActionRunDiag})
			if res.Diag != tt.diag {
				t.Fatalf("diag result = %q, want %q", res.Diag, tt.diag)
			}
			if res.OK != (tt.err == nil) {
				t.Fatalf("ok = %v; the exit status alone decides it", res.OK)
			}
		})
	}
}

// TestRunDiagWithoutJSONRunsTodaysCommand pins the older client: a help that
// does not list --json, or a help that fails, gives today's command and no
// result. Only a help that exited zero and printed something without --json
// says the client has no JSON output; any other help reads as unreadable.
func TestRunDiagWithoutJSONRunsTodaysCommand(t *testing.T) {
	for _, tt := range []struct {
		name   string
		help   string
		err    error
		reason string
	}{
		{"help without --json", "Usage: dcgmi diag\n  -r, --run  Run a diagnostic\n", nil, "no-json"},
		{"--json in another word", "Usage: dcgmi diag --jsonl\n", nil, "no-json"},
		{"help fails without output", "", errors.New("exit status 2"), "unreadable"},
		{"help fails without --json", "Usage: dcgmi diag\n", errors.New("exit status 2"), "unreadable"},
		{"help exits zero without output", " \n", nil, "unreadable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run := &scripted{
				outputs: []string{tt.help, diag4("software=Fail:29")},
				errs:    []error{tt.err, errors.New("exit status 226")},
			}
			e := newTestExecutor(t, "boot-1", run)
			res, _ := e.Execute(context.Background(), types.Action{ID: "d1", Type: types.ActionRunDiag})
			if len(run.calls) != 2 || run.calls[1] != "dcgmi diag -r 1" {
				t.Fatalf("calls = %q", run.calls)
			}
			if res.OK || res.Diag != "v1;result=unread;reason="+tt.reason {
				t.Fatalf("diag = %+v; want a failure read as %s", res, tt.reason)
			}
		})
	}
}

// TestRunDiagReadsTheHelpTextWhateverItsExitStatus: a client that prints a
// help listing --json and exits non-zero still gets -j.
func TestRunDiagReadsTheHelpTextWhateverItsExitStatus(t *testing.T) {
	run := &scripted{
		outputs: []string{"Usage: dcgmi diag\n  -j, --json  Print the output in a json format\n", diag4("software=Fail:29")},
		errs:    []error{errors.New("exit status 255"), errors.New("exit status 226")},
	}
	e := newTestExecutor(t, "boot-1", run)
	res, _ := e.Execute(context.Background(), types.Action{ID: "d1", Type: types.ActionRunDiag})
	if len(run.calls) != 2 || run.calls[1] != "dcgmi diag -r 1 -j" {
		t.Fatalf("calls = %q", run.calls)
	}
	if res.Diag != "v1;result=fail;failed=software:29" {
		t.Fatalf("diag result = %q", res.Diag)
	}
}

func FuzzReadDiagResult(f *testing.F) {
	f.Add([]byte(diag4("software=Fail:29", "memory=Pass")))
	f.Add([]byte(diag4("software=Pass")))
	f.Add([]byte("line\n" + diag4("a b=Fail:1+2", "c=Warn")))
	f.Add([]byte(`{"DCGM GPU Diagnostic":{"test_categories":[{"tests":[{"name":"x","results":[{"status":"Fail"}]}]}]}}`))
	f.Fuzz(func(t *testing.T, out []byte) {
		got := readDiagResult(out, false)
		if got == "" {
			return
		}
		// Whatever the agent sends, the controller accepts.
		if _, ok := types.ParseDiagResult(got); !ok {
			t.Fatalf("readDiagResult wrote %q, which does not parse", got)
		}
	})
}

func TestQuickPersistenceRetry(t *testing.T) {
	const help = "  -j, --json  Print JSON"
	const only = "v1;result=fail;failed=software:29"
	const pass = "v1;result=pass"
	const suffix = ";runs=2"
	stock := diag4("software=Fail:29", "memory=Pass")
	passed := diag4("software=Pass", "memory=Pass")
	stockErr := errors.New("exit status 226")
	rejected := errors.New("private retry error")
	for _, tc := range []struct {
		name, level, incident, opt, first, second string
		firstErr, secondErr                       error
		want                                      string
		runs                                      int
		ok                                        bool
	}{
		{"excluded", "1", "", "true", stock, passed, stockErr, nil, pass + suffix, 2, true},
		{"client rejected option", "1", "", "true", stock, "private retry response", stockErr, rejected, only + suffix, 2, false},
		{"unreadable retry", "1", "", "true", stock, "private retry response", stockErr, nil, only + suffix, 2, false},
		{"retry JSON failed with exit zero", "1", "", "true", stock, diag4("memory=Fail:3"), stockErr, nil, only + suffix, 2, false},
		{"nonzero retry despite pass", "1", "", "true", stock, passed, stockErr, rejected, only + suffix, 2, false},
		{"stock pass", "1", "", "true", passed, "", nil, nil, pass + ";runs=1", 1, true},
		{"two failed tests", "1", "", "true", diag4("software=Fail:29", "memory=Fail:3"), "", stockErr, nil, "v1;result=fail;failed=memory:3,software:29" + ";runs=1", 1, false},
		{"trailing unread result", "1", "", "true", stock + "\n{}", "", stockErr, nil, only + ";runs=1", 1, false},
		{"trailing unread retry", "1", "", "true", stock, passed + "\n{}", stockErr, nil, only + suffix, 2, false},
		{"test missing results", "1", "", "true", strings.Replace(stock, `"tests":[`, `"tests":[{"name":"other"},`, 1), "", stockErr, nil, only + ";runs=1", 1, false},
		{"unknown status alongside failure", "1", "", "true", diag4("software=Fail:29", "memory=Warn"), "", stockErr, nil, only + ";runs=1", 1, false},
		{"dropped unknown code", "1", "", "true", diag4("software=Fail:29+10000"), "", stockErr, nil, only + ";runs=1", 1, false},
		{"uncoded failed GPU", "1", "", "true", diag4("software=Fail:29", "software=Fail"), "", stockErr, nil, only + ";runs=1", 1, false},
		{"stock unread", "1", "", "true", "not JSON", "", stockErr, nil, "v1;result=unread;reason=unreadable" + ";runs=1", 1, false},
		{"extended", "2", "", "true", stock, "", stockErr, nil, only, 1, false},
		{"playbook", "1", "incident", "true", stock, "", stockErr, nil, only, 1, false},
		{"older controller stock pass", "1", "", "", passed, "", nil, nil, pass, 1, true},
		{"older controller software failure", "1", "", "", stock, "", stockErr, nil, only, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &scripted{outputs: []string{help, tc.first, tc.second}, errs: []error{nil, tc.firstErr, tc.secondErr}}
			e := newTestExecutor(t, "boot-1", run)
			e.DCGMEndpoint = "engine:5555"
			a := types.Action{ID: "quick", IncidentID: tc.incident, Type: types.ActionRunDiag, Params: map[string]string{"diag_level": tc.level, "health_check_id": "quick"}}
			if tc.opt != "" {
				a.Params[types.QuickPersistenceRetryParam] = tc.opt
			}
			res, _ := e.Execute(context.Background(), a)
			if res.OK != tc.ok || res.Diag != tc.want || len(run.calls) != tc.runs+1 {
				t.Fatalf("result %+v, calls %v", res, run.calls)
			}
			if tc.runs == 2 && run.calls[2] != run.calls[1]+" -p software.require_persistence_mode=false" {
				t.Fatal(run.calls)
			}
			if strings.Contains(res.Output, "0000000000000") || strings.Contains(res.Output+res.Error, "private retry") {
				t.Fatal("serial or rejected retry output retained")
			}
			if tc.runs == 2 && !tc.ok && (res.Error != "dcgmi diag -r 1: exit status 226" || !strings.Contains(res.Output, "example warning")) {
				t.Fatalf("lost original failure: %+v", res)
			}
			_, _ = e.Execute(context.Background(), a)
			if len(run.calls) != tc.runs+1 {
				t.Fatal("replay invoked dcgmi")
			}
		})
	}
}

// The Deployment heading names a group. Only the named global row
// identifies a failed test, even if a warning names a GPU or a setting.
func TestQuickTableFailure(t *testing.T) {
	const header = "+---------------------------+------------------------------------------------+\n" +
		"| Diagnostic                | Result                                         |\n" +
		"|-----  Deployment  --------+------------------------------------------------|\n"
	const footer = "+---------------------------+------------------------------------------------+\n"
	const row = "| software                  | Fail                                           |\n"
	const table = header + row + "|                           | GPU0: Fail                                     |\n" +
		"| Warning: GPU0             | private text about persistence mode            |\n" + footer
	const unread = "v1;result=unread;reason=no-json"
	const once = ";runs=1"
	const failed = "v1;result=fail;failed=software"
	for _, tc := range []struct {
		name, out, want string
	}{
		{"named", table, failed + once},
		{"two tests", header + row + "| memory | Fail |\n" + footer, "v1;result=fail;failed=memory,software" + once},
		{"unknown", header + "| private123 | Fail |\n" + footer, unread + once},
		{"group", header + "| Deployment | Fail |\n" + footer, unread + once},
		{"warning", header + "| Warning | software Fail |\n" + footer, unread + once},
		{"prose", row, unread + once},
		{"truncated", header + row, unread + once},
		{"conflict", header + row + "| software | Pass |\n" + footer, unread + once},
		{"two reports", table + table, unread + once},
		{"oversize", strings.Repeat(" ", maxDiagJSONBytes) + table, unread + once},
		{"no failure", strings.ReplaceAll(table, "Fail", "Pass"), unread + once},
		{"exit zero", table, unread + once},
		{"playbook", table, unread},
		{"extended", table, unread},
		{"old controller", table, failed},
		{"json requested", table, "v1;result=unread;reason=unreadable" + once},
	} {
		t.Run(tc.name, func(t *testing.T) {
			help := "Usage: dcgmi diag"
			err := errors.New("exit status 226")
			a := types.Action{ID: "quick", Type: types.ActionRunDiag, Params: map[string]string{"health_check_id": "quick", "diag_level": "1", types.QuickPersistenceRetryParam: "true"}}
			switch tc.name {
			case "json requested":
				help += " --json"
			case "old controller":
				delete(a.Params, types.QuickPersistenceRetryParam)
			case "playbook":
				a.IncidentID = "incident"
			case "extended":
				a.Params["diag_level"] = "2"
			case "exit zero":
				err = nil
			}
			run := &scripted{outputs: []string{help, tc.out}, errs: []error{nil, err}}
			e := newTestExecutor(t, "boot-1", run)
			res, _ := e.Execute(context.Background(), a)
			if res.OK != (err == nil) || res.Diag != tc.want || len(run.calls) != 2 {
				t.Fatalf("OK=%v, reading %q, want %q, calls %v", res.OK, res.Diag, tc.want, run.calls)
			}
		})
	}
}
