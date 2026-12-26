// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// trainNodes are the nodes of pool train as the pools table reads them on
// AKS.
func trainNodes() []types.Node {
	gpus := []types.DeviceCount{{Resource: "nvidia.com/gpu", Capacity: 8, Allocatable: 8}}
	var nodes []types.Node
	for i := 1; i <= 4; i++ {
		nodes = append(nodes, types.Node{Name: nodeName(i), UID: "uid-" + nodeName(i),
			Labels: map[string]string{"kubernetes.azure.com/agentpool": "train"}, Devices: gpus})
	}
	return nodes
}

// poolsPass is a pass of the pools table over pool train, within the ten
// minutes it reuses a row for.
func poolsPass(t *testing.T, c *Controller) types.PoolAvailability {
	t.Helper()
	ctx := context.Background()
	c.inventory.recordPools(trainNodes(), nil, c.runtimeConfig(ctx), time.Now().UTC(), c.poolChecker(ctx), c.replacementChecker(ctx), c.markerChecker(ctx))
	pools := c.PoolAvailability().Pools
	if len(pools) != 1 {
		t.Fatalf("pools = %+v", pools)
	}
	return pools[0]
}

func (p *successorPlatform) tagReads() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.markerReads
}

// replacementOn is the next replacement on node n1 as its checks read the
// pool.
func replacementOn() *types.Incident {
	return &types.Incident{ID: "next", Target: types.Target{Node: "n1"}, Class: types.ClassFellOffBus, State: types.StateEvaluating, Attempt: 1,
		CloudIdentity: &cloud.NodeIdentity{Node: "n1", NodeUID: "uid-n1", ProviderID: "aws:///zone/i-n1", InstanceID: "i-n1"}}
}

// A replacement handed over to an operator leaves its tag on the pool: the
// next pass shows the tag, not the replacement it showed running there.
func TestPoolsShowTheTagOfAHandedOverReplacement(t *testing.T) {
	for _, replacing := range []bool{false, true} {
		name, code := "add-first", successorTagLeft
		if replacing {
			name, code = "remove-first", replacingTagLeft
		}
		t.Run(name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			ctx := context.Background()
			m := leftTag(t, st, replacing, false)
			old := &types.Incident{ID: "old", Target: types.Target{Node: "n3"}, Class: types.ClassFellOffBus, State: types.StateExecuting, Attempt: 1}
			if replacing {
				old.RemoveFirst = &types.RemoveFirstRecord{Version: 1, MachineName: m.Machine,
					RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "old-a1", Pool: "train", State: map[string]string{stateMarker: m.Value}}}
			} else {
				old.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "old-a1", Pool: "train", Phase: cloud.SuccessorRequested}}
			}
			if err := st.CreateIncident(ctx, old); err != nil {
				t.Fatal(err)
			}
			p.markers = []poolmarker.Marker{m}
			if row := poolsPass(t, c); row.ReplacementRunning == "" || row.Status != "available" {
				t.Fatalf("want the replacement running in the pool: %+v", row)
			}
			var err error
			if replacing {
				err = c.endRemoveFirst(ctx, old, types.RemoveFirstNeedsOperator, "handed over")
			} else {
				err = c.endSuccessor(ctx, old, types.SuccessorHandedOver, "handed over")
			}
			if err != nil {
				t.Fatal(err)
			}
			if row := poolsPass(t, c); row.ReplacementRunning != "" || row.ReplacementStatus != "unavailable" || row.ReplacementReasonCode != code || row.Status != "unavailable" {
				t.Fatalf("want the tag left by the handed-over replacement: %+v", row)
			}
		})
	}
}

// A tag KubeNeuron removes while the next replacement in the pool reads it:
// the next pass shows the pool without it.
func TestPoolsShowAPoolWithoutTheTagKubeNeuronRemoved(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	p.markers = []poolmarker.Marker{leftTag(t, st, false, true)}
	recordDelete(t, st, nil)
	p.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
	p.finishErr = errors.New("the update of the agent pool's tags was lost")
	if row := poolsPass(t, c); row.ReplacementReasonCode != successorTagLeft || len(tagRemovals(t, st)) != 0 {
		t.Fatalf("want the tag the pools table could not remove: %+v", row)
	}
	p.mu.Lock()
	p.finishErr = nil
	p.mu.Unlock()
	if left, err := c.leftMarkerOf(context.Background(), replacementOn()); left != nil || err != nil || len(tagRemovals(t, st)) != 1 || len(p.poolTags()) != 0 {
		t.Fatalf("left %+v, tags %+v; want the replacement's read to remove the tag%s", left, p.poolTags(), dump(trail(t, st, "old")))
	}
	if row := poolsPass(t, c); row.ReplacementReasonCode != "" || row.ReplacementStatus == "unavailable" || row.Status != "available" {
		t.Fatalf("want the pool without the tag: %+v", row)
	}
}

