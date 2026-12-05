// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/amdhealth"
	"github.com/kubeneuron/kubeneuron/internal/agent/gpuhealth"
	"github.com/kubeneuron/kubeneuron/internal/agent/kmsg"
	"github.com/kubeneuron/kubeneuron/internal/httpapi/httpapitest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// faultSink is a controller whose event endpoint answers 503 while it is down
// and records the events it accepts while it is up.
type faultSink struct {
	t      testing.TB
	mu     sync.Mutex
	down   bool
	events []types.AgentEvent
}

func (c *faultSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.URL.Path != "/api/v1/events" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if c.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	var ev types.AgentEvent
	httpapitest.Decode(c.t, r, &ev)
	c.events = append(c.events, ev)
	w.WriteHeader(http.StatusAccepted)
}

func (c *faultSink) setDown(down bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.down = down
}

func (c *faultSink) received() []types.AgentEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]types.AgentEvent(nil), c.events...)
}

// undeliveredAgent is an agent whose controller is sink.
func undeliveredAgent(t *testing.T) (*Agent, *faultSink) {
	t.Helper()
	sink := &faultSink{t: t}
	srv := httptest.NewServer(sink)
	t.Cleanup(srv.Close)
	clock := &testClock{now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	return newTestAgent(t, srv.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil))), sink
}

// failDelivery makes an event neither posted nor spooled: the controller
// answers 503 and the spool file cannot be written. The returned function
// makes both work again.
func failDelivery(t *testing.T, a *Agent, sink *faultSink) func() {
	t.Helper()
	sink.setDown(true)
	f, err := os.OpenFile(a.cfg.SpoolPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := os.Chmod(a.cfg.SpoolPath, 0o400); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Chmod(a.cfg.SpoolPath, 0o600); err != nil {
			t.Fatal(err)
		}
		sink.setDown(false)
	}
}

// fakeTool writes an executable script at dir/name that runs body.
func fakeTool(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func nextAgentEvent(t *testing.T, ch <-chan types.AgentEvent) types.AgentEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("source closed without an event")
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("source sent no event")
	}
	return types.AgentEvent{}
}

