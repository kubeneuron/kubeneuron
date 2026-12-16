// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/cobra"
)

// healthCheckRun runs kubeneuronctl with args against a controller that
// answers every request with record, its stderr a terminal or not, and
// returns stdout and stderr.
func healthCheckRun(t *testing.T, record map[string]any, terminal bool, errOut io.Writer, args ...string) (string, error) {
	t.Helper()
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer server.Close()
	previous := stderrIsTerminal
	stderrIsTerminal = func(w io.Writer) bool { return terminal && w == errOut }
	defer func() { stderrIsTerminal = previous }()
	root := &cobra.Command{Use: "kubeneuronctl", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().String("server", server.URL, "")
	root.PersistentFlags().String("token", "test-token", "")
	root.PersistentFlags().String("token-file", "", "")
	root.AddCommand(cmdHealthCheck())
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(errOut)
	root.SetArgs(args)
	err = root.Execute()
	return out.String(), err
}

var (
	healthCheckRequest = []string{"health-check", "gpu-a", "--reason", "r", "--profile", "Quick"}
	healthCheckShow    = []string{"health-check", "show", "hc-1"}
)

// On a terminal, health-check and health-check show print one line after the
// record: the id and state and, when the record has one, its outcome. The
// outcome is printed as the record holds it; one that begins with the state
// is not preceded by the state again.
func TestHealthCheckLineSaysTheResult(t *testing.T) {
	const blocked = "Blocked: DryRunEnabled — Quick and Extended health checks do not run while the controller is in DryRun"
	for _, tc := range []struct {
		name    string
		args    []string
		state   string
		outcome string
		want    string
	}{
		{"passive completed", healthCheckRequest, "completed", "captured existing evidence without device work",
			"health check hc-1: completed — captured existing evidence without device work\n"},
		{"blocked", healthCheckRequest, "blocked", blocked, "health check hc-1: " + blocked + "\n"},
		{"blocked by another decision state", healthCheckRequest, "blocked", "Unknown: InventoryStale",
			"health check hc-1: blocked — Unknown: InventoryStale\n"},
		{"queued request", healthCheckRequest, "queued", "",
			"health check hc-1: queued; read the result with: kubeneuronctl health-check show hc-1\n"},
		{"failed request", healthCheckRequest, "failed", "diagnostic action could not be queued before dispatch",
			"health check hc-1: failed — diagnostic action could not be queued before dispatch\n"},
		{"queued show", healthCheckShow, "queued", "", "health check hc-1: queued\n"},
		{"failed show", healthCheckShow, "failed", "DCGM's memory test failed",
			"health check hc-1: failed — DCGM's memory test failed\n"},
		{"timed out show", healthCheckShow, "timed_out", "The controller issued this check but received no result before the deadline. See the agent's log on the node",
			"health check hc-1: timed_out — The controller issued this check but received no result before the deadline. See the agent's log on the node\n"},
		{"cancelled show", healthCheckShow, "cancelled", "cancelled by operator before agent claim",
			"health check hc-1: cancelled — cancelled by operator before agent claim\n"},
		{"completed show", healthCheckShow, "completed", "diagnostic completed; the DCGM tests that ran passed",
			"health check hc-1: completed — diagnostic completed; the DCGM tests that ran passed\n"},
		{"state alone", healthCheckShow, "completed", "", "health check hc-1: completed\n"},
		{"outcome is the state", healthCheckShow, "failed", "failed", "health check hc-1: failed — failed\n"},
		{"outcome begins with another word", healthCheckShow, "failed", "tailed: x", "health check hc-1: failed — tailed: x\n"},
		{"letter case beyond ASCII", healthCheckShow, "\u03c3", "\u03a3: x", "health check hc-1: \u03c3 — \u03a3: x\n"},
	} {
		record := map[string]any{"id": "hc-1", "node": "gpu-a", "state": tc.state, "outcome": tc.outcome}
		var errOut bytes.Buffer
		out, err := healthCheckRun(t, record, true, &errOut, tc.args...)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if errOut.String() != tc.want {
			t.Errorf("%s: stderr = %q, want %q", tc.name, errOut.String(), tc.want)
		}
		var errPlain bytes.Buffer
		plain, err := healthCheckRun(t, record, false, &errPlain, tc.args...)
		if err != nil {
			t.Fatalf("%s, not a terminal: %v", tc.name, err)
		}
		if out != plain {
			t.Errorf("%s: stdout on a terminal = %q, want %q as without one", tc.name, out, plain)
		}
		if errPlain.Len() != 0 {
			t.Errorf("%s: stderr when it is not a terminal = %q, want nothing", tc.name, errPlain.String())
		}
	}
}

// The command the line names carries --server when it was given.
func TestHealthCheckLineNamesTheServer(t *testing.T) {
	record := map[string]any{"id": "hc-1", "node": "gpu-a", "state": "queued"}
	body, _ := json.Marshal(record)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer server.Close()
	var errOut bytes.Buffer
	previous := stderrIsTerminal
	stderrIsTerminal = func(w io.Writer) bool { return w == &errOut }
	defer func() { stderrIsTerminal = previous }()
	root := &cobra.Command{Use: "kubeneuronctl", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().String("server", "http://127.0.0.1:8080", "")
	root.PersistentFlags().String("token", "test-token", "")
	root.PersistentFlags().String("token-file", "", "")
	root.AddCommand(cmdHealthCheck())
	root.SetOut(io.Discard)
	root.SetErr(&errOut)
	root.SetArgs(append([]string{"--server", server.URL}, healthCheckRequest...))
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	want := "health check hc-1: queued; read the result with: kubeneuronctl --server " + server.URL + " health-check show hc-1\n"
	if errOut.String() != want {
		t.Fatalf("stderr = %q, want %q", errOut.String(), want)
	}
}

// A field with a line break or another control character is not printed:
// without its outcome the line says the state, and without a printable id or
// state there is no line.
func TestHealthCheckLineLeavesOutWhatATerminalWouldNotShowAsItIs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		id     string
		state  string
		output string
		want   string
	}{
		{"line break", "hc-1", "blocked", "Blocked: DriverUnsupported — the agent reports NVIDIA driver 1\nforged line", "health check hc-1: blocked\n"},
		{"carriage return", "hc-1", "blocked", "Blocked: x\rforged", "health check hc-1: blocked\n"},
		{"escape", "hc-1", "blocked", "Blocked: \x1b[2Jx", "health check hc-1: blocked\n"},
		{"line separator", "hc-1", "blocked", "Blocked: x\u2028y", "health check hc-1: blocked\n"},
		{"bidirectional override", "hc-1", "failed", "a DCGM test \u202efailed", "health check hc-1: failed\n"},
		{"C1 control", "hc-1", "failed", "a DCGM test\u009bfailed", "health check hc-1: failed\n"},
		{"id", "hc-1\x1b[2J", "completed", "captured existing evidence without device work", ""},
		{"state", "hc-1", "completed\n", "captured existing evidence without device work", ""},
	} {
		record := map[string]any{"id": tc.id, "node": "gpu-a", "state": tc.state, "outcome": tc.output}
		for _, args := range [][]string{healthCheckRequest, healthCheckShow} {
			var errOut bytes.Buffer
			if _, err := healthCheckRun(t, record, true, &errOut, args...); err != nil {
				t.Fatalf("%s %v: %v", tc.name, args, err)
			}
			if errOut.String() != tc.want {
				t.Errorf("%s %v: stderr = %q, want %q", tc.name, args, errOut.String(), tc.want)
			}
		}
	}
	if oneLine("health check \xff") {
		t.Error("oneLine accepts a string that is not valid UTF-8")
	}
}

