// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/pkg/accelerator"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// shippedVendors is read before any test registers a fake adapter: package
// variables are set before the first test runs, and the shipped adapters
// register in the init of a package this one imports.
var shippedVendors = accelerator.Vendors()

// oneDetectionAdapter reports one device fault by poll and one by stream.
// Every other adapter method is absent on purpose: the test calls none.
type oneDetectionAdapter struct {
	accelerator.Adapter
	node   string
	vendor accelerator.Vendor
}

func (d oneDetectionAdapter) Vendor() accelerator.Vendor { return d.vendor }

func (d oneDetectionAdapter) detection(device, code string) accelerator.Detection {
	return accelerator.Detection{
		Target: accelerator.Target{
			NodeName: d.node, Vendor: d.vendor, DeviceID: device, Scope: accelerator.ScopePhysicalDevice,
		},
		Class:    accelerator.DetectionMemory,
		Severity: accelerator.SeverityCritical,
		Evidence: map[string]string{"code": code},
	}
}

func (d oneDetectionAdapter) Detect(context.Context) ([]accelerator.Detection, error) {
	return []accelerator.Detection{d.detection("GPU-polled", "polled")}, nil
}

func (d oneDetectionAdapter) WatchDetections(context.Context) (<-chan accelerator.Detection, error) {
	stream := make(chan accelerator.Detection, 1)
	stream <- d.detection("GPU-streamed", "streamed")
	close(stream)
	return stream, nil
}

// adapterEventsOf gives the runtime an adapter that has faults to report and
// returns every event the agent makes of them, polled and streamed.
func adapterEventsOf(t *testing.T, a *Agent, captured *capturedPosts, rt *adapterRuntime) []types.AgentEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rt.adapter = oneDetectionAdapter{node: a.cfg.NodeName, vendor: rt.vendor}
	rt.buildErr = nil
	a.adapters = []*adapterRuntime{rt}

	a.pollAdapterDetections(ctx)
	captured.mu.Lock()
	events := append([]types.AgentEvent(nil), captured.events...)
	captured.mu.Unlock()
	if stream := a.watchAdapterDetections(ctx); stream != nil {
		for ev := range stream {
			events = append(events, ev.event)
		}
	}
	return events
}

// TestShippedAdaptersSendNoDeviceWithoutItsIndex holds a fact the controller
// relies on: an event of a shipped adapter that names a GPU also gives its
// index. The incident takes the index of an event, and its steps use it unless
// a current report of the agent lists the GPU once and with an index; -1 is an
// index the agent refuses.
//
// An adapter detection has no index, so today the fact holds because every
// shipped adapter is covered by the agent's own detectors and its detections
// are not used. An adapter registered without them fails here: its events
// need an index first.
func TestShippedAdaptersSendNoDeviceWithoutItsIndex(t *testing.T) {
	if len(shippedVendors) == 0 {
		t.Fatal("no shipped adapter is registered; this test checks nothing")
	}
	newAgent := func(t *testing.T) (*Agent, *capturedPosts) {
		t.Helper()
		captured := &capturedPosts{}
		controller := httptest.NewServer(captured.handler(t))
		t.Cleanup(controller.Close)
		enabled := map[accelerator.Vendor]AdapterConfig{}
		for _, vendor := range shippedVendors {
			enabled[vendor] = AdapterConfig{Enabled: true}
		}
		a, err := New(Config{
			NodeName:            "gpu-node-1",
			ControllerURL:       controller.URL,
			AllowInsecureHTTP:   true,
			SpoolPath:           t.TempDir() + "/spool.jsonl",
			ActionJournalPath:   t.TempDir() + "/actions.jsonl",
			HealthListenAddress: "127.0.0.1:0",
			Adapters:            enabled,
		}, nvml.NewSMI(fakeSMIBinary(t)), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return a, captured
	}

	for _, vendor := range shippedVendors {
		t.Run(string(vendor), func(t *testing.T) {
			a, captured := newAgent(t)
			var rt *adapterRuntime
			for _, built := range a.adapters {
				if built.vendor == vendor {
					rt = built
				}
			}
			if rt == nil {
				t.Fatalf("the agent has no runtime for the shipped adapter %q, so its events were not checked", vendor)
			}
			for _, ev := range adapterEventsOf(t, a, captured, rt) {
				if ev.GPUUUID != "" && ev.GPUIndex < 0 {
					t.Errorf("adapter %q sends GPU %s with index %d; the steps of its incident could carry that index",
						vendor, ev.GPUUUID, ev.GPUIndex)
				}
			}
		})
	}

	// The same detections from an adapter the agent has no detectors for do
	// become events, so the loop above would see them.
	t.Run("an adapter that is not shipped", func(t *testing.T) {
		a, captured := newAgent(t)
		events := adapterEventsOf(t, a, captured, &adapterRuntime{vendor: "acme"})
		if len(events) != 2 {
			t.Fatalf("got %d events, want the polled and the streamed one: %+v", len(events), events)
		}
		for _, ev := range events {
			if ev.GPUUUID == "" || ev.GPUIndex != -1 {
				t.Errorf("event = GPU %q index %d, want a GPU with index -1", ev.GPUUUID, ev.GPUIndex)
			}
		}
	})
}
