// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/internal/diagredact"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// actionSerial is a made-up GPU serial number.
const actionSerial = "KNTEST-SERIAL-0042"

// actionSerialOutput is command output in the layout of nvidia-smi -q, with
// the made-up serial named once by its key and once bare.
const actionSerialOutput = "==============NVSMI LOG==============\n" +
	"GPU 00000000:00:1E.0\n" +
	"    Serial Number                         : " + actionSerial + "\n" +
	"board " + actionSerial + " checked\n"

// Every action whose output is a command's own output loses the value on a
// line that names a serial, on success and on failure. An operator's script
// loses only that value; a tool's output also loses it where it appears
// bare.
func TestActionOutputKeepsNoSerialNumber(t *testing.T) {
	cases := []struct {
		name   string
		action types.Action
		script string
		err    error
		swept  bool
	}{
		{name: "run_script", action: types.Action{ID: "s1", Type: types.ActionRunScript, Params: map[string]string{"script": "inspect.sh"}}, script: "inspect.sh"},
		{name: "run_script failed", action: types.Action{ID: "s2", Type: types.ActionRunScript, Params: map[string]string{"script": "inspect.sh"}}, script: "inspect.sh", err: errors.New("exit status 1")},
		{name: "driver_reload", action: types.Action{ID: "s3", Type: types.ActionDriverReload}, script: "driver_reload.sh"},
		{name: "driver_reinstall", action: types.Action{ID: "s4", Type: types.ActionDriverReinstall}, script: "driver_reinstall.sh", err: errors.New("exit status 1")},
		{name: "collect_bundle failed", action: types.Action{ID: "s5", Type: types.ActionCollectBundle}, err: errors.New("exit status 1"), swept: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := destructiveExecutor(t, &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-0"}}})
			run := &scripted{output: actionSerialOutput, err: tc.err}
			e.run = run.run
			e.lookPath = func(name string) (string, error) { return name, nil }
			e.BundleDir = t.TempDir()
			e.ScriptsDir = t.TempDir()
			if tc.script != "" {
				if err := os.WriteFile(filepath.Join(e.ScriptsDir, tc.script), []byte("#!/bin/sh\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			res, err := e.Execute(context.Background(), tc.action)
			if res == nil || len(run.calls) != 1 {
				t.Fatalf("Execute = %+v, %v; calls %v", res, err, run.calls)
			}
			if (err != nil) != (tc.err != nil) {
				t.Fatalf("Execute err = %v, want failure %v", err, tc.err != nil)
			}
			if !strings.Contains(res.Output, "Serial Number                         : "+diagredact.Removed) {
				t.Fatalf("output does not show the removal: %q", res.Output)
			}
			bare := "board " + diagredact.Removed + " checked"
			if !tc.swept {
				bare = "board " + actionSerial + " checked"
			}
			if !strings.Contains(res.Output, bare) {
				t.Fatalf("output does not hold %q: %q", bare, res.Output)
			}
			if err != nil && strings.Contains(err.Error(), actionSerial) {
				t.Fatalf("the returned error holds the serial number: %v", err)
			}
			if strings.Count(res.Output+res.Error, actionSerial) != strings.Count(bare, actionSerial) {
				t.Fatalf("the result holds the serial number: %+v", res)
			}
		})
	}
}

// The removal comes before the cut: a serial named by its key past the cut
// is still removed where it appears bare before it.
func TestActionOutputRemovesTheSerialBeforeTheCut(t *testing.T) {
	out := "board " + actionSerial + " checked\n" + strings.Repeat("x", maxCapturedOutput) + "\nSerial Number : " + actionSerial + "\n"
	got := capturedOutput(types.ActionCollectBundle, []byte(out))
	if !strings.HasSuffix(got, "[truncated]") || strings.Contains(got, actionSerial) {
		t.Fatalf("capturedOutput kept the serial number or did not cut: %q", got[:64])
	}
}

// idleErrDriver fails the idle check with an error that quotes a serial.
type idleErrDriver struct {
	*nvml.Fake
}

func (d idleErrDriver) EnsureIdle(context.Context, int) error {
	return fmt.Errorf("%w (output: Serial Number : %s)", nvml.ErrNotIdle, actionSerial)
}

// An action's error loses a serial number it quotes, and still says what
// it is: a busy GPU stays a not-idle refusal.
func TestActionErrorKeepsNoSerialNumber(t *testing.T) {
	e := New(idleErrDriver{&nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-0"}}}})
	res, err := e.Execute(context.Background(), types.Action{ID: "i1", Type: types.ActionIdleCheck, Params: map[string]string{"gpu_index": "0"}})
	if err == nil || res == nil {
		t.Fatalf("Execute = %+v, %v; want a failure", res, err)
	}
	if strings.Contains(err.Error(), actionSerial) || strings.Contains(res.Error, actionSerial) {
		t.Fatalf("the error holds the serial number: %v / %q", err, res.Error)
	}
	if !strings.Contains(res.Error, diagredact.Removed) || res.Error != err.Error() {
		t.Fatalf("result error = %q, returned %q", res.Error, err.Error())
	}
	if !errors.Is(err, nvml.ErrNotIdle) || res.Refusal != types.RefusalNotIdle {
		t.Fatalf("the cleaned error lost what it is: %v, refusal %q", err, res.Refusal)
	}
}

// An error with nothing to remove is returned as it is.
func TestRedactErrorKeepsACleanError(t *testing.T) {
	clean := errors.New("idle_check: exit status 1")
	if got := redactError(types.ActionRunDiag, clean); got != clean {
		t.Fatalf("redactError = %v, want the same error", got)
	}
}

// run_diag removes the serials itself, before its own reading; the pass
// every output gets after it changes nothing more.
func TestRunDiagOutputIsUnchangedByTheGenericPass(t *testing.T) {
	out := strings.Replace(diag4("software=Fail:29"), "0000000000000", actionSerial, 1)
	e := newTestExecutor(t, "boot-1", &scripted{outputs: []string{"  -j, --json  Print the output in a json format", out}, errs: []error{nil, errors.New("exit status 226")}})
	res, _ := e.Execute(context.Background(), types.Action{ID: "d1", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "1"}})
	if res == nil || res.Diag != "v1;result=fail;failed=software:29" ||
		strings.Contains(res.Output, actionSerial) || !strings.Contains(res.Output, `"serial_num":"`+diagredact.Removed+`"`) {
		t.Fatalf("run_diag result = %+v", res)
	}
	if again := diagredact.String(res.Output); again != res.Output {
		t.Fatalf("a second pass changed the output:\n%q\n%q", res.Output, again)
	}
	if again := diagredact.String(res.Error); again != res.Error {
		t.Fatalf("a second pass changed the error: %q", res.Error)
	}
}

// The controller reads a failed diagnostic's output and error for "not
// supported"; the removal leaves that text where it is not a serial's value.
func TestActionOutputKeepsTheTextTheControllerReads(t *testing.T) {
	got := capturedOutput(types.ActionRunDiag, []byte("Serial Number : "+actionSerial+"\nError: diagnostic not supported on this GPU\n"))
	if strings.Contains(got, actionSerial) || !strings.Contains(got, "Error: diagnostic not supported on this GPU") {
		t.Fatalf("capturedOutput = %q", got)
	}
}

// An operator's script output loses only the value on a line that names a
// serial: "enabled" after "Serial console:" is removed there and nowhere
// else. A tool's output loses it everywhere.
func TestScriptOutputKeepsWordsAKeyedLineHolds(t *testing.T) {
	out := []byte("Serial console: enabled\nPersistence mode: enabled\nECC: enabled\n")
	for _, action := range []types.ActionType{types.ActionRunScript, types.ActionDriverReload, types.ActionDriverReinstall} {
		got := capturedOutput(action, out)
		want := "Serial console: " + diagredact.Removed + "\nPersistence mode: enabled\nECC: enabled"
		if got != want {
			t.Fatalf("%s: capturedOutput = %q, want %q", action, got, want)
		}
		if err := redactError(action, errors.New(string(out))); strings.Count(err.Error(), "enabled") != 2 {
			t.Fatalf("%s: redactError = %q", action, err)
		}
	}
	if got := capturedOutput(types.ActionCollectBundle, out); strings.Contains(got, "enabled") {
		t.Fatalf("collect_bundle: capturedOutput = %q, want every %q removed", got, "enabled")
	}
}