// A record whose state is empty or blank prints no line, with or without an
// outcome; the record on standard output and the exit code are as without a
// terminal.
func TestHealthCheckLineNeedsAState(t *testing.T) {
	for _, tc := range []struct{ name, state, outcome string }{
		{"empty", "", ""},
		{"empty with an outcome", "", "DCGM's memory test failed"},
		{"blank", "  ", ""},
		{"blank with an outcome", " ", "captured existing evidence without device work"},
	} {
		record := map[string]any{"id": "hc-1", "node": "gpu-a", "state": tc.state, "outcome": tc.outcome}
		for _, args := range [][]string{healthCheckRequest, healthCheckShow} {
			var errOut, errPlain bytes.Buffer
			out, err := healthCheckRun(t, record, true, &errOut, args...)
			plain, errNoTerminal := healthCheckRun(t, record, false, &errPlain, args...)
			if err != nil || errNoTerminal != nil {
				t.Fatalf("%s %v: %v, %v", tc.name, args, err, errNoTerminal)
			}
			if errOut.Len() != 0 {
				t.Errorf("%s %v: stderr = %q, want nothing", tc.name, args, errOut.String())
			}
			if out == "" || out != plain {
				t.Errorf("%s %v: stdout on a terminal = %q, want %q as without one", tc.name, args, out, plain)
			}
		}
	}
}

