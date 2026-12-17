// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/storeschema"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type fakeSchemaChecker struct {
	mu  sync.Mutex
	err error
}

func (c *fakeSchemaChecker) CheckSchema(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *fakeSchemaChecker) set(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

type recordingFence struct{ calls []bool }

func (f *recordingFence) SetStoreUnusable(unusable bool) { f.calls = append(f.calls, unusable) }

// syncBuffer is a log sink the test reads while nothing writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// take returns what was logged since the last take.
func (b *syncBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	b.buf.Reset()
	return s
}

func schemaLog() (*slog.Logger, *syncBuffer) {
	sink := &syncBuffer{}
	return slog.New(slog.NewTextHandler(sink, nil)), sink
}

func leaseAnnotations(t *testing.T, client *fake.Clientset) map[string]string {
	t.Helper()
	lease, err := client.CoordinationV1().Leases(testLeaseNamespace).Get(context.Background(), testLease, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return lease.Annotations
}

func testLeaseObject() *coordinationv1.Lease {
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: testLease, Namespace: testLeaseNamespace,
		Annotations: map[string]string{"kubeneuron.io/store-generation": "3"},
	}}
}

// exits records the errors a watch ended the process with.
type exits struct{ errs []error }

func (e *exits) exit(err error) { e.errs = append(e.errs, err) }

// The leader fences its store routes, stops its safety state writes, logs
// once per change, and keeps the mark with its Pod name on the Lease; a store
// that does not answer changes nothing. A store usable again ends the process
// once, still fenced and marked.
func TestStoreSchemaWatchFencesLogsAndMarks(t *testing.T) {
	ctx := context.Background()
	client := fake.NewClientset(testLeaseObject())
	checker := &fakeSchemaChecker{}
	fence := &recordingFence{}
	log, sink := schemaLog()
	ended := &exits{}
	writes := &safetyWrites{}
	w := &storeSchemaWatch{checker: checker, api: fence, log: log, writes: writes, exit: ended.exit,
		mark: &schemaMark{leases: client.CoordinationV1().Leases(testLeaseNamespace), name: testLease, pod: "controller-a"}}

	w.check(ctx)
	if len(fence.calls) != 1 || fence.calls[0] || sink.take() != "" || writes.stopped.Load() {
		t.Fatalf("first read of a usable store: fence %v, want [false], no log and writes on", fence.calls)
	}
	if got := leaseAnnotations(t, client); got[storeschema.Annotation] != "" || got["kubeneuron.io/store-generation"] != "3" {
		t.Fatalf("usable store annotations = %v", got)
	}

	checker.set(store.ErrNoTables)
	w.check(ctx)
	w.check(ctx)
	if want := []bool{false, true}; !slices.Equal(fence.calls, want) {
		t.Fatalf("fence = %v, want %v", fence.calls, want)
	}
	if !writes.stopped.Load() {
		t.Fatal("safety state writes go on after tables were lost")
	}
	if logged := sink.take(); strings.Count(logged, storeschema.LeaderLog(storeschema.NoTables)) != 1 || !strings.Contains(logged, "level=WARN") {
		t.Fatalf("log after tables were lost = %q, want one warning", logged)
	}
	got := leaseAnnotations(t, client)
	if got[storeschema.Annotation] != storeschema.NoTables || got[storeschema.PodAnnotation] != "controller-a" || got["kubeneuron.io/store-generation"] != "3" {
		t.Fatalf("annotations after tables were lost = %v", got)
	}

	checker.set(errors.New("dial tcp: connection refused"))
	w.check(ctx)
	if len(fence.calls) != 2 || sink.take() != "" || leaseAnnotations(t, client)[storeschema.Annotation] != storeschema.NoTables {
		t.Fatalf("an unreachable store changed the fence %v or the mark", fence.calls)
	}

	checker.set(&store.SchemaHeadError{Found: 40, Opened: 41})
	w.check(ctx)
	if !fence.calls[len(fence.calls)-1] || leaseAnnotations(t, client)[storeschema.Annotation] != storeschema.OtherVersion+"/40/41" {
		t.Fatalf("another head: fence %v, annotations %v", fence.calls, leaseAnnotations(t, client))
	}
	if logged := sink.take(); !strings.Contains(logged, storeschema.LeaderLog(storeschema.OtherVersion+"/40/41")) {
		t.Fatalf("log for another head = %q", logged)
	}

	if len(ended.errs) != 0 {
		t.Fatalf("exit while the store is unusable: %v", ended.errs)
	}

	fenced := len(fence.calls)
	checker.set(nil)
	w.check(ctx)
	w.check(ctx)
	if len(ended.errs) != 1 || !errors.Is(ended.errs[0], errStoreUsableAgain) {
		t.Fatalf("exits when usable again = %v, want one errStoreUsableAgain", ended.errs)
	}
	if len(fence.calls) != fenced || !writes.stopped.Load() {
		t.Fatalf("usable again before the exit: fence %v, writes stopped %v", fence.calls, writes.stopped.Load())
	}
	if logged := sink.take(); strings.Count(logged, storeschema.LeaderRestartLog) != 1 || strings.Count(logged, "\n") != 1 || !strings.Contains(logged, "level=ERROR") {
		t.Fatalf("log when usable again = %q, want one error line", logged)
	}
	got = leaseAnnotations(t, client)
	if got[storeschema.Annotation] != storeschema.OtherVersion+"/40/41" || got["kubeneuron.io/store-generation"] != "3" {
		t.Fatalf("annotations at the exit: %v", got)
	}

	// The next leader's first read removes the mark.
	next := &storeSchemaWatch{checker: checker, api: &recordingFence{}, log: log, writes: &safetyWrites{}, exit: ended.exit,
		mark: &schemaMark{leases: client.CoordinationV1().Leases(testLeaseNamespace), name: testLease, pod: "controller-b"}}
	next.check(ctx)
	got = leaseAnnotations(t, client)
	if _, ok := got[storeschema.Annotation]; ok {
		t.Fatalf("mark left after the next leader read a usable store: %v", got)
	}
	if _, ok := got[storeschema.PodAnnotation]; ok || got["kubeneuron.io/store-generation"] != "3" || len(ended.errs) != 1 || sink.take() != "" {
		t.Fatalf("annotations after the next leader read a usable store: %v", got)
	}
}