// A replacement held by a tag left on its pool after the pool's last read:
// the next pass shows the tag, in either order.
func TestPoolsShowTheTagThatHoldsAReplacement(t *testing.T) {
	for _, strategy := range []recoverymode.Strategy{recoverymode.AddFirst, recoverymode.RemoveFirst} {
		t.Run(string(strategy), func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, strategy)
			if row := poolsPass(t, c); row.ReplacementReasonCode != "" || row.ReplacementStatus == "unavailable" {
				t.Fatalf("want the pool available before the tag: %+v", row)
			}
			p.mu.Lock()
			p.markers = []poolmarker.Marker{leftTag(t, st, false, true)}
			p.mu.Unlock()
			id := openOn(t, c, "n1")
			step(t, c, st, id, 20)
			if !auditHas(trail(t, st, id), "recovery-unavailable", "carries the kubeneuron-successor tag") {
				t.Fatalf("want the replacement held by the tag%s", dump(trail(t, st, id)))
			}
			if row := poolsPass(t, c); row.ReplacementReasonCode != successorTagLeft || row.ReplacementStatus != "unavailable" {
				t.Fatalf("want the tag that holds the replacement: %+v", row)
			}
		})
	}
}

// A replacement held by a tag the pools table shows goes on once a person
// removed the tag: the next pass shows the pool without it, in either order.
func TestPoolsShowAPoolWithoutTheTagOnceAHeldReplacementGoesOn(t *testing.T) {
	for _, strategy := range []recoverymode.Strategy{recoverymode.AddFirst, recoverymode.RemoveFirst} {
		t.Run(string(strategy), func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, strategy)
			p.markers = []poolmarker.Marker{leftTag(t, st, false, true)}
			if row := poolsPass(t, c); row.ReplacementReasonCode != successorTagLeft {
				t.Fatalf("want the tag: %+v", row)
			}
			id := openOn(t, c, "n1")
			step(t, c, st, id, 20)
			if !auditHas(trail(t, st, id), "recovery-unavailable", "carries the kubeneuron-successor tag") {
				t.Fatalf("want the replacement held by the tag%s", dump(trail(t, st, id)))
			}
			p.mu.Lock()
			p.markers = nil
			p.mu.Unlock()
			expireMarkerCheck(c)
			registerSuccessorAgent(t, st, 8)
			step(t, c, st, id, 3)
			if !auditHas(trail(t, st, id), "recovery-available-again", "") {
				t.Fatalf("want the replacement to go on%s", dump(trail(t, st, id)))
			}
			if row := poolsPass(t, c); row.ReplacementReasonCode != "" || row.ReplacementStatus == "unavailable" {
				t.Fatalf("want the pool without the tag: %+v", row)
			}
		})
	}
}

// A pass reads a pool's tags again only after a change: not on its own,
// not after the pools table removed a tag itself, and not after a
// replacement read the pool as its row shows it.
func TestPoolsReadAPoolAgainOnlyAfterAChange(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	p.markers = []poolmarker.Marker{leftTag(t, st, false, true)}
	recordDelete(t, st, nil)
	p.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
	if row := poolsPass(t, c); row.ReplacementReasonCode != "" || len(tagRemovals(t, st)) != 1 {
		t.Fatalf("want the pools table to remove the tag: %+v", row)
	}
	reads := p.tagReads()
	poolsPass(t, c)
	if left, err := c.leftMarkerOf(context.Background(), replacementOn()); left != nil || err != nil {
		t.Fatalf("want no tag left: %+v, %v", left, err)
	}
	reads++ // the replacement's own read
	poolsPass(t, c)
	if got := p.tagReads(); got != reads {
		t.Fatalf("%d reads of the pool's tags, want %d", got, reads)
	}
}

