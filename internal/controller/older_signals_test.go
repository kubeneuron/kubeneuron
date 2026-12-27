// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const olderSignalPCI = "0000:3b:00.0"

// evaluatingIncident opens an incident from sig and moves it to EVALUATING.
func evaluatingIncident(t *testing.T, c *Controller, sig types.Signal) *types.Incident {
	t.Helper()
	ctx := context.Background()
	if err := c.ingest(ctx, sig); err != nil {
		t.Fatal(err)
	}
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{})
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents = %+v, %v", incidents, err)
	}
	if err := c.transition(ctx, incidents[0], types.StateEvaluating, "system", "evaluate", "", nil); err != nil {
		t.Fatal(err)
	}
	return incidents[0]
}

func unattributedSignal() types.Signal {
	sig := signal(types.ClassDriverHang, "n1", "")
	sig.Target.PCIAddr, sig.Target.GPUIndex = olderSignalPCI, -1
	return sig
}

// A signal that names the device joins the incident after the walk read it and
// before the walk decides about its reset. The incident is not handed over as
// one without a device: the next pass goes on with the device. A signal that
// names nothing new changes nothing, and the incident is handed over.
func TestResetIsDecidedOnTheDeviceThatIsStoredNow(t *testing.T) {
	identified := unattributedSignal()
	identified.Target.GPUUUID, identified.Target.GPUIndex = "GPU-1", 3
	for name, tc := range map[string]struct {
		joins    types.Signal
		handOver bool
	}{
		"a signal names the device": {joins: identified},
		"a signal names no device":  {joins: unattributedSignal(), handOver: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, st := newIngestTestController(t)
			ctx := context.Background()
			sent := &recordingNotifier{}
			c.notifier = sent
			id := evaluatingIncident(t, c, unattributedSignal()).ID

			joined := false
			c.store = &listHookStore{Store: st, match: walkListing, hook: func() {
				joined = true
				if err := c.ingest(ctx, tc.joins); err != nil {
					t.Error(err)
				}
			}}
			c.reconcile(ctx)
			if !joined {
				t.Fatal("no signal joined during the pass; this test checks nothing")
			}
			got := mustIncident(t, st, id)
			if tc.handOver {
				if got.State != types.StateNeedsHuman || !sent.hasMessage("names no device") {
					t.Fatalf("state = %s, want NEEDS_HUMAN with its notice: %s", got.State, dump(trail(t, st, id)))
				}
				return
			}
			if got.State != types.StateEvaluating || got.Target.GPUUUID != "GPU-1" {
				t.Fatalf("after the pass: %s for %q, want EVALUATING for GPU-1", got.State, got.Target.GPUUUID)
			}
			c.reconcile(ctx)
			waitStepDone(t, c, id)
			started := false
			for _, e := range trail(t, st, id) {
				started = started || e.ToState == types.StateExecuting || e.ToState == types.StateAwaitingApproval
				if e.ToState == types.StateNeedsHuman {
					t.Errorf("handed over: %s", e.Result)
				}
			}
			if !started {
				t.Errorf("the next pass did not go on with the playbook: %s", dump(trail(t, st, id)))
			}
			if sent.hasMessage("names no device") {
				t.Error("a notice says that the incident names no device")
			}
		})
	}
}

