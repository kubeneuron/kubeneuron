// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"testing"
)

func TestTermFailureKeepsAnErrorOfALiveTerm(t *testing.T) {
	stops := 0
	term := newTermFailure(func() { stops++ })
	first, second := errors.New("reload runtime configuration"), errors.New("controller run")
	term.fail(context.Background(), first)
	term.fail(context.Background(), second)
	if err := term.err(); !errors.Is(err, first) {
		t.Fatalf("err = %v, want the first error of the term", err)
	}
	if stops != 2 {
		t.Fatalf("stop called %d times, want 2", stops)
	}
}

func TestTermFailureAfterTheLeaseIsLostExitsZero(t *testing.T) {
	stops := 0
	term := newTermFailure(func() { stops++ })
	lost, cancel := context.WithCancel(context.Background())
	cancel()
	// The run loop reports the cancelled term context as an error.
	term.fail(lost, errors.New("controller run: context canceled"))
	if err := term.err(); err != nil {
		t.Fatalf("err = %v after the Lease was lost, want nil (exit 0)", err)
	}
	if stops != 1 {
		t.Fatalf("stop called %d times, want 1", stops)
	}
}

func TestTermFailureWithoutErrorExitsZero(t *testing.T) {
	if err := newTermFailure(func() {}).err(); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
}
