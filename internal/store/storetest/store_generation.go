// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"strconv"
	"sync"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
)

// ReplaceSafetyState checks the conditional write of a safety state row: it
// is written only while the row holds what the caller read, and of callers
// on two handles replacing the same payload at once exactly one does. open
// returns two handles of one new, empty database.
func ReplaceSafetyState(t *testing.T, open func(t *testing.T) (*sqlcore.Core, *sqlcore.Core)) {
	ctx := context.Background()
	load := func(t *testing.T, c *sqlcore.Core) string {
		t.Helper()
		got, err := c.LoadSafetyState(ctx, "storetest")
		if err != nil {
			t.Fatal(err)
		}
		if got == nil {
			return "<none>"
		}
		return string(got)
	}

	t.Run("a missing row is created once", func(t *testing.T) {
		c, _ := open(t)
		if ok, err := c.ReplaceSafetyState(ctx, "storetest", []byte("1"), []byte("2")); err != nil || ok {
			t.Fatalf("replace of a missing row = %v, %v; want not written", ok, err)
		}
		if got := load(t, c); got != "<none>" {
			t.Fatalf("row %q after a refused replace", got)
		}
		if ok, err := c.ReplaceSafetyState(ctx, "storetest", nil, []byte("1")); err != nil || !ok {
			t.Fatalf("first create = %v, %v; want written", ok, err)
		}
		if ok, err := c.ReplaceSafetyState(ctx, "storetest", nil, []byte("9")); err != nil || ok {
			t.Fatalf("second create = %v, %v; want not written", ok, err)
		}
		if got := load(t, c); got != "1" {
			t.Fatalf("row %q, want 1", got)
		}
	})

	t.Run("only the payload read is replaced", func(t *testing.T) {
		c, _ := open(t)
		if err := c.SaveSafetyState(ctx, "storetest", []byte("3")); err != nil {
			t.Fatal(err)
		}
		if ok, err := c.ReplaceSafetyState(ctx, "storetest", []byte("2"), []byte("4")); err != nil || ok {
			t.Fatalf("replace of a changed row = %v, %v; want not written", ok, err)
		}
		if ok, err := c.ReplaceSafetyState(ctx, "storetest", []byte("3"), []byte("4")); err != nil || !ok {
			t.Fatalf("replace = %v, %v; want written", ok, err)
		}
		if got := load(t, c); got != "4" {
			t.Fatalf("row %q, want 4", got)
		}
	})

	t.Run("concurrent replaces on two handles: one wins", func(t *testing.T) {
		a, b := open(t)
		if err := a.SaveSafetyState(ctx, "storetest", []byte("0")); err != nil {
			t.Fatal(err)
		}
		const callers = 16
		won := make([]bool, callers)
		errs := make([]error, callers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range callers {
			c := a
			if i%2 == 1 {
				c = b
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				won[i], errs[i] = c.ReplaceSafetyState(ctx, "storetest", []byte("0"), []byte(strconv.Itoa(i+1)))
			}()
		}
		close(start)
		wg.Wait()
		winner := -1
		for i := range callers {
			if errs[i] != nil {
				t.Fatalf("caller %d: %v", i, errs[i])
			}
			if won[i] {
				if winner >= 0 {
					t.Fatalf("callers %d and %d both replaced the row", winner, i)
				}
				winner = i
			}
		}
		if winner < 0 {
			t.Fatal("no caller replaced the row")
		}
		if got := load(t, b); got != strconv.Itoa(winner+1) {
			t.Fatalf("row %q, want caller %d's", got, winner)
		}
	})
}