// Once stopped, safety state writes, with or without their audit event, are
// refused before they reach the store.
func TestSafetyWritesStop(t *testing.T) {
	ctx := context.Background()
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	writes := &safetyWrites{runtimeStore: st}
	if err := writes.SaveSafetyState(ctx, "cooldowns", []byte(`{"a":"2030-01-01T00:00:00Z"}`)); err != nil {
		t.Fatal(err)
	}
	event := &types.OperationalAuditEvent{Kind: types.ResourceAutomationPause, ResourceID: types.AutomationPauseResource,
		Time: time.Now().UTC(), Actor: "alice", Action: "pause"}
	if err := writes.SaveSafetyStateWithAudit(ctx, "pause", []byte(`{"paused":true}`), event); err != nil {
		t.Fatal(err)
	}

	writes.stop()
	if err := writes.SaveSafetyState(ctx, "cooldowns", []byte(`{}`)); !errors.Is(err, errSafetyWritesStopped) {
		t.Fatalf("write after stop = %v", err)
	}
	if err := writes.SaveSafetyStateWithAudit(ctx, "pause", []byte(`{"paused":false}`), event); !errors.Is(err, errSafetyWritesStopped) {
		t.Fatalf("audited write after stop = %v", err)
	}
	for kind, want := range map[string]string{"cooldowns": `{"a":"2030-01-01T00:00:00Z"}`, "pause": `{"paused":true}`} {
		if got, err := st.LoadSafetyState(ctx, kind); err != nil || string(got) != want {
			t.Fatalf("%s after stop = %s, %v; want %s", kind, got, err, want)
		}
	}
}

// A Lease that does not exist yet, or a write that loses to a renewal, is
// marked on a later read, without a warning for the missing Lease.
func TestStoreSchemaWatchMarksALaterLeaseAndRetriesConflicts(t *testing.T) {
	ctx := context.Background()
	client := fake.NewClientset()
	checker := &fakeSchemaChecker{err: store.ErrNoTables}
	log, sink := schemaLog()
	w := &storeSchemaWatch{checker: checker, api: &recordingFence{}, log: log, exit: (&exits{}).exit,
		mark: &schemaMark{leases: client.CoordinationV1().Leases(testLeaseNamespace), name: testLease, pod: "controller-a"}}
	w.check(ctx)
	if logged := sink.take(); strings.Contains(logged, "Lease") {
		t.Fatalf("missing Lease logged: %q", logged)
	}

	if _, err := client.CoordinationV1().Leases(testLeaseNamespace).Create(ctx, testLeaseObject(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	conflicts := 0
	client.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts < 2 {
			conflicts++
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, testLease, errors.New("renewed"))
		}
		return false, nil, nil
	})
	w.check(ctx)
	if conflicts != 2 || leaseAnnotations(t, client)[storeschema.Annotation] != storeschema.NoTables {
		t.Fatalf("after %d conflicts the annotations are %v", conflicts, leaseAnnotations(t, client))
	}
	if logged := sink.take(); logged != "" {
		t.Fatalf("a marked Lease logged %q", logged)
	}

	// A write that keeps failing is logged and tried again on the next read.
	client.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, testLease, errors.New("denied"))
	})
	checker.set(&store.SchemaHeadError{Found: 40, Opened: 41})
	w.check(ctx)
	if logged := sink.take(); !strings.Contains(logged, "Marking the workflow store schema on the controller Lease failed") {
		t.Fatalf("failed mark log = %q", logged)
	}
	if w.marked {
		t.Fatal("a failed mark counts as written")
	}
}

