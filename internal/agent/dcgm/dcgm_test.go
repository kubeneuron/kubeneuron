// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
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