// The --device-id note stays unconditional and first; the line follows it
// only on a terminal.
func TestHealthCheckLineFollowsTheDeviceIDNote(t *testing.T) {
	record := map[string]any{"id": "hc-1", "node": "gpu-a", "device_id": "GPU-a", "state": "queued"}
	args := append(append([]string{}, healthCheckRequest...), "--device-id", "GPU-a")
	const note = "--device-id is recorded with the run; the diagnostic runs on the whole node\n"
	var errOut bytes.Buffer
	if _, err := healthCheckRun(t, record, true, &errOut, args...); err != nil {
		t.Fatal(err)
	}
	if want := note + "health check hc-1: queued; read the result with: kubeneuronctl health-check show hc-1\n"; errOut.String() != want {
		t.Errorf("terminal: stderr = %q, want %q", errOut.String(), want)
	}
	var errPlain bytes.Buffer
	if _, err := healthCheckRun(t, record, false, &errPlain, args...); err != nil {
		t.Fatal(err)
	}
	if errPlain.String() != note {
		t.Errorf("not a terminal: stderr = %q, want %q", errPlain.String(), note)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

// A line that cannot be written does not change the exit code.
func TestHealthCheckLineWriteErrorKeepsTheExitCode(t *testing.T) {
	record := map[string]any{"id": "hc-1", "node": "gpu-a", "state": "blocked", "outcome": "Blocked: DryRunEnabled"}
	var errOut failingWriter
	for _, args := range [][]string{healthCheckRequest, healthCheckShow} {
		if _, err := healthCheckRun(t, record, true, errOut, args...); err != nil {
			t.Errorf("%v: %v, want no error", args, err)
		}
	}
}

// A timed-out run with a late result gets a second line with that result
// and the time it was received, in UTC to the second; the line keeps saying
// that the check stays timed_out. A late result on a run in another state,
// one without a printable state, or no late result prints no second line.
func TestHealthCheckLineSaysALateResult(t *testing.T) {
	const timedOut = "health check hc-1: timed_out — no result before the deadline\n"
	late := func(state, outcome string) map[string]any {
		return map[string]any{"state": state, "outcome": outcome, "received_at": "2026-09-05T14:00:01.5+02:00"}
	}
	for _, tc := range []struct {
		name  string
		state string
		late  map[string]any
		want  string
	}{
		{"completed", "timed_out", late("completed", "diagnostic completed; the DCGM tests that ran passed"), timedOut +
			"LATE RESULT: completed — diagnostic completed; the DCGM tests that ran passed (received 2026-09-05T12:00:01Z); the check itself stays timed_out\n"},
		{"failed", "timed_out", late("failed", "DCGM's memory test failed"), timedOut +
			"LATE RESULT: failed — DCGM's memory test failed (received 2026-09-05T12:00:01Z); the check itself stays timed_out\n"},
		{"outcome with a line break", "timed_out", late("failed", "a\nb"), timedOut +
			"LATE RESULT: failed (received 2026-09-05T12:00:01Z); the check itself stays timed_out\n"},
		{"no outcome", "timed_out", late("failed", ""), timedOut +
			"LATE RESULT: failed (received 2026-09-05T12:00:01Z); the check itself stays timed_out\n"},
		{"state with a line break", "timed_out", late("fail\ned", "x"), timedOut},
		{"no state", "timed_out", late(" ", "x"), timedOut},
		{"no late result", "timed_out", nil, timedOut},
		{"another run state", "completed", late("failed", "x"), "health check hc-1: completed — no result before the deadline\n"},
	} {
		record := map[string]any{"id": "hc-1", "node": "gpu-a", "state": tc.state, "outcome": "no result before the deadline"}
		if tc.late != nil {
			record["late_result"] = tc.late
		}
		var errOut bytes.Buffer
		if _, err := healthCheckRun(t, record, true, &errOut, healthCheckShow...); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if errOut.String() != tc.want {
			t.Errorf("%s: stderr = %q, want %q", tc.name, errOut.String(), tc.want)
		}
		var errPlain bytes.Buffer
		if _, err := healthCheckRun(t, record, false, &errPlain, healthCheckShow...); err != nil || errPlain.Len() != 0 {
			t.Errorf("%s, not a terminal: stderr %q, %v", tc.name, errPlain.String(), err)
		}
	}
}
