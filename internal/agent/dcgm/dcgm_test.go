// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestProberVersionIsBoundedAndStrict(t *testing.T) {
	for name, tc := range map[string]struct {
		out     string
		err     error
		want    string
		wantErr bool
	}{
		"dcgmi version":       {out: "dcgmi version: 4.1.2\n", want: "dcgm-4.1.2"},
		"DCGM version":        {out: "NVIDIA DCGM v3.3.9\n", want: "dcgm-3.3.9"},
		"upper-case V":        {out: "NVIDIA DCGM V3.3.9\n", want: "dcgm-3.3.9"},
		"command failure":     {err: errors.New("not found"), wantErr: true},
		"unrecognized output": {out: "version latest\n", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := New("dcgmi")
			p.run = func(context.Context, string, ...string) ([]byte, error) {
				return []byte(tc.out), tc.err
			}
			got, err := p.Version(context.Background())
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("Version() = %q, %v; want %q, error=%t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestProberGPUCountRequiresDiscoveryEvidence(t *testing.T) {
	for name, tc := range map[string]struct {
		out     string
		err     error
		want    int
		wantErr bool
	}{
		"active GPUs":       {out: "8 GPUs found (Active).\n", want: 8},
		"singular GPU":      {out: "1 GPU found.\n", want: 1},
		"command failure":   {err: errors.New("host engine unavailable"), wantErr: true},
		"zero GPUs":         {out: "0 GPUs found.\n", wantErr: true},
		"unparsed response": {out: "discovery unavailable\n", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := New("dcgmi")
			p.run = func(context.Context, string, ...string) ([]byte, error) {
				return []byte(tc.out), tc.err
			}
			got, err := p.GPUCount(context.Background())
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("GPUCount() = %d, %v; want %d, error=%t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// dcgmi rejects --host before the subcommand: it prints usage and exits
// zero-ish, which would look like a successful probe returning nothing.
// Measured against dcgmi 4.5 on a live node, so this ordering is a contract
// with the binary, not a style preference.
func TestDiscoveryPlacesHostAfterSubcommand(t *testing.T) {
	var got []string
	p := NewWithEndpoint("dcgmi", "nvidia-dcgm.gpu-operator.svc:5555")
	p.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		got = args
		return []byte("1 GPU found (Active).\n"), nil
	}
	if _, err := p.GPUCount(context.Background()); err != nil {
		t.Fatalf("GPUCount: %v", err)
	}
	want := []string{"discovery", "--host", "nvidia-dcgm.gpu-operator.svc:5555", "-l"}
	if len(got) != len(want) {
		t.Fatalf("args = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("args = %v, want %v", got, want)
		}
	}

	// Without an endpoint the probe stays local and carries no host flag.
	local := New("dcgmi")
	local.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		got = args
		return []byte("1 GPU found (Active).\n"), nil
	}
	if _, err := local.GPUCount(context.Background()); err != nil {
		t.Fatalf("local GPUCount: %v", err)
	}
	for _, arg := range got {
		if arg == "--host" {
			t.Fatalf("local probe carried --host: %v", got)
		}
	}
}

// A probe that fails keeps the first line of its output in its error, which
// the agent logs: a missing library is named there, not only an exit status.
func TestProbeErrorsKeepTheFirstOutputLine(t *testing.T) {
	const loader = "dcgmi: error while loading shared libraries: libdcgm.so.4: cannot open shared object file"
	exit := errors.New("exit status 127")
	for name, tc := range map[string]struct {
		out   string
		err   error
		probe func(*Prober) error
		want  string
	}{
		"version fails":        {out: loader + "\nsecond line\n", err: exit, want: loader},
		"discovery fails":      {out: loader + "\nsecond line\n", err: exit, want: loader, probe: discovery},
		"version unreadable":   {out: "version latest\nsecond line\n", want: "version latest"},
		"discovery unreadable": {out: "no devices\nsecond line\n", want: "no devices", probe: discovery},
	} {
		t.Run(name, func(t *testing.T) {
			p := New("dcgmi")
			p.run = func(context.Context, string, ...string) ([]byte, error) { return []byte(tc.out), tc.err }
			probe := tc.probe
			if probe == nil {
				probe = func(p *Prober) error { _, err := p.Version(context.Background()); return err }
			}
			err := probe(p)
			if err == nil || !strings.Contains(err.Error(), "(output: "+tc.want+")") || strings.Contains(err.Error(), "second line") {
				t.Fatalf("error %v, want the first output line %q and no other", err, tc.want)
			}
			if tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("error %v does not wrap %v", err, tc.err)
			}
		})
	}
	// A missing binary is still told apart from a failing one.
	p := New("dcgmi")
	p.run = func(context.Context, string, ...string) ([]byte, error) { return nil, fs.ErrNotExist }
	if _, err := p.Version(context.Background()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing binary: %v", err)
	}
}

func discovery(p *Prober) error {
	_, err := p.GPUCount(context.Background())
	return err
}

// discoveryTwoGPUs is `dcgmi discovery -l` in the layout of DCGM 4, with its
// GPU IDs in the reverse order of the UUIDs' names and a CPU table after the
// GPUs whose rows must not be read as GPUs.
const discoveryTwoGPUs = `2 GPUs found (Active).
+--------+----------------------------------------------------------------------+
| GPU ID | Device Information                                                   |
+--------+----------------------------------------------------------------------+
| 0      | Name: Tesla T4                                                       |
|        | PCI Bus ID: 00000000:00:1E.0                                         |
|        | Device UUID: GPU-bbbb-2222                                           |
+--------+----------------------------------------------------------------------+
| 1      | Name: Tesla T4                                                       |
|        | PCI Bus ID: 00000000:00:1F.0                                         |
|        | Device UUID: GPU-aaaa-1111                                           |
+--------+----------------------------------------------------------------------+
0 NvSwitches found.
+-----------+
| Switch ID |
+-----------+
+-----------+
1 CPUs found.
+--------+----------------------------------------------------------------------+
| CPU ID | Device Information                                                   |
+--------+----------------------------------------------------------------------+
| 2      | Device UUID: GPU-cccc-3333                                           |
+--------+----------------------------------------------------------------------+
`

// TestProberPersistenceModes reads the mode from DCGM's field 66 on the
// configured engine and names each GPU by the UUID discovery gives its ID,
// never by its row's position. Only 1 and 0 are a mode.
func TestProberPersistenceModes(t *testing.T) {
	ids := map[int]string{0: "GPU-bbbb-2222", 1: "GPU-aaaa-1111"}
	for name, tc := range map[string]struct {
		dmon    string
		dmonErr error
		want    map[string]bool
		wantErr bool
	}{
		"enabled and disabled": {
			dmon: "#Entity   PMMOD\nID\nGPU 1     1\nGPU 0     0\n",
			want: map[string]bool{"GPU-aaaa-1111": true, "GPU-bbbb-2222": false},
		},
		"the last readable sample counts": {
			dmon: "GPU 0     N/A\nGPU 1     0\nGPU 0     1\nGPU 1     1\nGPU 0     N/A\nGPU 1     N/A\n",
			want: map[string]bool{"GPU-aaaa-1111": true, "GPU-bbbb-2222": true},
		},
		"N/A and an unreadable value": {
			dmon: "#Entity   PMMOD\nGPU 0     N/A\nGPU 1     Enabled\nGPU 1     2\n",
			want: map[string]bool{},
		},
		"an ID discovery does not name": {
			dmon: "GPU 2     1\nGPU 0     1\n",
			want: map[string]bool{"GPU-bbbb-2222": true},
		},
		"failed dmon": {dmonErr: errors.New("host engine unavailable"), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := NewWithEndpoint("dcgmi", "10.0.1.7:5555")
			var calls []string
			p.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				calls = append(calls, strings.Join(args, " "))
				return []byte(tc.dmon), tc.dmonErr
			}
			got, err := p.PersistenceModes(context.Background(), ids)
			if (err != nil) != tc.wantErr || !tc.wantErr && !maps.Equal(got, tc.want) {
				t.Fatalf("PersistenceModes() = %v, %v; want %v, error=%t", got, err, tc.want, tc.wantErr)
			}
			if want := []string{"dmon --host 10.0.1.7:5555 -e 66 -c 3"}; !slices.Equal(calls, want) {
				t.Fatalf("calls = %q, want %q", calls, want)
			}
		})
	}
	var unset *Prober
	if _, err := unset.PersistenceModes(context.Background(), ids); err == nil {
		t.Fatal("PersistenceModes() of an unset prober = nil error")
	}
}

// Each call has its own bound, even under a caller with no deadline: a
// dcgmi that hangs is ended at probeTimeout and the call returns an error,
// so the agent reports no mode and sends its report.
func TestProberPersistenceCallsHaveTheirOwnBound(t *testing.T) {
	p := New("dcgmi")
	p.run = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		deadline, bounded := ctx.Deadline()
		if !bounded || time.Until(deadline) > probeTimeout {
			t.Errorf("%s: deadline %v (bounded %v), want within %v", args[0], deadline, bounded, probeTimeout)
		}
		// A hanging dcgmi, as exec ends it when the deadline passes.
		return nil, context.DeadlineExceeded
	}
	if _, _, err := p.DiscoverGPUs(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DiscoverGPUs() of a hanging dcgmi = %v, want a deadline error", err)
	}
	if _, err := p.PersistenceModes(context.Background(), map[int]string{0: "GPU-0001"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PersistenceModes() of a hanging dcgmi = %v, want a deadline error", err)
	}
}

func TestProberDiscoverGPUs(t *testing.T) {
	for name, tc := range map[string]struct {
		discovery string
		want      map[int]string
	}{
		"two GPUs, IDs not in UUID order": {discoveryTwoGPUs, map[int]string{0: "GPU-bbbb-2222", 1: "GPU-aaaa-1111"}},
		"a UUID under two IDs":            {strings.Replace(discoveryTwoGPUs, "GPU-aaaa-1111", "GPU-bbbb-2222", 1), map[int]string{}},
		"an ID with two UUIDs": {strings.Replace(discoveryTwoGPUs, "|        | Device UUID: GPU-aaaa-1111",
			"|        | Device UUID: GPU-aaaa-1111\n|        | Device UUID: GPU-cccc-3333", 1), map[int]string{0: "GPU-bbbb-2222"}},
		"discovery without UUIDs": {"1 GPU found.\n", map[int]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			p := NewWithEndpoint("dcgmi", "10.0.1.7:5555")
			var calls []string
			p.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				calls = append(calls, strings.Join(args, " "))
				return []byte(tc.discovery), nil
			}
			_, got, err := p.DiscoverGPUs(context.Background())
			if err != nil || !maps.Equal(got, tc.want) {
				t.Fatalf("DiscoverGPUs() = %v, %v; want %v", got, err, tc.want)
			}
			if want := []string{"discovery --host 10.0.1.7:5555 -l"}; !slices.Equal(calls, want) {
				t.Fatalf("calls = %q, want %q", calls, want)
			}
		})
	}
}

