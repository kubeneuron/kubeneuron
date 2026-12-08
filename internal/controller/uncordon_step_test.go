// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// uncordonReleasePlatform answers ReleaseCordonOwners from its fields.
type uncordonReleasePlatform struct {
	basePlatform
	released  bool
	remaining int
	err       error
}

func (p *uncordonReleasePlatform) ReleaseCordonOwners(context.Context, string, []string) (bool, int, error) {
	return p.released, p.remaining, p.err
}

// The uncordon step fails when the platform could not release the cordon, and
// says "nothing to release" only when the platform reports nothing of this
// incident's on the node.
func TestUncordonStepFailsWhenTheReleaseFails(t *testing.T) {
	refused := errors.New("the cordon of node gpu-1 changed under every attempt to release it")
	for name, tc := range map[string]struct {
		platform   *uncordonReleasePlatform
		wantErr    bool
		wantOutput string
	}{
		"refused write": {platform: &uncordonReleasePlatform{err: refused}, wantErr: true},
		"released":      {platform: &uncordonReleasePlatform{released: true}, wantOutput: "uncordoned gpu-1"},
		"nothing held":  {platform: &uncordonReleasePlatform{}, wantOutput: "no cordon of this incident's left to release on gpu-1"},
	} {
		t.Run(name, func(t *testing.T) {
			c := &Controller{platform: tc.platform}
			inc := &types.Incident{ID: "inc-1"}
			res, err := c.uncordonForIncident(context.Background(), inc, "gpu-1", "kubeneuron: ecc-dbe (inc-1)")
			if tc.wantErr {
				if !errors.Is(err, refused) || res != nil {
					t.Fatalf("result=%v err=%v; a release the platform could not do must fail the step", res, err)
				}
				return
			}
			if err != nil || res == nil || !res.OK || res.Output != tc.wantOutput {
				t.Fatalf("result=%+v err=%v, want ok %q", res, err, tc.wantOutput)
			}
		})
	}
}
