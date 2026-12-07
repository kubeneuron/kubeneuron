// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
)

// neuronAgentInBoot is an agent of boot reading the driver tree at root, with
// its state in stateDir, as it starts after a restart.
func neuronAgentInBoot(t *testing.T, url string, clock *testClock, root, stateDir, boot string) *Agent {
	t.Helper()
	a := newTestAgent(t, url, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.bootIDOnce.Do(func() {})
	a.bootID = boot
	a.neuron = a.newNeuronSysfs(root, stateDir)
	return a
}

// A restart is a new agent on the same state directory and the same driver
// tree. A component sent before the restart and still listed is not sent
// again in the same boot, nor is an unchanged counter. After a reboot the
// component is sent once more, under a new event ID.
func TestNeuronRestartInTheSameBootDoesNotSendAStillListedComponentAgain(t *testing.T) {
	tree := newNeuronTree(t)
	tree.set("neuron0", "mem_ecc_uncorrected", "0")
	tree.set("neuron1", "health_status/unhealthy_components", "hbm")
	ctl := &neuronController{t: t}
	srv := httptest.NewServer(ctl)
	defer srv.Close()
	stateDir := t.TempDir()
	clock := &testClock{now: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)}
	start := func(boot string) *Agent {
		return neuronAgentInBoot(t, srv.URL, clock, tree.root, stateDir, boot)
	}
	ctx := context.Background()
	read := func(a *Agent, times int) {
		for range times {
			a.readNeuron(ctx)
			clock.Advance(time.Minute)
		}
	}

	first := start("boot-A")
	read(first, 1)
	tree.set("neuron0", "mem_ecc_uncorrected", "1")
	read(first, 2)
	before := ctl.faults()
	codes := map[string]int{}
	for _, ev := range before {
		codes[ev.Fault.Code]++
	}
	if len(before) != 2 || codes["unhealthy-component"] != 1 || codes["hbm-ecc-uncorrectable"] != 1 {
		t.Fatalf("first agent sent %+v, want the component and the counter rise once each", before)
	}

	read(start("boot-A"), 3)
	if after := ctl.faults()[len(before):]; len(after) != 0 {
		t.Fatalf("restarted agent, same boot, sent %+v, want nothing again", after)
	}

	read(start("boot-B"), 3)
	after := ctl.faults()[len(before):]
	if len(after) != 1 || after[0].Fault.Code != "unhealthy-component" || after[0].Fault.Attributes["component"] != "hbm" {
		t.Fatalf("agent after a reboot sent %+v, want the still-listed component once", after)
	}
	for _, ev := range before {
		if after[0].EventID == "" || after[0].EventID == ev.EventID {
			t.Fatalf("event IDs %q then %q, want a new ID after the reboot", ev.EventID, after[0].EventID)
		}
	}
}

// A component that a read no longer lists is dropped from the record, so when
// it is listed again after a restart in the same boot it is sent again.
func TestNeuronComponentListedAgainAfterARestartIsSentAgain(t *testing.T) {
	tree := newNeuronTree(t)
	tree.set("neuron1", "health_status/unhealthy_components", "hbm")
	ctl := &neuronController{t: t}
	srv := httptest.NewServer(ctl)
	defer srv.Close()
	stateDir := t.TempDir()
	clock := &testClock{now: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)}
	ctx := context.Background()

	first := neuronAgentInBoot(t, srv.URL, clock, tree.root, stateDir, "boot-A")
	first.readNeuron(ctx)
	first.readNeuron(ctx)
	tree.set("neuron1", "health_status/unhealthy_components", "")
	first.readNeuron(ctx)
	if n := len(ctl.faults()); n != 1 {
		t.Fatalf("%d events, want the component once", n)
	}

	tree.set("neuron1", "health_status/unhealthy_components", "hbm")
	restarted := neuronAgentInBoot(t, srv.URL, clock, tree.root, stateDir, "boot-A")
	restarted.readNeuron(ctx)
	restarted.readNeuron(ctx)
	if n := len(ctl.faults()); n != 2 {
		t.Fatalf("%d events, want the component listed again sent again", n)
	}
}

// End to end, with the controller: the first incident for a still-listed
// component is closed by hand while the device stays in service. A restarted
// agent in the same boot sends nothing, so no second incident opens. After a
// reboot the component is sent once, and opens one new incident.
func TestNeuronRestartInTheSameBootOpensNoSecondIncident(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "kn.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	// A second connection reads how many archived events wait for the
	// controller's loop.
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	c := controller.New(st, st, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := c.InstallRuntimeConfig(controller.RuntimeConfig{Health: controller.HealthPolicy{AWSNeuronSysfs: true}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(httpapi.New(c).AgentRoutes(nodeAuth("gpu-node-1")))
	defer srv.Close()
	ctx := context.Background()
	// The controller turns the archived events into incidents on its own
	// loop.
	runCtx, stop := context.WithCancel(ctx)
	ran := make(chan struct{})
	go func() { _ = c.Run(runCtx); close(ran) }()
	defer func() {
		stop()
		<-ran
	}()
	// tally is the incidents once every archived event was processed, the
	// open ones among them, and the ID of the last.
	tally := func() (total, open int, last string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var pending int
			if err := db.QueryRowContext(ctx,
				`SELECT count(*) FROM event_outbox WHERE state IN ('pending','leased')`).Scan(&pending); err != nil {
				t.Fatal(err)
			}
			if pending == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d archived events not processed", pending)
			}
		}
		got, err := st.ListIncidents(ctx, store.IncidentFilter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, inc := range got {
			if !inc.State.Terminal() {
				open++
			}
			last = inc.ID
		}
		return len(got), open, last
	}

	tree := newNeuronTree(t)
	tree.set("neuron1", "health_status/unhealthy_components", "hbm")
	stateDir := t.TempDir()
	clock := &testClock{now: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)}
	read := func(boot string, times int) {
		a := neuronAgentInBoot(t, srv.URL, clock, tree.root, stateDir, boot)
		for range times {
			a.readNeuron(ctx)
			clock.Advance(time.Minute)
		}
	}

	read("boot-A", 2)
	n, open, first := tally()
	if n != 1 || open != 1 {
		t.Fatalf("%d incidents, %d open, want one open incident for the listed component", n, open)
	}
	if err := c.ResolveIncident(ctx, first, "operator", "kept in service"); err != nil {
		t.Fatal(err)
	}

	read("boot-A", 3)
	if n, open, _ := tally(); n != 1 || open != 0 {
		t.Fatalf("%d incidents, %d open, after a restart in the same boot, want the resolved one only", n, open)
	}

	read("boot-B", 3)
	if n, open, _ := tally(); n != 2 || open != 1 {
		t.Fatalf("%d incidents, %d open, after a reboot, want one new open incident", n, open)
	}
}