// An XID of the NVIDIA second source that was neither posted nor spooled is
// sent by a later poll in the same process.
func TestGPUHealthFaultNotDeliveredIsSentAgain(t *testing.T) {
	a, sink := undeliveredAgent(t)
	dir := t.TempDir()
	dmon := filepath.Join(dir, "dmon.txt")
	if err := os.WriteFile(dmon, []byte("#Entity XIDERRORS\nGPU 1 79\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.health = &gpuhealth.Watcher{NodeName: "gpu-node-1", DCGMPath: fakeTool(t, dir, "dcgmi", "cat '"+dmon+"'"),
		PollInterval: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := a.health.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}

	restore := failDelivery(t, a, sink)
	a.deliverGPUHealthEvent(ctx, nextAgentEvent(t, ch))
	restore()
	if got := sink.received(); len(got) != 0 {
		t.Fatalf("controller received %+v while it was down", got)
	}
	a.deliverGPUHealthEvent(ctx, nextAgentEvent(t, ch))
	if got := sink.received(); len(got) != 1 || got[0].XID != 79 || got[0].GPUIndex != 1 {
		t.Fatalf("controller received %+v, want XID 79 of GPU 1 sent again", got)
	}
}

// A standing fault of the AMD source that was neither posted nor spooled is
// sent by a later poll in the same process.
func TestAMDHealthFaultNotDeliveredIsSentAgain(t *testing.T) {
	a, sink := undeliveredAgent(t)
	dir := t.TempDir()
	list, err := filepath.Abs("amdhealth/testdata/synthetic-amd-smi-list.json")
	if err != nil {
		t.Fatal(err)
	}
	metric := filepath.Join(dir, "metric.json")
	hot := `[{"gpu":0,"ecc":{"total_uncorrectable_count":5},"temperature":{"hotspot":{"value":109,"unit":"C"}}}]`
	if err := os.WriteFile(metric, []byte(hot), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := fakeTool(t, dir, "amd-smi", `if [ "$1" = list ]; then cat '`+list+`'; else cat '`+metric+`'; fi`)
	a.amdHealth = &amdhealth.Watcher{NodeName: "gpu-node-1", AMDSMIPath: tool, ThermalCriticalC: 100,
		PollInterval: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := a.amdHealth.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}

	restore := failDelivery(t, a, sink)
	a.deliverAMDHealthEvent(ctx, nextAgentEvent(t, ch))
	restore()
	if got := sink.received(); len(got) != 0 {
		t.Fatalf("controller received %+v while it was down", got)
	}
	a.deliverAMDHealthEvent(ctx, nextAgentEvent(t, ch))
	got := sink.received()
	if len(got) != 1 || got[0].Fault == nil || got[0].Fault.Code != amdhealth.CodeThermal {
		t.Fatalf("controller received %+v, want the thermal fault sent again", got)
	}
}

// A /dev/kmsg event that was neither posted nor spooled is held, sent by the
// retry tick, and acknowledged then.
func TestKernelEventNotDeliveredIsSentAgain(t *testing.T) {
	a, sink := undeliveredAgent(t)
	const boot = "6f1c2a3b-4d5e-4f60-8172-93a4b5c6d7e8"
	dir := t.TempDir()
	kmsgPath := filepath.Join(dir, "kmsg")
	line := "2,7,1320000000,-;NVRM: Xid (PCI:0000:3b:00): 79, pid=1234, GPU has fallen off the bus.\n"
	if err := os.WriteFile(kmsgPath, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	cursor := filepath.Join(dir, "kmsg-cursor")
	uptime := func() (time.Duration, bool) { return 30 * time.Minute, true }
	record := &kmsg.BootRecord{Path: filepath.Join(dir, "kernel-log-boot.json"), BootID: boot, Uptime: uptime}
	watcher := &kmsg.Watcher{Path: kmsgPath, CursorPath: cursor, BootID: boot, Boot: record}
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := watcher.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		for range ch {
		}
	}()

	restore := failDelivery(t, a, sink)
	a.deliverKernelEvent(ctx, firstEvent(t, ch))
	a.retryKernelEvents(ctx)
	restore()
	if got := sink.received(); len(got) != 0 {
		t.Fatalf("controller received %+v while it was down", got)
	}
	if _, err := os.Stat(cursor); !os.IsNotExist(err) {
		t.Fatalf("cursor written for an event neither sent nor spooled (stat err %v)", err)
	}
	a.retryKernelEvents(ctx)
	if got := sink.received(); len(got) != 1 || got[0].XID != 79 {
		t.Fatalf("controller received %+v, want XID 79 sent again", got)
	}
	if len(a.heldKernel) != 0 {
		t.Fatalf("held after delivery: %+v", a.heldKernel)
	}
	if _, err := os.Stat(cursor); err != nil {
		t.Fatalf("cursor not written after the event was sent: %v", err)
	}
	a.retryKernelEvents(ctx)
	if n := len(sink.received()); n != 1 {
		t.Fatalf("controller received %d events, want the delivered one not sent again", n)
	}
}

// Past the bound the oldest held kernel event is let go and the newest kept.
func TestHeldKernelEventsAreBounded(t *testing.T) {
	a, _ := undeliveredAgent(t)
	for i := 0; i < maxHeldKernelEvents+3; i++ {
		a.holdKernelEvent(kmsg.Event{XID: i})
	}
	if len(a.heldKernel) != maxHeldKernelEvents || a.heldKernel[0].XID != 3 ||
		a.heldKernel[maxHeldKernelEvents-1].XID != maxHeldKernelEvents+2 {
		t.Fatalf("held %d events from XID %d, want the newest %d", len(a.heldKernel), a.heldKernel[0].XID, maxHeldKernelEvents)
	}
}

// A Neuron fault that was neither posted nor spooled is sent by the next read
// (the source already did this before the other sources).
func TestNeuronFaultNotDeliveredIsSentAgain(t *testing.T) {
	tree := newNeuronTree(t)
	tree.set("neuron1", "health_status/unhealthy_components", "hbm")
	a, sink := undeliveredAgent(t)
	a.neuron = a.newNeuronSysfs(tree.root, t.TempDir())
	ctx := context.Background()

	a.readNeuron(ctx)
	restore := failDelivery(t, a, sink)
	a.readNeuron(ctx)
	restore()
	if got := sink.received(); len(got) != 0 {
		t.Fatalf("controller received %+v while it was down", got)
	}
	a.readNeuron(ctx)
	got := sink.received()
	if len(got) != 1 || got[0].Fault == nil || got[0].Fault.Attributes["component"] != "hbm" {
		t.Fatalf("controller received %+v, want the hbm fault sent again", got)
	}
}