// Which changes are refused when a signal joined after the pass read the
// incident. After a refusal the same change on the stored row is written.
func TestChangeDecidedOnOlderSignals(t *testing.T) {
	unattributed := unattributedSignal()
	unattributed.Evidence = nil
	device := unattributed
	device.Target.GPUUUID, device.Target.GPUIndex = "GPU-1", 3
	vendor := unattributed
	vendor.Evidence = map[string]string{"vendor": string(types.AcceleratorVendorAMD)}

	handOver := func(ctx context.Context, c *Controller, inc *types.Incident) error {
		return c.quarantine(ctx, inc, handover{What: "It stopped.", Check: "Check it. Then run", Command: resolveCommand(inc.ID)})
	}
	escalate := func(ctx context.Context, c *Controller, inc *types.Incident) error {
		return c.escalate(ctx, inc, ownFailure("it failed"))
	}
	resolve := func(actor string) func(context.Context, *Controller, *types.Incident) error {
		return func(ctx context.Context, c *Controller, inc *types.Incident) error {
			return c.transition(ctx, inc, types.StateResolved, actor, "resolve", "", nil)
		}
	}
	for name, tc := range map[string]struct {
		from    types.IncidentState
		joins   types.Signal
		write   func(context.Context, *Controller, *types.Incident) error
		refused bool
	}{
		"hand-over, device":                 {types.StateEvaluating, device, handOver, true},
		"hand-over, vendor":                 {types.StateEvaluating, vendor, handOver, true},
		"hand-over, nothing new":            {types.StateEvaluating, unattributed, handOver, false},
		"hand-over after a step":            {types.StateExecuting, device, handOver, false},
		"escalation, device":                {types.StateVerifying, device, escalate, true},
		"escalation, vendor":                {types.StateVerifying, vendor, escalate, true},
		"escalation, nothing new":           {types.StateVerifying, unattributed, escalate, false},
		"escalation after a step":           {types.StateExecuting, device, escalate, false},
		"closed for another reason, device": {types.StateVerifying, device, resolve("system"), false},
		"rejected by a person, device": {types.StateEvaluating, device, func(ctx context.Context, c *Controller, inc *types.Incident) error {
			return c.handOver(ctx, inc, "alice", "drain", handover{What: "It stopped.", Check: "Check it. Then run", Command: resolveCommand(inc.ID)}, false)
		}, false},
		"resolved by a person, signal": {types.StateVerifying, unattributed, resolve("alice"), false},
	} {
		t.Run(name, func(t *testing.T) {
			c, st := newIngestTestController(t)
			ctx := context.Background()
			inc := evaluatingIncident(t, c, unattributed)
			sent := &recordingNotifier{}
			c.notifier = sent
			for _, state := range []types.IncidentState{types.StateExecuting, types.StateVerifying} {
				if inc.State == tc.from {
					break
				}
				if err := c.transition(ctx, inc, state, "system", "step", "", nil); err != nil {
					t.Fatal(err)
				}
			}
			pass := *inc
			if err := c.ingest(ctx, tc.joins); err != nil {
				t.Fatal(err)
			}
			before := mustIncident(t, st, inc.ID)
			if before.SignalSeen != inc.SignalSeen+1 {
				t.Fatalf("the signal did not join: %d signals", before.SignalSeen)
			}
			rows := len(trail(t, st, inc.ID))
			err := tc.write(ctx, c, &pass)
			if !tc.refused {
				if err != nil {
					t.Fatalf("err = %v, want the change written", err)
				}
				return
			}
			if !errors.Is(err, store.ErrConflict) {
				t.Fatalf("err = %v, want a conflict", err)
			}
			after := mustIncident(t, st, inc.ID)
			if after.State != tc.from || after.Version != before.Version || len(trail(t, st, inc.ID)) != rows || len(sent.kinds()) != 0 {
				t.Fatalf("the refused change left something: %s, version %d of %d, notices %v", after.State, after.Version, before.Version, sent.kinds())
			}
			if err := tc.write(ctx, c, after); err != nil {
				t.Fatalf("the next pass is refused too: %v", err)
			}
		})
	}
}

// Each of the device and the vendor is named once, so the signals of a fault
// that keeps being reported put a hand-over off by two passes at most.
func TestSteadySignalsDoNotHoldOffAHandOver(t *testing.T) {
	c, st := newIngestTestController(t)
	ctx := context.Background()
	id := evaluatingIncident(t, c, unattributedSignal()).ID
	device := unattributedSignal()
	device.Target.GPUUUID, device.Target.GPUIndex = "GPU-1", 3
	vendor := device
	vendor.Evidence = map[string]string{"vendor": string(types.AcceleratorVendorAMD)}

	refused := 0
	for _, joins := range []types.Signal{device, vendor, vendor, vendor} {
		pass := mustIncident(t, st, id)
		if err := c.ingest(ctx, joins); err != nil {
			t.Fatal(err)
		}
		err := c.quarantine(ctx, pass, handover{What: "It stopped.", Check: "Check it. Then run", Command: resolveCommand(id)})
		if err == nil {
			break
		}
		if !errors.Is(err, store.ErrConflict) {
			t.Fatal(err)
		}
		refused++
	}
	if got := mustIncident(t, st, id); refused != 2 || got.State != types.StateNeedsHuman {
		t.Fatalf("%s after %d refusals, want NEEDS_HUMAN after 2", got.State, refused)
	}
}

