// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"
	"strings"
	"sync"
)

// janitorGaps collects what a janitor pass could not read, and keeps it for
// the warning of the store retention that waits for a complete pass. Each
// failed read is logged where it happens, some of them only the first time,
// so that line may be long gone. The zero value is ready to use.
type janitorGaps struct {
	mu   sync.Mutex
	pass []janitorGap
	last string
}

type janitorGap struct{ what, why string }

// missed notes that the pass could not read what, and why. A pass that meets
// it more than once keeps the first reason.
func (g *janitorGaps) missed(what, why string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !slices.ContainsFunc(g.pass, func(gap janitorGap) bool { return gap.what == what }) {
		g.pass = append(g.pass, janitorGap{what, why})
	}
}

// passEnded publishes what the pass that ends missed, and starts the next one.
func (g *janitorGaps) passEnded() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.pass) == 0 {
		return
	}
	gaps := make([]string, 0, len(g.pass))
	for _, gap := range g.pass {
		gaps = append(gaps, gap.what+": "+gap.why)
	}
	g.last, g.pass = strings.Join(gaps, "; "), nil
}

func (g *janitorGaps) text() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last == "" {
		return "no janitor pass has ended yet"
	}
	return g.last
}

// JanitorGaps names what the last incomplete janitor pass could not read, and
// why. It explains why FirstJanitorPass is still open, and says nothing once
// that is closed.
func (c *Controller) JanitorGaps() string { return c.janitorGaps.text() }
