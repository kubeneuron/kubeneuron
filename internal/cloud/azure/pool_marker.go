// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"fmt"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
)

var _ poolmarker.Reader = (*Provider)(nil)

// PoolMarkers reads the successor and replacing tags of the instance's agent
// pool; see poolmarker.Reader.
func (p *Provider) PoolMarkers(ctx context.Context, instanceID string) ([]poolmarker.Marker, error) {
	t, _, err := p.resolve(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	pl, err := p.api.Pool(ctx, t.pool)
	if err != nil {
		return nil, &mutation.Failure{Reason: fmt.Sprintf("azure: reading agent pool %s failed", t.pool), Cause: err}
	}
	return poolMarkers(t.pool, pl.Tags), nil
}

// poolMarkers lists the pool's successor tag, then its replacing tag, of
// those that parse: either keeps every other replacement out of the pool.
func poolMarkers(name string, tags map[string]string) []poolmarker.Marker {
	var out []poolmarker.Marker
	if op, count, err := parseSuccessorTag(tags); err == nil && op != "" {
		out = append(out, poolmarker.Marker{Pool: name, Tag: successorTag, Value: tags[successorTag], Successor: op, Count: count})
	}
	if machine, count, err := parseMarker(tags); err == nil && machine != "" {
		out = append(out, poolmarker.Marker{Pool: name, Tag: replacingTag, Value: tags[replacingTag], Machine: machine, Count: count})
	}
	return out
}

// markedPool refuses a replacement in a pool that carries the tag of another
// one: a successor tag, or the replacing tag of a machine other than
// machine. It is nil when there is none.
func markedPool(name string, tags map[string]string, machine string) *poolmarker.Refused {
	for _, m := range poolMarkers(name, tags) {
		switch {
		case m.Successor != "":
			return &poolmarker.Refused{Marker: m, Refusal: fmt.Sprintf("azure: agent pool %s is preparing a successor for another operation (tag %s); waiting, one replacement per pool at a time", name, m.Successor)}
		case !strings.EqualFold(m.Machine, machine):
			return &poolmarker.Refused{Marker: m, Refusal: fmt.Sprintf("azure: agent pool %s is replacing %s; waiting, one replacement per pool at a time", name, m.Machine)}
		}
	}
	return nil
}