// A signal joins an incident that the pass is about to close, in every pass.
// The pass does not close it and goes on with the other incidents; a refusal
// is not an error and leaves no row and no notice. An incident in verification
// is escalated by the next pass, like any whose signal came back.
func TestIncidentWithANewSignalIsNotClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		class   types.ProblemClass
		through []types.IncidentState
		// next is whether the pass after the refused one leaves the state.
		next bool
	}{
		"verification": {types.ClassDriverHang, []types.IncidentState{types.StateEvaluating, types.StateExecuting, types.StateVerifying}, true},
		"observation":  {types.ClassThermal, []types.IncidentState{types.StateObserving}, false},
	} {
		for _, joins := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/a signal joins %t", name, joins), func(t *testing.T) {
				c, st := newIngestTestController(t)
				ctx := context.Background()
				sent, logs := &recordingNotifier{}, &jsonLog{}
				var ids []string
				for _, node := range []string{"n1", "n2"} {
					if err := c.ingest(ctx, signal(tc.class, node, "GPU-"+node)); err != nil {
						t.Fatal(err)
					}
				}
				incidents, err := st.ListIncidents(ctx, store.IncidentFilter{})
				if err != nil || len(incidents) != 2 {
					t.Fatalf("incidents = %+v, %v", incidents, err)
				}
				// The walk takes the incidents in the order it lists them; the
				// first is the one that is refused.
				for _, inc := range incidents {
					ids = append(ids, inc.ID)
					for _, state := range tc.through {
						if err := c.transition(ctx, inc, state, "system", "step", "", nil); err != nil {
							t.Fatal(err)
						}
					}
					old := time.Now().Add(-48 * time.Hour)
					inc.StateChangedAt, inc.UpdatedAt, inc.LastSignalAt = old, old, old.Add(-time.Minute)
					if err := st.UpdateIncident(ctx, inc); err != nil {
						t.Fatal(err)
					}
				}
				first := mustIncident(t, st, ids[0])
				state, rows := first.State, len(trail(t, st, first.ID))
				c.notifier, c.log = sent, logs.logger()
				hook := &listHookStore{Store: st, match: walkListing}
				c.store = hook
				join := func() {
					if err := c.ingest(ctx, signal(tc.class, first.Target.Node, first.Target.GPUUUID)); err != nil {
						t.Error(err)
					}
				}
				if joins {
					hook.hook = join
				}
				c.reconcile(ctx)

				if other := mustIncident(t, st, ids[1]); other.State != types.StateResolved {
					t.Fatalf("the other incident is %s, want RESOLVED", other.State)
				}
				got := mustIncident(t, st, first.ID)
				if !joins {
					if got.State != types.StateResolved {
						t.Fatalf("state = %s, want RESOLVED", got.State)
					}
					return
				}
				if got.State != state || len(trail(t, st, first.ID)) != rows || len(sent.kinds()) != 1 {
					t.Fatalf("after the refused close: %s, notices %v: %s", got.State, sent.kinds(), dump(trail(t, st, first.ID)))
				}
				if text := logs.String(); strings.Contains(text, `"ERROR"`) || strings.Contains(text, `"WARN"`) ||
					strings.Count(text, "the change was not written") != 1 {
					t.Fatalf("log of the refused close: %s", text)
				}
				hook.hook = join
				c.reconcile(ctx)
				if got := mustIncident(t, st, first.ID); (got.State != state) != tc.next || got.State == types.StateResolved {
					t.Fatalf("after the next pass: %s: %s", got.State, dump(trail(t, st, first.ID)))
				}
			})
		}
	}
}

// deviceNotifier keeps the device that each message names.
type deviceNotifier struct {
	mu      sync.Mutex
	devices []string
}

func (n *deviceNotifier) add(inc *types.Incident) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.devices = append(n.devices, inc.Target.GPUUUID)
	return nil
}

