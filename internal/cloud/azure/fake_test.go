// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	aks "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"
)

const (
	testSub     = "11111111-2222-3333-4444-555555555555"
	testRG      = "ml"
	testCluster = "training"
	testNodeRG  = "MC_ml_training_eastus"
	testPool    = "gpu"
	testVMSS    = "aks-gpu-12345678-vmss"
)

func testInstance(i int) string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/mc_ml_training_eastus/providers/Microsoft.Compute/virtualMachineScaleSets/%s/virtualMachines/%d", testSub, testVMSS, i)
}

func testMachine(i int) machine {
	return machine{
		Name:       fmt.Sprintf("%s%06s", testVMSS, strconv.FormatInt(int64(i), 36)),
		ResourceID: strings.Replace(testInstance(i), "mc_ml_training_eastus", testNodeRG, 1),
	}
}

// fakeAKS is one agent pool of one cluster. A grown pool gets a new machine;
// a deleted machine shrinks it, unless shrinkOnDelete is off.
//
// Each request AKS accepts is an operation, and the fake answers once it has
// ended, as the SDK's poll does. A plain fake applies it in one step. An
// honest one keeps the order the live AKS runs showed: a grow shows its size
// and tags at once, the pool Scaling, then its machine, then the pool
// Succeeded; a delete keeps the pool Updating with the machine listed, then
// the machine goes, and only then the size, so one that answers late has
// lost its machine before it answers. An operation whose answer is lost
// runs on, and every read of the pool or its machines moves it on. No live
// run sent a request while one ran, so what AKS answers it is not
// modelled: a scenario that sends one fails.
type fakeAKS struct {
	honest      bool
	zones       []string
	count       int32
	autoscaling bool
	state       string
	tags        map[string]string
	version     int
	machines    []machine
	next        int

	growErr      error
	growsMachine bool
	// lateMachine, with growsMachine off, lists the new machine of a grown
	// pool only at this read of its machines after the grow: the resize was
	// answered as done before it was listed.
	lateMachine int
	// hold leaves the next growth running, the pool Scaling with no new
	// machine, until Deliver, and answers it.
	hold bool
	// lose fails the answer of the next request AKS accepted, a write or a
	// delete: a plain fake has applied it, an honest one leaves it running.
	lose      bool
	requests  int
	deleteErr error
	// closeErr fails the next write that keeps the pool's size, as a lost
	// update of its tags does.
	closeErr       error
	shrinkOnDelete bool
	// slowDelete leaves the next delete running, the pool Updating, until
	// finishDeletes, and fails its answer, as a poll that runs out of time
	// does. A plain fake still lists the machine; an honest one no longer
	// does, as the live runs showed its Node gone long before the delete
	// answered.
	slowDelete     bool
	permissions    []permission
	permissionsErr error
	// onMachines, when set, is called on each read of the pool's machines;
	// an error it returns fails that read.
	onMachines func() error

	// running is the operation AKS still runs; reads is how many reads it
	// has been seen by since its last step.
	running *operation
	reads   int

	calls []string
}

// readsPerStep is how many reads of an honest fake see each step of a
// running operation.
const readsPerStep = 2

// operation is a request AKS accepted and still runs: the steps it has
// left. A held one moves on only when it is finished.
type operation struct {
	steps []func()
	held  bool
}

// newHonestAKS is newFakeAKS in the order the live AKS runs showed.
func newHonestAKS(n int) *fakeAKS {
	f := newFakeAKS(n)
	f.honest = true
	return f
}

// fakeModes are the fakes a scenario that sends requests runs against.
var fakeModes = []struct {
	name string
	new  func(n int) *fakeAKS
}{{"plain", newFakeAKS}, {"honest", newHonestAKS}}

// inModes runs a scenario against each of fakeModes; newFake makes its fake.
func inModes(t *testing.T, scenario func(t *testing.T, newFake func(n int) *fakeAKS)) {
	t.Helper()
	for _, mode := range fakeModes {
		t.Run(mode.name, func(t *testing.T) { scenario(t, mode.new) })
	}
}

