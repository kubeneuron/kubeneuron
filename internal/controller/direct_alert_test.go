// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type directAlertChannel struct {
	refuse             bool
	attempts, accepted int
}

func (*directAlertChannel) RequestApproval(context.Context, *types.Incident, string) error {
	return errors.New("unexpected approval")
}

func (ch *directAlertChannel) Notify(_ context.Context, ev notify.NotifyEvent) error {
	if ev.Kind == notify.EventOpened {
		return nil
	} // queue filler
	ch.attempts++
	if ch.refuse {
		return errors.New("HTTP 503")
	}
	ch.accepted++
	return nil
}

// The same condition is still present on the next visit. A queued attempt
// can be dropped or fail after Notify has already returned nil.
func TestDirectAlertAfterFailure(t *testing.T) {
	for _, site := range []string{"restore", "cordon", "unknown cordon", "unknown taint"} {
		for _, failure := range []string{"synchronous", "full", "503", "accepted"} {
			if failure == "synchronous" && site != "restore" {
				continue
			}
			t.Run(site+"/"+failure, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx := t.Context()
					p := &cordonTaintPlatform{unknownPlatform: &unknownPlatform{}, taints: newOwnedTaintPlatform()}
					inc := sharedCordonIncident("inc-old", types.ClassECCDBE)
					inc.State = types.StateNeedsHuman
					if site == "unknown cordon" {
						p.cordon(ctx, t, inc)
					}
					if site == "unknown taint" {
						p.taints.mark("node-a", "PreferNoSchedule")
					}
					c, _ := stackTestController(t, p)
					c.SetDegradedTaintPolicy(enabledTaint())
					visit := func() {
						switch site {
						case "restore":
							c.reportStuckRestore(ctx, "node-a")
						case "cordon":
							c.reportStuckCordon(ctx, "node-a", inc)
						case "unknown cordon":
							c.reconcileCordonedNodes(ctx)
						case "unknown taint":
							c.reconcileDegradedTaints(ctx)
						}
						synctest.Wait()
					}
					ch := &directAlertChannel{refuse: failure == "synchronous" || failure == "503"}
					workerCtx, stop := context.WithCancel(ctx)
					defer stop()
					worker := notify.NewAsync(ch, c.log)
					worker.Channel = "slack"
					c.notifier = worker
					want := 1
					switch failure {
					case "synchronous":
						c.notifier = ch
					case "full":
						want = 0
						for range 256 {
							if err := worker.Notify(ctx, notify.NotifyEvent{Kind: notify.EventOpened}); err != nil {
								t.Fatal(err)
							}
						}
					default:
						worker.Start(workerCtx)
						if failure == "503" {
							want = 4
						}
					}
					visit()
					if failure == "full" {
						worker.Start(workerCtx)
					}
					time.Sleep(time.Minute)
					synctest.Wait()
					if ch.attempts != want {
						t.Fatalf("before recovery: %d attempts, want %d", ch.attempts, want)
					}
					ch.refuse = false
					if site == "unknown cordon" || site == "unknown taint" {
						stop()
						synctest.Wait()
						c, _ = stackTestController(t, p) // same Node, fresh controller
						c.SetDegradedTaintPolicy(enabledTaint())
						next := notify.NewAsync(ch, c.log)
						next.Channel = "slack"
						c.notifier = next
						next.Start(ctx)
					}
					time.Sleep(time.Minute)
					visit()
					time.Sleep(2 * time.Minute)
					visit()
					if ch.accepted != 1 {
						t.Fatalf("after recovery: %d attempts, %d accepted, want one acceptance", ch.attempts, ch.accepted)
					}
				})
			})
		}
	}
}

// The caller has set the first delivery to fail. Reach the reporting
// threshold, revisit just before the minute, then at and after it.
func checkAlertRetry(t *testing.T, c *Controller, n *failingNotifier, threshold int, visit func()) {
	t.Helper()
	clock := &passClock{t: time.Now()}
	c.janitorTurns.now = clock.now
	for range threshold {
		visit()
	}
	clock.add(time.Minute - time.Nanosecond)
	visit()
	if n.fail != 0 || len(n.events) != 0 {
		t.Fatalf("before due: failures left %d, events %v", n.fail, n.kinds())
	}
	clock.add(time.Nanosecond)
	visit()
	if len(n.events) != 1 {
		t.Fatalf("at one minute: events %v", n.kinds())
	}
	clock.add(time.Minute)
	visit()
}