func (n *deviceNotifier) Notify(_ context.Context, ev notify.NotifyEvent) error {
	return n.add(ev.Incident)
}

func (n *deviceNotifier) RequestApproval(_ context.Context, inc *types.Incident, _ string) error {
	return n.add(inc)
}

// The notice of a change names the device as it is stored with the change, and
// so do an approval request and the notice of a step's result.
func TestNoticeNamesTheDeviceThatIsStored(t *testing.T) {
	for name, tc := range map[string]struct {
		from  types.IncidentState
		write func(*testing.T, context.Context, *Controller, *types.Incident)
	}{
		"change": {types.StateExecuting, func(t *testing.T, ctx context.Context, c *Controller, inc *types.Incident) {
			if err := c.escalate(ctx, inc, ownFailure("it failed")); err != nil {
				t.Fatal(err)
			}
		}},
		"approval request": {types.StateEvaluating, func(t *testing.T, ctx context.Context, c *Controller, inc *types.Incident) {
			if err := c.parkForApproval(ctx, inc, &playbook.Step{Name: "reset", Action: "agent.gpu_reset"}, "step requires human approval"); err != nil {
				t.Fatal(err)
			}
		}},
		"step result": {types.StateExecuting, func(t *testing.T, ctx context.Context, c *Controller, inc *types.Incident) {
			engine := c.runtimeConfig(ctx).Engine
			step, _, err := engine.NextStep(inc)
			if err != nil {
				t.Fatal(err)
			}
			c.runStep(ctx, engine, inc, step)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newIngestTestController(t)
			ctx := context.Background()
			inc := evaluatingIncident(t, c, unattributedSignal())
			sent := &deviceNotifier{}
			c.notifier = sent
			if tc.from == types.StateExecuting {
				if err := c.transition(ctx, inc, types.StateExecuting, "system", "step", "", nil); err != nil {
					t.Fatal(err)
				}
			}
			identified := unattributedSignal()
			identified.Target.GPUUUID, identified.Target.GPUIndex = "GPU-1", 3
			if err := c.ingest(ctx, identified); err != nil {
				t.Fatal(err)
			}
			if inc.Target.GPUUUID != "" {
				t.Fatal("the pass already has the device; this test checks nothing")
			}
			tc.write(t, ctx, c, inc)
			sent.mu.Lock()
			defer sent.mu.Unlock()
			if len(sent.devices) != 1 || sent.devices[0] != "GPU-1" {
				t.Fatalf("devices named = %q, want GPU-1 once", sent.devices)
			}
		})
	}
}

// The node's own signal joins an alert's incident while the pass decides that
// only an alert reported the fault. The hand-over that says so is refused, and
// the next pass goes on.
func TestAlertIsNotHandedOverWhenTheNodeConfirmsMeanwhile(t *testing.T) {
	ctx := context.Background()
	f := newAlertFixture(t)
	id := postAlert(t, f.c, f.st, "alertmanager", alertLabels("GpuDoubleBitEccVolatile", "node-a", "GPU-elsewhere")).ID
	f.lists(t, "GPU-a")
	inc := mustIncident(t, f.st, id)
	own := types.Signal{Target: inc.Target, Class: inc.Class, Source: types.SourceAgentEvent}
	joined := false
	f.c.store = &afterTrailStore{Store: f.c.store, hook: func() {
		joined = true
		if err := f.c.ingest(ctx, own); err != nil {
			t.Error(err)
		}
	}}
	_, err := f.c.checkAlertedGPU(ctx, inc)
	if !joined {
		t.Fatal("no signal joined; this test checks nothing")
	}
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want a conflict: %s", err, dump(trail(t, f.st, id)))
	}
	if handled, err := f.c.checkAlertedGPU(ctx, mustIncident(t, f.st, id)); handled || err != nil {
		t.Fatalf("the next pass: handled %t, %v, want it to go on", handled, err)
	}
}

// afterTrailStore runs hook once, right after the first read of a trail.
type afterTrailStore struct {
	store.Store
	hook func()
}

func (s *afterTrailStore) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	entries, err := s.Store.DecisionTrail(ctx, id)
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return entries, err
}