// Changed pools take the checks of a pass first and wait for the next pass
// beyond them; a change while a pass reads the pool is read in the next.
func TestChangedPoolsKeepToTheChecksOfAPass(t *testing.T) {
	var c Controller
	var nodes []types.Node
	for i := range 6 {
		nodes = append(nodes, types.Node{Name: fmt.Sprintf("n%d", i), UID: fmt.Sprintf("uid-%d", i),
			Labels: map[string]string{"kubernetes.azure.com/agentpool": fmt.Sprintf("p%d", i)}, Devices: tpuDevices})
	}
	read := map[string]int{}
	var during string
	check := func(types.Node, bool, recoverymode.SuccessorZone, *[]string) error { return nil }
	markers := func(n types.Node) (*leftMarker, string, string) {
		pool := n.Labels["kubernetes.azure.com/agentpool"]
		read[pool]++
		if pool == during {
			c.inventory.poolChanged(pool)
		}
		return nil, "", ""
	}
	engine := poolOrderEngine(t, recoverymode.AddFirst)
	pass := func() int {
		clear(read)
		c.inventory.recordPools(nodes, nil, &RuntimeConfig{Engine: engine}, time.Now().UTC(), check, nil, markers)
		return len(read)
	}
	if first, second, third := pass(), pass(), pass(); first != 4 || second != 2 || third != 0 {
		t.Fatalf("passes read %d, %d and %d pools, want 4, 2 and 0", first, second, third)
	}
	c.inventory.poolChanged("p5")
	c.inventory.poolChanged("unknown")
	if got := pass(); got != 1 || read["p5"] != 1 {
		t.Fatalf("read %v, want p5 alone", read)
	}
	for i := range 6 {
		c.inventory.poolChanged(fmt.Sprintf("p%d", i))
	}
	if first, second, third := pass(), pass(), pass(); first != 4 || second != 2 || third != 0 {
		t.Fatalf("passes read %d, %d and %d changed pools, want 4, 2 and 0", first, second, third)
	}
	c.inventory.poolChanged("p0")
	during = "p0"
	if got := pass(); got != 1 || read["p0"] != 1 {
		t.Fatalf("read %v, want p0", read)
	}
	during = ""
	if got := pass(); got != 1 || read["p0"] != 1 {
		t.Fatalf("read %v, want p0 again after its change during the pass", read)
	}
	if got := pass(); got != 0 {
		t.Fatalf("read %v, want nothing", read)
	}
	if len(c.inventory.changed) != 0 {
		t.Fatalf("changes left: %v", c.inventory.changed)
	}
}

// A pool with a tag left on it is read again a minute after its last read,
// as a replacement held there reads it; every other pool, one whose
// eligibility read failed, and one whose tag is gone or could not be read,
// after ten minutes.
func TestAPoolWithATagLeftIsReadAgainAfterAMinute(t *testing.T) {
	token := poolmarker.SuccessorToken("old-a1")
	left := &leftMarker{marker: poolmarker.Marker{Pool: "gpu", Tag: "kubeneuron-successor", Value: token + ":3", Successor: token},
		owner: &types.Incident{ID: "old", State: types.StateNeedsHuman, Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "old-a1"}}}}
	for _, tc := range []struct {
		name          string
		left, then    *leftMarker
		readErr       error
		hold          *cloud.RecoveryHold
		again, thenTo time.Duration
	}{
		{name: "no tag", again: 10 * time.Minute, thenTo: 10 * time.Minute},
		{name: "a tag left", left: left, then: left, again: addFirstCheckTTL, thenTo: addFirstCheckTTL},
		{name: "a tag left, then gone", left: left, again: addFirstCheckTTL, thenTo: 10 * time.Minute},
		{name: "a tag left, the eligibility read failing", left: left, then: left, readErr: errors.New("throttled"), again: 10 * time.Minute, thenTo: 10 * time.Minute},
		{name: "a tag left, a repair not confirmed off", left: left, then: left, hold: &cloud.RecoveryHold{Code: cloud.HoldUnconfirmed}, again: 10 * time.Minute, thenTo: 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c Controller
			nodes := []types.Node{{Name: "n1", UID: "uid-1", Labels: map[string]string{"kubernetes.azure.com/agentpool": "gpu"}, Devices: tpuDevices}}
			reads := 0
			tag := tc.left
			check := func(types.Node, bool, recoverymode.SuccessorZone, *[]string) error { return nil }
			replacement := func(types.Node) (cloud.RecoveryEligibility, *cloud.RecoveryHold, error) {
				if tc.hold != nil {
					return cloud.RecoveryEligibility{Mode: cloud.RepairOn}, tc.hold, nil
				}
				return cloud.RecoveryEligibility{Mode: cloud.RepairOff, ReplaceAllowed: true}, nil, tc.readErr
			}
			markers := func(types.Node) (*leftMarker, string, string) { reads++; return tag, "", "" }
			engine := poolOrderEngine(t, recoverymode.AddFirst)
			at := time.Now().UTC()
			pass := func(after time.Duration) int {
				before := reads
				c.inventory.recordPools(nodes, nil, &RuntimeConfig{Engine: engine}, at.Add(after), check, replacement, markers)
				return reads - before
			}
			// next checks that the pool is read again interval after its last
			// read, and not before.
			next := func(interval time.Duration) {
				t.Helper()
				if early, due := pass(interval-time.Second), pass(interval); early != 0 || due != 1 {
					t.Fatalf("read %d times %v and %d times %v after the last read, want once after %v", early, interval-time.Second, due, interval, interval)
				}
				at = at.Add(interval)
			}
			shows := func(want bool) {
				t.Helper()
				if shown := c.inventory.pools[0].ReplacementReasonCode == successorTagLeft; shown != want {
					t.Fatalf("the row shows the tag: %v, want %v: %+v", shown, want, c.inventory.pools[0])
				}
			}
			pass(0)
			shows(tc.left != nil)
			next(tc.again)
			// The read due after the last one finds what the pool has now.
			tag = tc.then
			next(tc.again)
			shows(tc.then != nil)
			next(tc.thenTo)
		})
	}
}
