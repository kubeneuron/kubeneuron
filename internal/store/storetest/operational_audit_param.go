// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"fmt"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// HasOperationalAudit checks that an event is found by its action and one
// exact parameter, behind any number of other events of its resource.
func HasOperationalAudit(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	c := open(t)
	ctx := context.Background()
	const kind, policy, action = types.ResourceRecoveryPolicy, "gpu-repair", "circuit-breaker-tripped"
	add := func(kind types.OperationalResourceKind, id, action string, params map[string]string) {
		t.Helper()
		if err := c.AppendOperationalAudit(ctx, &types.OperationalAuditEvent{
			Kind: kind, ResourceID: id, Actor: "system", Action: action, Params: params,
		}); err != nil {
			t.Fatal(err)
		}
	}
	revision := func(n int) string { return fmt.Sprintf("generation=%d enabled_at=2026-11-01T00:00:00Z", n) }
	const last = 1203
	for n := 1; n <= last; n++ {
		add(kind, policy, action, map[string]string{"revision": revision(n), "incident": "inc-1"})
	}
	add(kind, "other", action, map[string]string{"revision": revision(2001)})
	add(types.ResourceIncidentOperation, policy, action, map[string]string{"revision": revision(2002)})
	add(kind, policy, "changed", map[string]string{"revision": revision(2003)})
	add(kind, policy, action, map[string]string{"previous": revision(2004)})
	add(kind, policy, action, map[string]string{"incident": `"revision":"` + revision(2005) + `"`})
	add(kind, policy, action, map[string]string{"revision": revision(2006) + " later"})
	add(kind, policy, action, map[string]string{"revision": "before " + revision(2007)})
	add(kind, policy, action, map[string]string{"revision": `a "quoted" <value> & 100%_\`})
	add(kind, policy, action, nil)

	for _, tc := range []struct {
		name, value string
		want        bool
	}{
		{"the first event", revision(1), true},
		{"the one behind 200 others", revision(201), true},
		{"the one behind 1000 others", revision(1001), true},
		{"the last one", revision(last), true},
		{"no event", revision(last + 1), false},
		{"an event of another resource", revision(2001), false},
		{"an event of another kind", revision(2002), false},
		{"an event of another action", revision(2003), false},
		{"another parameter with the value", revision(2004), false},
		{"another parameter that quotes this one", revision(2005), false},
		{"a longer value that starts with it", revision(2006), false},
		{"a longer value that ends with it", revision(2007), false},
		{"a value with characters that JSON and LIKE treat apart", `a "quoted" <value> & 100%_\`, true},
		{"a pattern is no wildcard", "generation=%", false},
		{"an empty value", "", false},
	} {
		got, err := c.HasOperationalAudit(ctx, kind, policy, action, "revision", tc.value)
		if err != nil || got != tc.want {
			t.Errorf("%s: found = %v, err = %v, want %v", tc.name, got, err, tc.want)
		}
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := c.HasOperationalAudit(ended, kind, policy, action, "revision", revision(last)); err == nil || got {
		t.Errorf("a read that fails: found = %v, err = %v, want an error", got, err)
	}
}