// The real output of an engine that sees the mode kept on and one that sees
// it off (DCGM 4.5, redacted), read together as the agent reads them.
func TestProberReadsRealPersistenceModeOutput(t *testing.T) {
	for name, tc := range map[string]struct {
		dmon string
		want bool
	}{
		"kept on by nvidia-persistenced": {realDmonPersistenceOn, true},
		"off":                            {realDmonPersistenceOff, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := New("dcgmi")
			p.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if args[0] == "discovery" {
					return []byte(realDiscoveryOneGPU), nil
				}
				return []byte(tc.dmon), nil
			}
			count, ids, err := p.DiscoverGPUs(context.Background())
			if err != nil || count != 1 {
				t.Fatalf("DiscoverGPUs() = %d, %v", count, err)
			}
			got, err := p.PersistenceModes(context.Background(), ids)
			if want := map[string]bool{"GPU-00000000-0000-0000-0000-000000000001": tc.want}; err != nil || !maps.Equal(got, want) {
				t.Fatalf("PersistenceModes() = %v, %v; want %v", got, err, want)
			}
		})
	}
}

const realDiscoveryOneGPU = `1 GPU found (Active).
+--------+----------------------------------------------------------------------+
| GPU ID | Device Information                                                   |
+--------+----------------------------------------------------------------------+
| 0      | Name: Tesla T4                                                       |
|        | PCI Bus ID: 00000000:00:00.0                                         |
|        | Device UUID: GPU-00000000-0000-0000-0000-000000000001                |
+--------+----------------------------------------------------------------------+
0 NvSwitches found.
+-----------+
| Switch ID |
+-----------+
+-----------+
0 ConnectX found.
+----------+
| ConnectX |
+----------+
+----------+
0 CPUs found.
+--------+----------------------------------------------------------------------+
| CPU ID | Device Information                                                   |
+--------+----------------------------------------------------------------------+
+--------+----------------------------------------------------------------------+
`

const realDmonPersistenceOn = "#Entity         PMMOD        \n" +
	"ID                           \n" +
	"GPU 0           1            \n" +
	"GPU 0           1            \n" +
	"GPU 0           1            \n"

const realDmonPersistenceOff = "#Entity         PMMOD        \n" +
	"ID                           \n" +
	"GPU 0           0            \n" +
	"GPU 0           0            \n" +
	"GPU 0           0            \n"
