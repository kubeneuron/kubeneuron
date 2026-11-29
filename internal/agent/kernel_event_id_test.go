// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/kmsg"
	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestKernelEventID(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	id := kernelEventID(key, "gpu-node-1", "kmsg/boot/7")
	if len(id) != len(newEventID()) {
		t.Fatalf("id %q is not as long as a random one", id)
	}
	if kernelEventID(key, "gpu-node-1", "kmsg/boot/7") != id {
		t.Fatal("the same record on the same node has two IDs")
	}
	for _, other := range []string{
		kernelEventID(key, "gpu-node-2", "kmsg/boot/7"),
		kernelEventID(key, "gpu-node-1", "kmsg/boot/8"),
		kernelEventID(key, "gpu-node-1", "journal/boot/7"),
		kernelEventID(bytes.Repeat([]byte{2}, 32), "gpu-node-1", "kmsg/boot/7"),
	} {
		if other == id {
			t.Fatalf("another node, record or key has the ID %q", id)
		}
	}
	// Without the key the ID is not derived: the event gets a random one.
	if kernelEventID(nil, "gpu-node-1", "kmsg/boot/7") != "" || kernelEventID(key, "gpu-node-1", "") != "" || kernelEventID(key, "", "kmsg/boot/7") != "" {
		t.Fatal("an event without a key, a record or a node got an ID")
	}
}

// writes records each archive of the event sink.
type writes struct {
	*sqlite.Store
	mu    sync.Mutex
	fresh map[string][]bool
}

func (w *writes) WriteEvent(ctx context.Context, ev *types.AgentEvent) (bool, error) {
	fresh, err := w.Store.WriteEvent(ctx, ev)
	if err == nil {
		w.mu.Lock()
		w.fresh[ev.Node] = append(w.fresh[ev.Node], fresh)
		w.mu.Unlock()
	}
	return fresh, err
}

func (w *writes) of(node string) []bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]bool(nil), w.fresh[node]...)
}

type nodeAuth string

func (n nodeAuth) AuthenticateAgent(*http.Request) (httpapi.AgentPrincipal, error) {
	return httpapi.AgentPrincipal{NodeName: string(n), NodeUID: "uid-" + string(n)}, nil
}

// nodeAgent is an agent of node whose state is in dir, as a restarted agent
// of the node finds it.
func nodeAgent(t *testing.T, node, dir, url string) *Agent {
	t.Helper()
	a, err := New(Config{
		NodeName:               node,
		ControllerURL:          url,
		AllowInsecureHTTP:      true,
		SpoolPath:              filepath.Join(dir, "spool.jsonl"),
		ActionJournalPath:      filepath.Join(t.TempDir(), "actions.jsonl"),
		HealthListenAddress:    "127.0.0.1:0",
		RegistrationInterval:   10 * time.Second,
		RegistrationStaleAfter: 30 * time.Second,
	}, &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test", Model: "test"}}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	a.kernelBoot = &kmsg.BootRecord{Path: filepath.Join(dir, "kernel-log-boot.json"), BootID: "6f1c2a3b-4d5e-4f60-8172-93a4b5c6d7e8",
		Uptime: func() (time.Duration, bool) { return 20 * time.Minute, true }}
	return a
}

// Through the controller and its store: a kernel log record that an agent
// reads again after a restart is a replay the controller drops, and the
// agent takes the answer as delivered, directly and from its spool. The same
// boot and sequence number on another node, as on kind nodes that share a
// kernel, is that node's own event.
func TestKernelRecordReadAgainIsAReplayOnlyOnTheSameNode(t *testing.T) {
	st, err := sqlite.Open(filepath.Join(t.TempDir(), "kn.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	sink := &writes{Store: st, fresh: map[string][]bool{}}
	c := controller.New(st, sink, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	one := httptest.NewServer(httpapi.New(c).AgentRoutes(nodeAuth("gpu-node-1")))
	defer one.Close()
	two := httptest.NewServer(httpapi.New(c).AgentRoutes(nodeAuth("gpu-node-2")))
	defer two.Close()

	ctx := context.Background()
	const record = "kmsg/6f1c2a3b-4d5e-4f60-8172-93a4b5c6d7e8/7"
	event := kmsg.Event{XID: 79, PCIAddr: "0000:3b:00", Raw: "NVRM: Xid (PCI:0000:3b:00): 79", Timestamp: time.Now(), Record: record}
	state1, state2 := t.TempDir(), t.TempDir()
	first := nodeAgent(t, "gpu-node-1", state1, one.URL)
	if !first.handleKernelEvent(ctx, event) {
		t.Fatal("first read not accepted")
	}
	if !nodeAgent(t, "gpu-node-2", state2, two.URL).handleKernelEvent(ctx, event) {
		t.Fatal("the other node's read not accepted")
	}
	// The agent of the first node restarts and reads the record again.
	if !nodeAgent(t, "gpu-node-1", state1, one.URL).handleKernelEvent(ctx, event) {
		t.Fatal("the read after a restart was not taken as delivered")
	}
	// And once more from a spool, as after a controller outage.
	spooled := nodeAgent(t, "gpu-node-1", state1, one.URL)
	if err := spooled.spool.Append(types.AgentEvent{Node: "gpu-node-1", GPUIndex: -1, XID: 79, PCIAddr: "0000:3b:00",
		Timestamp: time.Now(), EventID: kernelEventID(first.kernelBoot.EventKey(), "gpu-node-1", record)}); err != nil {
		t.Fatal(err)
	}
	spooled.flushSpool(ctx)
	if n := spooled.spool.Len(); n != 0 {
		t.Fatalf("spool holds %d events after the replay, want it drained", n)
	}

	if got := sink.of("gpu-node-1"); len(got) != 3 || !got[0] || got[1] || got[2] {
		t.Fatalf("gpu-node-1 archives %v, want one fresh event and two replays", got)
	}
	if got := sink.of("gpu-node-2"); len(got) != 1 || !got[0] {
		t.Fatalf("gpu-node-2 archives %v, want its own fresh event", got)
	}
}