// A usable store with no Lease reads the Lease once: there is no mark to
// remove, and later reads of the same store do not ask again. A mark found
// later is still written once the Lease exists, and the next leader removes
// it.
func TestStoreSchemaWatchReadsAMissingLeaseOnceWhenThereIsNoMark(t *testing.T) {
	ctx := context.Background()
	client := fake.NewClientset()
	leaseCalls := func() int {
		n := 0
		for _, action := range client.Actions() {
			if action.GetResource().Resource == "leases" {
				n++
			}
		}
		return n
	}
	checker := &fakeSchemaChecker{}
	ended := &exits{}
	log, sink := schemaLog()
	w := &storeSchemaWatch{checker: checker, api: &recordingFence{}, log: log, exit: ended.exit,
		mark: &schemaMark{leases: client.CoordinationV1().Leases(testLeaseNamespace), name: testLease, pod: "controller-a"}}

	w.check(ctx)
	if got := leaseCalls(); got != 1 {
		t.Fatalf("first read of a usable store made %d Lease calls, want 1", got)
	}
	for range 3 {
		w.check(ctx)
	}
	if got := leaseCalls(); got != 1 {
		t.Fatalf("later reads of a usable store with no Lease made %d more Lease calls, want 0", got-1)
	}

	if _, err := client.CoordinationV1().Leases(testLeaseNamespace).Create(ctx, testLeaseObject(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	checker.set(store.ErrNoTables)
	w.check(ctx)
	if got := leaseAnnotations(t, client); got[storeschema.Annotation] != storeschema.NoTables || got[storeschema.PodAnnotation] != "controller-a" {
		t.Fatalf("annotations after tables were lost = %v", got)
	}

	checker.set(nil)
	w.check(ctx)
	if len(ended.errs) != 1 {
		t.Fatalf("exits when usable again = %v, want one", ended.errs)
	}
	next := &storeSchemaWatch{checker: checker, api: &recordingFence{}, log: log, exit: ended.exit,
		mark: &schemaMark{leases: client.CoordinationV1().Leases(testLeaseNamespace), name: testLease, pod: "controller-b"}}
	next.check(ctx)
	got := leaseAnnotations(t, client)
	if _, ok := got[storeschema.Annotation]; ok {
		t.Fatalf("mark left after the next leader read a usable store: %v", got)
	}
	if _, ok := got[storeschema.PodAnnotation]; ok || got["kubeneuron.io/store-generation"] != "3" {
		t.Fatalf("annotations after the next leader read a usable store: %v", got)
	}
	if logged := sink.take(); strings.Contains(logged, "Lease") {
		t.Fatalf("Lease logged: %q", logged)
	}
}

// The first read happens before watchStoreSchema returns, so the leader
// never serves a store route before it knows the schema. A store without a
// check is not watched.
func TestWatchStoreSchemaReadsBeforeReturning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log, _ := schemaLog()
	fence := &recordingFence{}
	watchStoreSchema(ctx, struct{}{}, fence, nil, nil, nil, log)
	if len(fence.calls) != 0 {
		t.Fatalf("a store without a check set the fence: %v", fence.calls)
	}
	watchStoreSchema(ctx, &fakeSchemaChecker{err: store.ErrNoTables}, fence, nil, nil, nil, log)
	if len(fence.calls) != 1 || !fence.calls[0] {
		t.Fatalf("fence after watchStoreSchema = %v, want [true]", fence.calls)
	}
}

// The standby is not ready while its store answers without its schema, logs
// once per change, and leaves a store that does not answer to the ping.
func TestStandbySchemaCheck(t *testing.T) {
	ctx := context.Background()
	checker := &fakeSchemaChecker{}
	log, sink := schemaLog()
	c := &standbySchemaCheck{checker: checker, log: log}
	if err := c.check(ctx); err != nil || sink.take() != "" {
		t.Fatalf("usable store: %v", err)
	}
	checker.set(store.ErrNoTables)
	for range 3 {
		if err := c.check(ctx); !errors.Is(err, store.ErrNoTables) {
			t.Fatalf("emptied database: %v, want ErrNoTables", err)
		}
	}
	if logged := sink.take(); strings.Count(logged, strconv.Quote(storeschema.StandbyLog(storeschema.NoTables))) != 1 {
		t.Fatalf("standby log = %q, want one line", logged)
	}
	checker.set(errors.New("dial tcp: connection refused"))
	if err := c.check(ctx); err != nil || sink.take() != "" {
		t.Fatalf("unreachable store: %v, want nil and no log", err)
	}
	checker.set(&store.SchemaHeadError{Found: 9, Opened: 8})
	if err := c.check(ctx); err == nil || !strings.Contains(sink.take(), storeschema.StandbyLog(storeschema.OtherVersion+"/9/8")) {
		t.Fatalf("another head: %v", err)
	}
	checker.set(nil)
	if err := c.check(ctx); err != nil || !strings.Contains(sink.take(), storeschema.StandbyUsableLog) {
		t.Fatalf("usable again: %v", err)
	}
}