func (s *afterTrailStore) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	entries, err := s.Store.AuditMatches(ctx, id, f)
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return entries, err
}

// A signal names the vendor while a verify step waits: the step then asks for
// that vendor's report, not for an NVIDIA one.
func TestVerifyStepReadsTheVendorThatIsStoredNow(t *testing.T) {
	ctx := context.Background()
	since := time.Now().Add(-time.Minute)
	c, st, inc := verifyEvidenceRig(t, since, nil)
	inc.Target.GPUUUID = "GPU-a"
	if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{testNVIDIAResetProfile()}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertNode(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now(), Labels: h100Labels}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	step := &playbook.Step{Name: "verify", Action: "verify.gpu_health"}
	if err := c.verifyStepEvidence(ctx, inc, step, since, "", false); err == nil {
		t.Fatal("passes with no vendor and no report; this test checks nothing")
	}
	sig := signal(inc.Class, "n1", "GPU-a")
	sig.Evidence = map[string]string{"vendor": string(types.AcceleratorVendorAMD)}
	if err := c.ingest(ctx, sig); err != nil {
		t.Fatal(err)
	}
	if got := mustIncident(t, st, inc.ID); got.Vendor != types.AcceleratorVendorAMD {
		t.Fatalf("the stored vendor is %q", got.Vendor)
	}
	if err := c.verifyStepEvidence(ctx, inc, step, since, "", false); err != nil {
		t.Fatalf("evidence = %v, want it to pass", err)
	}
}

