// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// flakySink is a notification channel that delivers synchronously and
// refuses the first fail sends.
type flakySink struct {
	mu        sync.Mutex
	fail      int
	sends     int
	delivered int
}

func (s *flakySink) ChannelName() string { return "flaky" }

func (s *flakySink) Notify(_ context.Context, ev notify.NotifyEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev.Kind != notify.EventConfigNotLoaded {
		return nil
	}
	s.sends++
	if s.sends <= s.fail {
		return errors.New("flaky: endpoint returned HTTP 503")
	}
	s.delivered++
	return nil
}

func (s *flakySink) RequestApproval(context.Context, *types.Incident, string) error { return nil }

func (s *flakySink) counts() (sends, delivered int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sends, s.delivered
}

// withSink sends the controller's notices to the log and sink, as the binary
// sends them to the log and its channels.
func withSink(c *Controller, sink notify.Notifier) {
	c.notifier = notify.Multi{&notify.Log{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, sink}
}

// configFailure is one of the two failures a config_not_loaded notice is
// sent for: files that fail to load (also without leader election), and,
// with leader election, a failed write of the node pause set.
type configFailure struct {
	name string
	poll func(c *Controller, at time.Time)
	end  func(c *Controller)
}

var configFailures = []configFailure{
	{
		name: "files",
		poll: func(c *Controller, at time.Time) {
			c.ConfigReloadFailed(context.Background(), "digest-bad", false, at, true)
		},
		end: (*Controller).ConfigReloaded,
	},
	{
		name: "pause set",
		poll: func(c *Controller, at time.Time) {
			c.PauseSetWriteFailed(context.Background(), at)
		},
		end: (*Controller).PauseSetWriteEnded,
	},
}

// A notice that no channel accepted is sent again on a later poll while the
// failure lasts, at most once per redelivery pause, and not again once one
// send went through: one delivered notice per failure.
func TestConfigNoticeIsSentAgainUntilAChannelAcceptsIt(t *testing.T) {
	for _, f := range configFailures {
		t.Run(f.name, func(t *testing.T) {
			c, _, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
			sink := &flakySink{fail: 3}
			withSink(c, sink)
			start := time.Now()
			// The watcher polls every 15 s.
			at := func(poll int) time.Time { return start.Add(time.Duration(poll) * 15 * time.Second) }

			f.poll(c, at(0))
			f.poll(c, at(1))
			if sends, _ := sink.counts(); sends != 1 {
				t.Fatalf("%d sends after the failure repeated, want one", sends)
			}
			// The first pause is two minutes less a tenth at most: seven
			// polls fall inside it.
			for poll := 2; poll <= 8; poll++ {
				f.poll(c, at(poll))
			}
			if sends, _ := sink.counts(); sends != 1 {
				t.Fatalf("%d sends inside the first pause, want one", sends)
			}
			// Polls for an hour: the three refused sends and the one that went
			// through, then nothing.
			for poll := 9; poll <= 240; poll++ {
				f.poll(c, at(poll))
			}
			if sends, delivered := sink.counts(); sends != 4 || delivered != 1 {
				t.Fatalf("%d sends, %d delivered, want 4 sends and one delivered", sends, delivered)
			}
		})
	}
}

// When the failure ends before a send went through, nothing more is sent for
// it; a later failure, the same files failing again too, is told on its own
// from its second poll.
func TestConfigNoticeIsNotSentAfterTheFailureEnds(t *testing.T) {
	for _, f := range configFailures {
		t.Run(f.name, func(t *testing.T) {
			c, _, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
			sink := &flakySink{fail: 1}
			withSink(c, sink)
			start := time.Now()

			f.poll(c, start)
			f.poll(c, start.Add(15*time.Second))
			// The good polls that follow send nothing.
			for range 240 {
				f.end(c)
			}
			if sends, delivered := sink.counts(); sends != 1 || delivered != 0 {
				t.Fatalf("%d sends, %d delivered after the failure ended, want the one refused send", sends, delivered)
			}

			f.poll(c, start.Add(30*time.Second))
			if sends, _ := sink.counts(); sends != 1 {
				t.Fatalf("%d sends after one poll of a new failure, want none new", sends)
			}
			f.poll(c, start.Add(45*time.Second))
			if sends, delivered := sink.counts(); sends != 2 || delivered != 1 {
				t.Fatalf("%d sends, %d delivered, want the new failure told at once", sends, delivered)
			}
		})
	}
}

// A standby sends nothing, also while the notice was not accepted.
func TestConfigNoticeIsNotSentAgainByAStandby(t *testing.T) {
	c, _, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	sink := &flakySink{fail: 1}
	withSink(c, sink)
	start := time.Now()
	ctx := context.Background()

	c.ConfigReloadFailed(ctx, "digest-bad", false, start, true)
	c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(15*time.Second), true)
	for poll := 2; poll <= 240; poll++ {
		c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(time.Duration(poll)*15*time.Second), false)
	}
	if sends, _ := sink.counts(); sends != 1 {
		t.Fatalf("%d sends, want only the leader's", sends)
	}
}

