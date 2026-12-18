// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
)

// CreateSafetyState checks the insert-if-absent write of a safety state row:
// the first payload stays, later ones get it back, and callers on two
// handles of one empty database racing for the first write all get the one
// that won. open returns two handles of one new, empty database.
func CreateSafetyState(t *testing.T, open func(t *testing.T) (*sqlcore.Core, *sqlcore.Core)) {
	ctx := context.Background()

	t.Run("the first payload stays", func(t *testing.T) {
		c, _ := open(t)
		got, err := c.CreateSafetyState(ctx, "storetest", []byte("first"))
		if err != nil || string(got) != "first" {
			t.Fatalf("first create = %q, %v; want first", got, err)
		}
		got, err = c.CreateSafetyState(ctx, "storetest", []byte("second"))
		if err != nil || string(got) != "first" {
			t.Fatalf("second create = %q, %v; want first", got, err)
		}
		if got, err := c.LoadSafetyState(ctx, "storetest"); err != nil || string(got) != "first" {
			t.Fatalf("load = %q, %v; want first", got, err)
		}
	})

	t.Run("a saved row is not replaced", func(t *testing.T) {
		c, _ := open(t)
		if err := c.SaveSafetyState(ctx, "storetest", []byte("saved")); err != nil {
			t.Fatal(err)
		}
		if got, err := c.CreateSafetyState(ctx, "storetest", []byte("created")); err != nil || string(got) != "saved" {
			t.Fatalf("create = %q, %v; want saved", got, err)
		}
	})

	t.Run("concurrent first writes on two handles agree", func(t *testing.T) {
		a, b := open(t)
		const callers = 16
		results := make([][]byte, callers)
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
				results[i], errs[i] = c.CreateSafetyState(ctx, "storetest", fmt.Appendf(nil, "caller-%d", i))
			}()
		}
		close(start)
		wg.Wait()
		for i := range callers {
			if errs[i] != nil {
				t.Fatalf("caller %d: %v", i, errs[i])
			}
			if !bytes.Equal(results[i], results[0]) {
				t.Fatalf("caller %d got %q, caller 0 got %q", i, results[i], results[0])
			}
		}
		if !bytes.HasPrefix(results[0], []byte("caller-")) {
			t.Fatalf("stored payload %q is none of the callers'", results[0])
		}
	})
}