func TestDirectAlertCleared(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(map[bool]string{false: "queued", true: "backoff"}[started], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := stackTestController(t, &janitorPlatform{})
				ch := &directAlertChannel{refuse: started}
				a := notify.NewAsync(ch, c.log)
				c.notifier = a
				if started {
					a.Start(t.Context())
				}
				c.reportStuckRestore(t.Context(), "node-a")
				synctest.Wait()
				c.forgetStuckRestore("node-a")
				ch.refuse = false
				if !started {
					a.Start(t.Context())
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if ch.accepted != 0 {
					t.Fatal("alert sent after recovery")
				}
				c.reportStuckRestore(t.Context(), "node-a")
				synctest.Wait()
				if ch.accepted != 1 {
					t.Fatal("new failure was suppressed")
				}
			})
		})
	}
}

func TestDirectAlertRemovedSuccessor(t *testing.T) {
	c, _ := stackTestController(t, &janitorPlatform{})
	n := &failingNotifier{fail: 1}
	c.notifier = n
	inc := sharedCordonIncident("inc-old", types.ClassECCDBE)
	inc.Successor = &types.SuccessorRecord{Node: "node-b"}
	checkAlertRetry(t, c, n, 1, func() { c.reportRemovedSuccessorNode(t.Context(), "node-b", inc) })
	if len(n.events) != 1 || n.events[0].Kind != notify.EventNeedsHuman {
		t.Fatalf("events %v", n.kinds())
	}
}

func TestDirectAlertWorkerRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := stackTestController(t, &janitorPlatform{})
		ch := &directAlertChannel{}
		a := notify.NewAsync(ch, c.log)
		c.notifier = a
		c.reportStuckRestore(t.Context(), "node-a")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		a.Start(ctx)
		synctest.Wait()
		b := notify.NewAsync(ch, c.log)
		b.Start(t.Context())
		c.notifier = b
		time.Sleep(59 * time.Second)
		c.reportStuckRestore(t.Context(), "node-a")
		synctest.Wait()
		if ch.attempts != 0 {
			t.Fatal("worker cancellation lost the wait")
		}
		time.Sleep(time.Second)
		c.reportStuckRestore(t.Context(), "node-a")
		synctest.Wait()
		if ch.accepted != 1 {
			t.Fatal("worker cancellation suppressed the alert")
		}
	})
}

func TestDirectAlertWorkerChecksLiveGeneration(t *testing.T) {
	for _, released := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			c, _ := stackTestController(t, &janitorPlatform{})
			ch := &directAlertChannel{}
			a, b := notify.NewAsync(ch, c.log), notify.NewAsync(ch, c.log)
			c.notifier = notify.Multi{a, b}
			active := true
			hold := func(ctx context.Context, accepted bool) (bool, error) {
				if ctx.Err() != nil {
					t.Error("check used the expired pass")
					return false, ctx.Err()
				}
				if !active {
					return false, nil
				}
				if accepted {
					active = false
				}
				return true, nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			c.reportKept(ctx, "token", notify.NotifyEvent{Kind: notify.EventNodeKept, Node: "node"}, hold)
			cancel()
			active = !released
			a.Start(t.Context())
			synctest.Wait()
			if !released && !active {
				t.Fatal("first destination cleared the other destination's token")
			}
			b.Start(t.Context())
			synctest.Wait()
			if active || released && ch.attempts != 0 || !released && ch.accepted != 2 {
				t.Fatalf("released=%v active=%v attempts=%d accepted=%d", released, active, ch.attempts, ch.accepted)
			}
		})
	}
}

func TestDirectAlertReplacedDuringListing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := stackTestController(t, &quiescedNodesPlatform{})
		ch := &directAlertChannel{}
		a := notify.NewAsync(ch, c.log)
		c.notifier = a
		c.reportStuckRestore(t.Context(), "node")
		missing := c.outstandingAlerts("stack-restore")
		if len(missing) != 1 {
			t.Fatal("missing original claim")
		}
		// The node recovered and failed again while the list was in flight.
		c.forgetStuckRestore("node")
		c.reportStuckRestore(t.Context(), "node")
		c.retireMissingAlerts(missing)
		a.Start(t.Context())
		synctest.Wait()
		if ch.accepted != 1 {
			t.Fatalf("accepted %d notices, want only the new one", ch.accepted)
		}
	})
}