// whileBusy repeats call while the pool is busy with an operation the fake
// runs on, as the controller retries a step; on a plain fake, which runs
// none, it is one call. A pool held busy stays so.
func whileBusy(f *fakeAKS, call func() error) error {
	for range 20 {
		err := call()
		settles := f.running == nil && strings.EqualFold(f.state, "Succeeded") || f.running != nil && !f.running.held
		if err == nil || !strings.Contains(err.Error(), "is busy") || !settles {
			return err
		}
	}
	return errors.New("the pool stayed busy")
}

func newFakeAKS(n int) *fakeAKS {
	f := &fakeAKS{count: int32(n), state: "Succeeded", tags: map[string]string{"team": "ml"}, growsMachine: true, shrinkOnDelete: true, next: n}
	for i := range n {
		f.machines = append(f.machines, testMachine(i))
	}
	return f
}

func (f *fakeAKS) NodeResourceGroup(context.Context) (string, error) { return testNodeRG, nil }

func (f *fakeAKS) Pool(_ context.Context, name string) (pool, error) {
	if name != testPool {
		return pool{}, errors.New("no such pool")
	}
	defer f.read()
	return pool{Zones: f.zones, Count: f.count, Autoscaling: f.autoscaling, ProvisioningState: f.state, Tags: maps.Clone(f.tags),
		ETag: strconv.Itoa(f.version), raw: aks.AgentPool{Properties: &aks.ManagedClusterAgentPoolProfileProperties{}}}, nil
}

func (f *fakeAKS) Machines(_ context.Context, name string) ([]machine, error) {
	if name != testPool {
		return nil, errors.New("no such pool")
	}
	defer f.read()
	if f.onMachines != nil {
		if err := f.onMachines(); err != nil {
			return nil, err
		}
	}
	if f.lateMachine > 0 && int32(len(f.machines)) < f.count {
		if f.lateMachine--; f.lateMachine == 0 {
			f.addMachine()
		}
	}
	return append([]machine(nil), f.machines...), nil
}

// read moves the running operation of an honest fake on, one step every
// readsPerStep reads.
func (f *fakeAKS) read() {
	if !f.honest || f.running == nil || f.running.held {
		return
	}
	if f.reads++; f.reads < readsPerStep {
		return
	}
	f.reads = 0
	f.running.steps[0]()
	if f.running.steps = f.running.steps[1:]; len(f.running.steps) == 0 {
		f.running = nil
	}
}

// run starts an operation AKS accepted and answers it: once it has ended,
// unless it is held or its answer is lost. A plain fake applies an
// operation whose answer is lost; an honest one leaves it running.
func (f *fakeAKS) run(op *operation, failed error) error {
	f.running, f.reads = op, 0
	switch {
	case op.held:
	case f.lose && f.honest:
	default:
		f.finish()
	}
	if failed != nil {
		return failed
	}
	if f.lose {
		f.lose = false
		return errors.New("context deadline exceeded")
	}
	return nil
}

// busy fails a scenario that sends an honest fake a request while an
// operation runs on the pool; a plain fake drops the running one instead.
func (f *fakeAKS) busy() {
	if f.honest && f.running != nil {
		panic("fakeAKS: a request while an operation runs on the pool; the live AKS runs showed no answer to model")
	}
}

// failRunning ends the running operation as failed, where it got to.
func (f *fakeAKS) failRunning() {
	f.running, f.state = nil, "Failed"
}

// finish ends the running operation.
func (f *fakeAKS) finish() {
	if f.running == nil {
		return
	}
	for _, step := range f.running.steps {
		step()
	}
	f.running = nil
}

func (f *fakeAKS) WritePool(_ context.Context, name string, p pool, count int32, tags map[string]string) error {
	f.calls = append(f.calls, fmt.Sprintf("write count=%d tag=%q", count, tags[replacingTag]))
	f.busy()
	if p.ETag != strconv.Itoa(f.version) {
		return errors.New("412 precondition failed")
	}
	if tags["team"] != "ml" {
		return errors.New("write dropped a tag it did not own")
	}
	if count == f.count && f.closeErr != nil {
		err := f.closeErr
		f.closeErr = nil
		return err
	}
	grows := count > f.count
	if grows {
		f.requests++
	}
	if grows && f.growErr != nil {
		f.state, f.count, f.tags = "Failed", count, maps.Clone(tags)
		f.version++
		return f.growErr
	}
	op := &operation{held: grows && f.hold}
	if grows {
		f.hold = false
	}
	scales := op.held || f.honest && count != f.count
	if scales {
		f.state = "Scaling"
	}
	for range max(count-f.count, 0) {
		if f.growsMachine {
			op.steps = append(op.steps, f.addMachine)
		}
	}
	if scales {
		op.steps = append(op.steps, func() { f.state = "Succeeded"; f.version++ })
	}
	f.count, f.tags = count, maps.Clone(tags)
	f.version++
	return f.run(op, nil)
}