// With only the log, its line is the notice: it is not sent again.
func TestConfigNoticeToTheLogAloneIsNotSentAgain(t *testing.T) {
	c, _, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	var lines int
	var mu sync.Mutex
	c.notifier = notify.Multi{&notify.Log{Logger: slog.New(countingHandler{mu: &mu, n: &lines})}}
	start := time.Now()
	for poll := 0; poll <= 240; poll++ {
		c.ConfigReloadFailed(context.Background(), "digest-bad", false, start.Add(time.Duration(poll)*15*time.Second), true)
	}
	mu.Lock()
	defer mu.Unlock()
	if lines != 1 {
		t.Fatalf("%d notice lines in the log, want one", lines)
	}
}

// countingHandler counts the log's notice lines.
type countingHandler struct {
	mu *sync.Mutex
	n  *int
}

func (h countingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h countingHandler) Handle(_ context.Context, r slog.Record) error {
	found := false
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "kind" && a.Value.String() == string(notify.EventConfigNotLoaded) {
			found = true
		}
		return !found
	})
	if found {
		h.mu.Lock()
		*h.n++
		h.mu.Unlock()
	}
	return nil
}

func (h countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h countingHandler) WithGroup(string) slog.Handler      { return h }

// heldSink is the inner channel of a delivery queue: it holds the first send
// until released and accepts it, and refuses every later one once the test
// ends.
type heldSink struct {
	got     chan string
	release chan struct{}
	done    chan struct{}
	mu      sync.Mutex
	calls   int
}

func (s *heldSink) Notify(_ context.Context, ev notify.NotifyEvent) error {
	s.mu.Lock()
	s.calls++
	first := s.calls == 1
	s.mu.Unlock()
	s.got <- ev.Message
	if first {
		<-s.release
		return nil
	}
	<-s.done
	return errors.New("held: test over")
}

func (s *heldSink) RequestApproval(context.Context, *types.Incident, string) error { return nil }

// A queued channel that accepts the notice of a failure that has ended does
// not count for the next failure: its notice is still sent until accepted.
func TestLateAcceptanceOfAnEndedFailureDoesNotCount(t *testing.T) {
	c, _, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	inner := &heldSink{got: make(chan string, 4), release: make(chan struct{}), done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	async := notify.NewAsync(inner, slog.New(slog.NewTextHandler(io.Discard, nil)))
	async.Channel = "queued"
	async.Start(ctx)
	t.Cleanup(func() { cancel(); close(inner.done) })
	probe := &flakySink{fail: 1 << 30}
	c.notifier = notify.Multi{&notify.Log{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, probe, async}
	start := time.Now()
	wait := func(what string) {
		t.Helper()
		select {
		case <-inner.got:
		case <-time.After(10 * time.Second):
			t.Fatalf("the queued channel never got %s", what)
		}
	}

	c.ConfigReloadFailed(ctx, "digest-bad", false, start, true)
	c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(15*time.Second), true)
	wait("the first notice")
	c.ConfigReloaded()
	c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(30*time.Second), true)
	c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(45*time.Second), true)
	// The queue accepts the first notice, then takes the second: by then the
	// acceptance of the first was reported.
	close(inner.release)
	wait("the second notice")

	c.ConfigReloadFailed(ctx, "digest-bad", false, start.Add(45*time.Second+3*time.Minute), true)
	if sends, _ := probe.counts(); sends != 3 {
		t.Fatalf("%d sends, want the new failure's notice sent again", sends)
	}
}

// A refused send is logged without the channel's URL, and that the notice is
// sent again is logged once.
func TestConfigNoticeFailuresAreLoggedRedacted(t *testing.T) {
	c, _, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	var out bytes.Buffer
	var mu sync.Mutex
	c.log = slog.New(slog.NewTextHandler(&lockedWriter{mu: &mu, w: &out}, nil))
	c.notifier = &urlSink{}
	start := time.Now()
	for poll := 0; poll <= 240; poll++ {
		c.ConfigReloadFailed(context.Background(), "digest-bad", false, start.Add(time.Duration(poll)*15*time.Second), true)
	}
	mu.Lock()
	logged := out.String()
	mu.Unlock()
	if strings.Contains(logged, "secret-path") {
		t.Fatalf("log carries the channel's URL:\n%s", logged)
	}
	if n := strings.Count(logged, "configuration-not-loaded notification failed"); n < 3 {
		t.Fatalf("%d refused sends logged, want one per send:\n%s", n, logged)
	}
	if n := strings.Count(logged, "sending it again until one does"); n != 1 {
		t.Fatalf("%d lines say the notice is sent again, want one:\n%s", n, logged)
	}
}

// urlSink refuses every send with the error net/http gives, which repeats
// the URL.
type urlSink struct{}

func (urlSink) Notify(context.Context, notify.NotifyEvent) error {
	return fmt.Errorf("slack: %w", &url.Error{Op: "Post", URL: "https://hooks.example.test/services/secret-path", Err: errors.New("connection refused")})
}

func (urlSink) RequestApproval(context.Context, *types.Incident, string) error { return nil }

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
