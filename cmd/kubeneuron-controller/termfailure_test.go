// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log/slog"
	"testing"
)

// statusAtOnce is the status with which a process ends when it may not wait
// for main.
func statusAtOnce(term *termFailure) int {
	status := -1
	term.exitAtOnce(slog.New(slog.DiscardHandler), func(code int) { status = code })
	return status
}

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
	// The error was read above, as main does. A process that ends at once
	// after that still reports it.
	if got := statusAtOnce(term); got != 1 {
		t.Fatalf("exit status = %d after a failed term, want 1", got)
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
	if got := statusAtOnce(term); got != 0 {
		t.Fatalf("exit status = %d after the Lease was lost, want 0", got)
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

func TestTermFailureOfAServer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"a server that failed", errors.New("agent mTLS server: listener closed"), 1},
		{"a server that was asked to stop", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stops := 0
			term := newTermFailure(func() { stops++ })
			term.serverEnded(context.Background(), tc.err)
			if stops != 1 {
				t.Fatalf("stop called %d times, want 1", stops)
			}
			if err := term.err(); !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if got := statusAtOnce(term); got != tc.status {
				t.Fatalf("exit status = %d, want %d", got, tc.status)
			}
		})
	}
}