func (f *fakeAKS) addMachine() {
	f.machines = append(f.machines, testMachine(f.next))
	f.next++
	f.version++
}

// The cloudtest.SuccessorCloud hooks.
func (f *fakeAKS) HoldNextRequest() { f.hold = true }
func (f *fakeAKS) LoseNextAnswer()  { f.lose = true }
func (f *fakeAKS) Requests() int    { return f.requests }
func (f *fakeAKS) Size() int        { return int(f.count) }
func (f *fakeAKS) Deliver() {
	if f.running != nil && f.running.held {
		f.finish()
	}
}

func (f *fakeAKS) DeleteMachines(_ context.Context, name string, names []string) error {
	f.calls = append(f.calls, "delete "+strings.Join(names, ","))
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.busy()
	var listed int32
	for _, n := range names {
		if slices.ContainsFunc(f.machines, func(m machine) bool { return m.Name == n }) {
			listed++
		}
	}
	unlist := func() {
		f.machines = slices.DeleteFunc(f.machines, func(m machine) bool { return slices.Contains(names, m.Name) })
		f.version++
	}
	shrink := func() {
		if f.shrinkOnDelete {
			f.count -= listed
		}
		f.version++
	}
	op := &operation{held: f.slowDelete, steps: []func(){func() { unlist(); shrink() }}}
	if f.honest {
		op.steps = []func(){unlist, shrink}
	}
	if op.held || f.honest {
		f.state = "Updating"
		f.version++
		op.steps = append(op.steps, func() { f.state = "Succeeded" })
	}
	var failed error
	if f.slowDelete {
		f.slowDelete, failed = false, errors.New("context deadline exceeded")
		if f.honest {
			op.steps[0]()
			op.steps = op.steps[1:]
		}
	}
	return f.run(op, failed)
}

// finishDeletes ends the delete left running by slowDelete.
func (f *fakeAKS) finishDeletes() { f.finish() }

func (f *fakeAKS) Permissions(_ context.Context, scope string) ([]permission, error) {
	if !strings.HasSuffix(scope, "/managedClusters/"+testCluster+"/agentPools/"+testPool) {
		return nil, fmt.Errorf("unexpected scope %s", scope)
	}
	if f.permissionsErr != nil {
		return nil, f.permissionsErr
	}
	return f.permissions, nil
}

// armFailure is an ARM error response with an outer and inner code.
func armFailure(outer, inner string) error {
	body := fmt.Sprintf(`{"error":{"code":%q,"message":"scale failed","details":[{"code":%q,"message":"cores quota"}]}}`, outer, inner)
	req, _ := http.NewRequest(http.MethodPut, "https://management.azure.com/x", nil)
	return runtime.NewResponseError(&http.Response{
		StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewBufferString(body)), Request: req,
	})
}

// armAnswer is an ARM error response with the given status and code.
func armAnswer(status int, code string) error {
	body := fmt.Sprintf(`{"error":{"code":%q,"message":"read failed"}}`, code)
	req, _ := http.NewRequest(http.MethodGet, "https://management.azure.com/x", nil)
	return runtime.NewResponseError(&http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewBufferString(body)), Request: req,
	})
}

// armDenied is ARM's refusal of the permissions read, the subscription in its
// URL and message as Azure sends them.
func armDenied() error {
	body := `{"error":{"code":"AuthorizationFailed","message":"The client does not have authorization over scope '/subscriptions/` + testSub + `'."}}`
	req, _ := http.NewRequest(http.MethodGet, "https://management.azure.com/subscriptions/"+testSub+"/providers/Microsoft.Authorization/permissions", nil)
	return runtime.NewResponseError(&http.Response{
		StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewBufferString(body)), Request: req,
	})
}

func testProvider(f *fakeAKS) *Provider {
	return newWithAPI(settings{subscription: testSub, resourceGroup: testRG, cluster: testCluster}, f)
}
