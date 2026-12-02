// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// dcgmVersion is the attested runtime version: "dcgm-" and a dotted number.
var dcgmVersion = regexp.MustCompile(`^dcgm-[0-9]+(\.[0-9]+){1,3}([-+][0-9A-Za-z.-]+)?$`)

// What dcgmi prints is outside our control. The version the probe attests is
// "dcgm-" and a dotted version that the output names; the GPU count is a
// positive number of GPUs that the output says were found.
func FuzzProberOutput(f *testing.F) {
	f.Add("dcgmi version: 4.1.2\n", "8 GPUs found (Active).\n")
	f.Add("NVIDIA DCGM v3.3.9\n", "1 GPU found.\n")
	f.Add("version latest\n", "0 GPUs found.\n")
	f.Add("", "discovery unavailable\n")
	f.Fuzz(func(t *testing.T, version, discovery string) {
		p := New("dcgmi")
		p.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] == "--version" {
				return []byte(version), nil
			}
			return []byte(discovery), nil
		}
		if got, err := p.Version(context.Background()); err == nil {
			if !dcgmVersion.MatchString(got) || !strings.Contains(strings.ToLower(version), strings.ToLower(strings.TrimPrefix(got, "dcgm-"))) {
				t.Fatalf("version %q from %q", got, version)
			}
		}
		if got, err := p.GPUCount(context.Background()); err == nil {
			if got <= 0 || !strings.Contains(discovery, strconv.Itoa(got)) {
				t.Fatalf("GPU count %d from %q", got, discovery)
			}
		}
	})
}
