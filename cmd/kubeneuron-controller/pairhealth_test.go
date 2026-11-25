// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/pair"
)

type healthFixture struct {
	h       *pairHealth
	clock   time.Time
	leader  netip.AddrPort
	known   bool
	leading bool
	fail    error
}

func newHealthFixture() *healthFixture {
	f := &healthFixture{clock: time.Unix(1_700_000_000, 0), leader: netip.MustParseAddrPort("10.0.0.5:9444"), known: true}
	f.h = &pairHealth{
		check:   func(context.Context, netip.AddrPort) error { return f.fail },
		leader:  func() (netip.AddrPort, bool) { return f.leader, f.known },
		leading: func() bool { return f.leading },
		now:     func() time.Time { return f.clock },
	}
	return f
}

// probeFor runs one check every pairCheckInterval for d.
func (f *healthFixture) probeFor(d time.Duration) {
	for end := f.clock.Add(d); !f.clock.After(end); f.clock = f.clock.Add(pairCheckInterval) {
		f.h.probe(context.Background())
	}
}

func TestStandbyStaysReadyWhileItReachesTheLeader(t *testing.T) {
	f := newHealthFixture()
	f.probeFor(5 * time.Minute)
	if err := f.h.err(); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestStandbyBecomesUnreadyAfterTheLimitAndRecovers(t *testing.T) {
	f := newHealthFixture()
	f.fail = errors.New("pair: dial leader: i/o timeout")
	f.probeFor(pairUnreadyAfter - pairCheckInterval)
	if err := f.h.err(); err != nil {
		t.Fatalf("unready before the limit: %v", err)
	}
	f.probeFor(pairCheckInterval)
	if err := f.h.err(); err == nil {
		t.Fatal("still ready after the checks failed for the limit")
	}
	f.fail = nil
	f.h.probe(context.Background())
	if err := f.h.err(); err != nil {
		t.Fatalf("not ready again after a passing check: %v", err)
	}
}

// One passing check restarts the count: only failures in a row count.
func TestStandbyCountsOnlyFailuresInARow(t *testing.T) {
	f := newHealthFixture()
	f.fail = errors.New("refused")
	f.probeFor(pairUnreadyAfter - pairCheckInterval)
	f.fail = nil
	f.h.probe(context.Background())
	f.fail = errors.New("refused")
	f.probeFor(pairUnreadyAfter - pairCheckInterval)
	if err := f.h.err(); err != nil {
		t.Fatalf("unready without failing for the limit in a row: %v", err)
	}
}

// A failover: the old leader stops answering, then its Lease expires and
// either a new leader appears or this replica leads. Neither may leave the
// replica unready.
func TestFailoverDoesNotMakeTheStandbyUnready(t *testing.T) {
	f := newHealthFixture()
	f.fail = errors.New("connection refused")
	f.probeFor(30 * time.Second)
	f.leader = netip.MustParseAddrPort("10.0.0.6:9444")
	f.probeFor(pairUnreadyAfter - pairCheckInterval)
	if err := f.h.err(); err != nil {
		t.Fatalf("unready after the leader changed: %v", err)
	}

	f = newHealthFixture()
	f.fail = errors.New("connection refused")
	f.probeFor(30 * time.Second)
	f.leading = true
	f.probeFor(time.Minute)
	if err := f.h.err(); err != nil {
		t.Fatalf("unready while leading: %v", err)
	}
}

func TestNoKnownLeaderDoesNotCountAgainstThePath(t *testing.T) {
	f := newHealthFixture()
	f.known = false
	f.fail = errors.New("never called")
	f.probeFor(5 * time.Minute)
	if err := f.h.err(); err != nil {
		t.Fatalf("err = %v", err)
	}
}

// The leader changes while the checks are failing: the count starts again,
// so the limit is measured against the new leader only.
func TestLeaderChangeRestartsTheCount(t *testing.T) {
	f := newHealthFixture()
	f.fail = errors.New("connection refused")
	f.probeFor(pairUnreadyAfter - pairCheckInterval)
	f.leader = netip.MustParseAddrPort("10.0.0.6:9444")
	f.probeFor(pairUnreadyAfter - pairCheckInterval)
	if err := f.h.err(); err != nil {
		t.Fatalf("unready before failing for the limit against the new leader: %v", err)
	}
	f.probeFor(pairCheckInterval)
	if err := f.h.err(); err == nil {
		t.Fatal("still ready after failing for the limit against the new leader")
	}
}

func TestCheckFailureNamesTheCause(t *testing.T) {
	for want, err := range map[string]error{
		"connection refused": fmt.Errorf("pair: dial leader: %w", syscall.ECONNREFUSED),
		"timeout":            fmt.Errorf("pair: no answer: %w", os.ErrDeadlineExceeded),
		"peer rejected":      fmt.Errorf("pair: refused: %w", pair.ErrRefusedByLeader),
		"TLS handshake":      fmt.Errorf("pair: TLS: %w: %w", pair.ErrTLS, errors.New("x509: unknown authority")),
	} {
		if got := checkFailure(err); !strings.HasPrefix(got, want) {
			t.Errorf("checkFailure(%v) = %q, want it to start with %q", err, got, want)
		}
	}
}