// A signal names the device while a verify step waits: the step then asks that
// the node's report lists it.
func TestVerifyStepReadsTheDeviceThatIsStoredNow(t *testing.T) {
	ctx := context.Background()
	since := time.Now().Add(-time.Minute)
	c, st, inc := verifyEvidenceRig(t, since, nil)
	inc.Target.PCIAddr, inc.Target.GPUIndex = olderSignalPCI, -1
	inc.Vendor = types.AcceleratorVendorNVIDIA
	if err := st.UpsertNode(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAcceleratorReport(ctx, &types.AgentAcceleratorReport{
		Node: "n1", Vendor: types.AcceleratorVendorNVIDIA, ObservedAt: since.Add(verifyDriverClockMargin + time.Second),
		Readiness: types.AcceleratorReadinessReady, DriverVersion: "570.42", RuntimeVersion: "gpu-operator-25.3", TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned,
		Devices: []types.AgentAcceleratorDevice{{ID: "GPU-b", Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	step := &playbook.Step{Name: "verify", Action: "verify.gpu_health"}
	if err := c.verifyStepEvidence(ctx, inc, step, since, "", false); err != nil {
		t.Fatalf("evidence = %v before a signal names the device", err)
	}
	sig := signal(inc.Class, "n1", "GPU-a")
	sig.Target.PCIAddr, sig.Target.GPUIndex = olderSignalPCI, 0
	if err := c.ingest(ctx, sig); err != nil {
		t.Fatal(err)
	}
	if got := mustIncident(t, st, inc.ID); got.Target.GPUUUID != "GPU-a" {
		t.Fatalf("the stored device is %q", got.Target.GPUUUID)
	}
	err := c.verifyStepEvidence(ctx, inc, step, since, "", false)
	if err == nil || !strings.Contains(stepFailureDetail(err), "the affected GPU is missing") {
		t.Fatalf("evidence = %v, want the GPU missing from the report", err)
	}
}

// unreadIncidentStore fails the read of an incident while its verify step
// runs, with the text of a database.
type unreadIncidentStore struct {
	*sqlite.Store
	reads atomic.Int32
}

func (s *unreadIncidentStore) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	inc, err := s.Store.GetIncident(ctx, id)
	if err == nil && inc.State == types.StateExecuting && inc.StepIndex == 1 {
		s.reads.Add(1)
		return nil, errors.New("private database error")
	}
	return inc, err
}

// The verify step cannot read which device the incident has: it does not pass
// on the heartbeat, and at its timeout the incident is handed over in
// KubeNeuron's own words.
func TestVerifyStepDoesNotPassOnAnUnreadIncident(t *testing.T) {
	t.Parallel()
	c, st, sent := executionRig(t, []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "verify", Action: "verify.gpu_health", Timeout: playbook.Duration(verifyStepTimeout)},
		{Name: "uncordon", Action: "platform.uncordon"},
	})
	unread := &unreadIncidentStore{Store: st}
	c.store, c.platform = unread, &basePlatform{}
	register(t, c, "boot-1")
	inc := rigIncident()
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	keepRegistering(t, c, func() string { return "boot-1" })

	got := driveVerify(t, c, st, inc.ID)

	if unread.reads.Load() == 0 {
		t.Fatal("the step did not read the incident; this test checks nothing")
	}
	failedOnVerify(t, st, got, "the step did not finish in time")
	if got.State != types.StateNeedsHuman || !slices.Contains(sent.kinds(), notify.EventNeedsHuman) {
		t.Fatalf("state = %s, notices %v, want a hand-over", got.State, sent.kinds())
	}
	if record := dump(trail(t, st, inc.ID)); strings.Contains(record, "private") || sent.hasMessage("private") {
		t.Fatalf("the hand-over has the store's error text: %s", record)
	}
}

// pollActuator runs hook before each check of a verify step, with its number.
type pollActuator struct {
	refusingActuator
	hook  func(poll int)
	polls int
}

func (a *pollActuator) Healthy(context.Context, types.Node) error {
	a.polls++
	a.hook(a.polls)
	return nil
}

// A verify step of an incident without a device waits for a heartbeat. When a
// signal names the device meanwhile, the step goes on to wait for a report
// that lists it. When none does, the heartbeat is enough.
func TestVerifyStepWaitsForTheDeviceNamedMeanwhile(t *testing.T) {
	poll := verifyStepPoll
	verifyStepPoll = 10 * time.Millisecond
	t.Cleanup(func() { verifyStepPoll = poll })
	for _, tc := range []struct {
		name  string
		named bool
		polls int
	}{
		{"a signal names the device", true, 4},
		{"no signal names the device", false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
			defer stop()
			since := time.Now().Add(-time.Minute)
			c, st, inc := verifyEvidenceRig(t, since, nil)
			inc.Target.PCIAddr, inc.Target.GPUIndex = olderSignalPCI, -1
			inc.Vendor = types.AcceleratorVendorNVIDIA
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			heartbeat := func(at time.Time) {
				if err := st.UpsertNode(ctx, &types.Node{Name: "n1", AgentLastSeen: at}); err != nil {
					t.Error(err)
				}
			}
			report := func(after time.Duration, gpu string) {
				if err := st.UpsertAcceleratorReport(ctx, &types.AgentAcceleratorReport{
					Node: "n1", Vendor: types.AcceleratorVendorNVIDIA, ObservedAt: since.Add(verifyDriverClockMargin + after),
					Readiness: types.AcceleratorReadinessReady, DriverVersion: "570.42", RuntimeVersion: "gpu-operator-25.3", TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned,
					Devices: []types.AgentAcceleratorDevice{{ID: gpu, Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU}},
				}); err != nil {
					t.Error(err)
				}
			}
			heartbeat(since.Add(-time.Second))
			report(time.Second, "GPU-b")
			probe := &pollActuator{hook: func(poll int) {
				switch poll {
				case 1:
					if tc.named {
						sig := signal(inc.Class, "n1", "GPU-a")
						sig.Target.PCIAddr, sig.Target.GPUIndex = olderSignalPCI, 0
						if err := c.ingest(ctx, sig); err != nil {
							t.Error(err)
						}
					}
					heartbeat(time.Now())
				case 4:
					report(2*time.Second, "GPU-a")
				}
			}}
			c.actuator = probe
			result, err := c.verifyStep(ctx, inc, &playbook.Step{Name: "verify", Action: "verify.gpu_health"})
			if err != nil || result == nil || !result.OK {
				t.Fatalf("verify = %+v, %v, want it to pass", result, err)
			}
			if probe.polls != tc.polls {
				t.Fatalf("the step passed at check %d, want %d", probe.polls, tc.polls)
			}
			if named := mustIncident(t, st, inc.ID).Target.GPUUUID == "GPU-a"; named != tc.named {
				t.Fatalf("the stored incident has the device: %t, want %t", named, tc.named)
			}
		})
	}
}
