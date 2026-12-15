// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/agent/dcgm"
	"github.com/kubeneuron/kubeneuron/internal/agent/executor"
	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The test binary runs as the double when the agent's prober executes it.
func TestMain(m *testing.M) {
	if os.Getenv("KUBENEURON_TEST_DCGMI_AS_CLIENT") == "1" {
		main()
	}
	os.Exit(m.Run())
}

func calls(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The agent's own prober reads a version and a GPU count from the double,
// with --host after the subcommand, and the record shows both calls.
func TestAgentProberAttestsTheDouble(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBENEURON_TEST_DCGMI_DIR", dir)
	t.Setenv("KUBENEURON_TEST_DCGMI_AS_CLIENT", "1")
	prober := dcgm.NewWithEndpoint(os.Args[0], "127.0.0.1:5555")
	version, err := prober.Version(context.Background())
	if err != nil || version != "dcgm-"+Version {
		t.Fatalf("Version() = %q, %v; want dcgm-%s", version, err, Version)
	}
	count, err := prober.GPUCount(context.Background())
	if err != nil || count != 1 {
		t.Fatalf("GPUCount() = %d, %v; want 1", count, err)
	}
	if got, want := calls(t, dir), "--version\ndiscovery --host 127.0.0.1:5555 -l\n"; got != want {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}

// The agent's own prober reads the GPU's persistence mode from the double
// by the UUID the synthetic nvidia-smi gives, in each mode the double has.
func TestAgentProberReadsTheDoublesPersistenceMode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KUBENEURON_TEST_DCGMI_DIR", dir)
	t.Setenv("KUBENEURON_TEST_DCGMI_AS_CLIENT", "1")
	prober := dcgm.NewWithEndpoint(os.Args[0], "127.0.0.1:5555")
	for _, tc := range []struct {
		mode string
		want map[string]bool
	}{
		{"", map[string]bool{UUID: true}},
		{"pmoff", map[string]bool{UUID: false}},
		{"pmna", map[string]bool{}},
	} {
		if err := os.WriteFile(filepath.Join(dir, "mode"), []byte(tc.mode+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, ids, err := prober.DiscoverGPUs(context.Background())
		if err != nil {
			t.Fatalf("mode %q: DiscoverGPUs() error = %v", tc.mode, err)
		}
		modes, err := prober.PersistenceModes(context.Background(), ids)
		if err != nil || len(modes) != len(tc.want) || len(tc.want) == 1 && modes[UUID] != tc.want[UUID] {
			t.Fatalf("mode %q: PersistenceModes() = %v, %v; want %v", tc.mode, modes, err, tc.want)
		}
	}
	if got := calls(t, dir); strings.Count(got, "dmon --host 127.0.0.1:5555 -e 66 -c 3\n") != 3 {
		t.Fatalf("calls = %q, want three dmon calls with the endpoint", got)
	}
}

func TestDiagPassesUnlessAskedToFail(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if code := run(dir, []string{"diag", "--host", "127.0.0.1:5555", "-r", "1"}, &out, &out); code != 0 || !strings.Contains(out.String(), "level 1: Pass") {
		t.Fatalf("diag = %d %q, want 0 and a pass", code, out.String())
	}
	if err := os.WriteFile(filepath.Join(dir, "mode"), []byte("fail\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := run(dir, []string{"diag", "-r", "2"}, &out, &out); code != 1 || !strings.Contains(out.String(), "level 2: Fail") {
		t.Fatalf("diag in fail mode = %d %q, want 1 and a failure", code, out.String())
	}
	if got, want := calls(t, dir), "diag --host 127.0.0.1:5555 -r 1\ndiag -r 2\n"; got != want {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}

// In nojson mode the double is a client older than -j: it refuses -j.
func TestNoJSONModeRefusesJ(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mode"), []byte("nojson\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := run(dir, []string{"diag", "--help"}, &out, &out); code != 0 || strings.Contains(out.String(), "--json") {
		t.Fatalf("help = %d %q, want 0 and no --json", code, out.String())
	}
	out.Reset()
	if code := run(dir, []string{"diag", "-r", "1", "-j"}, &out, &out); code != 2 {
		t.Fatalf("diag -j = %d %q, want 2", code, out.String())
	}
}

// The agent's executor runs the double as it runs dcgmi, and reads the
// result each mode asks for.
func TestTheAgentReadsTheDoublesResult(t *testing.T) {
	for _, tt := range []struct {
		mode, diag, call string
		ok               bool
	}{
		{"", "v1;result=pass", "diag --host 127.0.0.1:5555 -r 1 -j", true},
		{"fail", "v1;result=fail;failed=memory:1", "diag --host 127.0.0.1:5555 -r 1 -j", false},
		{"persistence", "v1;result=fail;failed=software:29", "diag --host 127.0.0.1:5555 -r 1 -j", false},
		{"persistence fail", "v1;result=fail;failed=memory:1,software:29", "diag --host 127.0.0.1:5555 -r 1 -j", false},
		{"helpexit", "v1;result=pass", "diag --host 127.0.0.1:5555 -r 1 -j", true},
		{"helpexit persistence", "v1;result=fail;failed=software:29", "diag --host 127.0.0.1:5555 -r 1 -j", false},
		{"nojson", "v1;result=unread;reason=no-json", "diag --host 127.0.0.1:5555 -r 1", true},
		{"nojson fail", "v1;result=unread;reason=no-json", "diag --host 127.0.0.1:5555 -r 1", false},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("KUBENEURON_TEST_DCGMI_DIR", dir)
			t.Setenv("KUBENEURON_TEST_DCGMI_AS_CLIENT", "1")
			if err := os.WriteFile(filepath.Join(dir, "mode"), []byte(tt.mode+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			e := executor.New(&nvml.Fake{})
			e.DCGMClientPath, e.DCGMEndpoint = os.Args[0], "127.0.0.1:5555"
			res, _ := e.Execute(context.Background(), types.Action{ID: "d1", Type: types.ActionRunDiag})
			if res == nil || res.OK != tt.ok || res.Diag != tt.diag {
				t.Fatalf("result = %+v; want ok %v and diag %q", res, tt.ok, tt.diag)
			}
			if !strings.Contains(res.Output, "kubeneuron-test-dcgmi") {
				t.Fatalf("output %q does not name the double", res.Output)
			}
			if got, want := calls(t, dir), "diag --help\n"+tt.call+"\n"; got != want {
				t.Fatalf("calls = %q, want %q", got, want)
			}
		})
	}
}

func TestQuickWithPersistenceOff(t *testing.T) {
	const stock = "diag --host 127.0.0.1:5555 -r 1 -j"
	for _, tc := range []struct {
		mode    string
		reading string
		ok      bool
		retry   bool
	}{
		{"persistence pmoff", "v1;result=pass;runs=2", true, true},
		{"persistence pmoff rejectparam", "v1;result=fail;failed=software:29;runs=2", false, true},
		{"persistence pmoff fail", "v1;result=fail;failed=memory:1,software:29;runs=1", false, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("KUBENEURON_TEST_DCGMI_DIR", dir)
			t.Setenv("KUBENEURON_TEST_DCGMI_AS_CLIENT", "1")
			if err := os.WriteFile(filepath.Join(dir, "mode"), []byte(tc.mode), 0o644); err != nil {
				t.Fatal(err)
			}
			e := executor.New(&nvml.Fake{})
			e.DCGMClientPath, e.DCGMEndpoint = os.Args[0], "127.0.0.1:5555"
			a := types.Action{ID: "h1", Type: types.ActionRunDiag, Params: map[string]string{
				"health_check_id": "h1", "diag_level": "1", types.QuickPersistenceRetryParam: "true",
			}}
			res, _ := e.Execute(context.Background(), a)
			if res == nil || res.OK != tc.ok || res.Diag != tc.reading || strings.Contains(res.Output, Serial) {
				t.Fatalf("unexpected Quick result: %+v", res)
			}
			want := "diag --help\n" + stock + "\n"
			if tc.retry {
				want += stock + " -p software.require_persistence_mode=false\n"
			}
			if got := calls(t, dir); got != want {
				t.Fatalf("calls = %q, want %q", got, want)
			}
			prober := dcgm.NewWithEndpoint(os.Args[0], e.DCGMEndpoint)
			_, ids, err := prober.DiscoverGPUs(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			modes, err := prober.PersistenceModes(context.Background(), ids)
			enabled, reported := modes[UUID]
			if err != nil || !reported || enabled {
				t.Fatalf("after Quick: persistence modes %v, err %v", modes, err)
			}
		})
	}
}

// Forms the agent does not send are refused, and still recorded.
func TestOtherFormsAreRefusedAndRecorded(t *testing.T) {
	dir := t.TempDir()
	refused := [][]string{
		nil,
		{"--host", "127.0.0.1:5555", "discovery", "-l"},
		{"--version", "--host", "127.0.0.1:5555"},
		{"discovery"},
		{"diag", "-r", "1", "--host", "127.0.0.1:5555"},
		{"diag", "-r", "one"},
		{"diag", "--host", "", "-r", "1"},
		{"diag", "-j", "-r", "1"},
		{"diag", "--host", "127.0.0.1:5555", "--help"},
		{"dmon", "-e", "230", "-c", "3"},
		{"dmon", "-e", "66", "-c", "1"},
		{"--host", "127.0.0.1:5555", "dmon", "-e", "66", "-c", "3"},
	}
	for _, args := range refused {
		var out bytes.Buffer
		if code := run(dir, args, &out, &out); code != 2 {
			t.Errorf("run(%q) = %d %q, want 2", args, code, out.String())
		}
	}
	if got := strings.Count(calls(t, dir), "\n"); got != len(refused) {
		t.Fatalf("recorded %d calls, want %d", got, len(refused))
	}
}

func TestACallThatCannotBeRecordedFails(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(filepath.Join(blocker, "dir"), []string{"--version"}, &stdout, &stderr); code != 3 || stdout.Len() != 0 {
		t.Fatalf("run = %d, stdout %q; want 3 and no answer", code, stdout.String())
	}
}