func TestDirectAlertAbsentFromStackList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := stackTestController(t, &quiescedNodesPlatform{})
		ch := &directAlertChannel{}
		a := notify.NewAsync(ch, c.log)
		c.notifier = a
		c.reportStuckRestore(t.Context(), "node")
		c.restoreAbandonedAcceleratorStacks(t.Context())
		a.Start(t.Context())
		synctest.Wait()
		if ch.attempts != 0 {
			t.Fatal("sent for absent node")
		}
	})
}

func TestDirectAlertOlderHolds(t *testing.T) {
	ctx := t.Context()
	p := &cordonTaintPlatform{unknownPlatform: &unknownPlatform{}, taints: newOwnedTaintPlatform()}
	p.cordon(ctx, t, sharedCordonIncident("inc-old", types.ClassECCDBE))
	p.taints.mark("node-a", "PreferNoSchedule")
	c, _ := stackTestController(t, p)
	c.SetDegradedTaintPolicy(enabledTaint())
	n := &failingNotifier{fail: 1}
	c.notifier = n
	c.reconcileCordonedNodes(ctx)
	nodes, err := p.CordonedNodes(ctx)
	if err != nil || len(nodes) != 1 || !nodes[0].HeldBy("inc-old") || !p.taints.unknown["node-a"] {
		t.Fatalf("missing older hold fields: %v %v", nodes, err)
	}
	// Both tag readers stop at HeldBy. rc.2 additionally reads the
	// unknown taint flag. rc.1 sees just the taint and no open incident.
	if _, ok := p.taints.marked("node-a"); !ok {
		t.Fatal("older reader cannot see taint")
	}
	token := nodes[0].PendingUnknown["inc-old"]
	if token == "" || token != p.taints.pending["node-a"] {
		t.Fatal("missing joint token")
	}
	// A fresh controller looking at the same holds without tokens (rc.2).
	p.pending = nil
	delete(p.taints.pending, "node-a")
	fresh, _ := stackTestController(t, p)
	fresh.notifier = n
	fresh.SetDegradedTaintPolicy(enabledTaint())
	fresh.reconcileCordonedNodes(ctx)
	fresh.reconcileDegradedTaints(ctx)
	if len(n.events) != 0 || !p.cordoned("node-a") || !p.taints.unknown["node-a"] {
		t.Fatal("reopened earlier holds")
	}
}

func TestDirectAlertAcceptedDuringListing(t *testing.T) {
	c, _ := stackTestController(t, &quiescedNodesPlatform{})
	ch := &directAlertChannel{}
	c.notifier = ch
	const key = "stack-restore/node"
	report := c.claimAlert(key, "")
	missing := c.outstandingAlerts("stack-restore")
	if report == nil || len(missing) != 1 {
		t.Fatal("expected one outstanding alert before delivery")
	}

	report(t.Context(), notify.NotifyEvent{Kind: notify.EventActionTaken})
	if ch.accepted != 1 || len(c.outstandingAlerts("stack-restore")) != 0 {
		t.Fatal("an accepted alert is still outstanding")
	}
	c.retireMissingAlerts(missing)
	if c.claimAlert(key, "") != nil {
		t.Fatal("an older listing allowed a second send after acceptance")
	}
}

func TestDirectAlertWaitsAfterFailedAcknowledgement(t *testing.T) {
	c, _ := stackTestController(t, &janitorPlatform{})
	ch := &directAlertChannel{}
	c.notifier = ch
	clock := &passClock{t: time.Now()}
	c.janitorTurns.now = clock.now
	ev := notify.NotifyEvent{Kind: notify.EventActionTaken, Node: "node"}
	acks := 0
	hold := func(_ context.Context, accepted bool) (bool, error) {
		if accepted {
			acks++
			if acks == 1 {
				return false, errors.New("could not clear the pending token")
			}
		}
		return true, nil
	}
	visit := func() { c.reportKept(t.Context(), "token", ev, hold) }
	visit()
	clock.add(time.Minute - time.Nanosecond)
	visit()
	if ch.accepted != 1 || acks != 1 {
		t.Fatalf("before the wait ended: %d accepted, %d acknowledgements, want one each", ch.accepted, acks)
	}
	clock.add(time.Nanosecond)
	visit()
	if ch.accepted != 2 || acks != 2 {
		t.Fatalf("after the wait: %d accepted, %d acknowledgements, want two each", ch.accepted, acks)
	}
}
