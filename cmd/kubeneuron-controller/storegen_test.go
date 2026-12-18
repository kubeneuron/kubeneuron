// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/internal/storegen"
	"github.com/kubeneuron/kubeneuron/internal/storeschema"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const testLeaseNamespace, testLease = "kube-neuron", "fleet-controller"

type generationStore interface {
	store.Store
	safety.StateStore
	CreateSafetyState(ctx context.Context, kind string, payload []byte) ([]byte, error)
	ReplaceSafetyState(ctx context.Context, kind string, old, payload []byte) (bool, error)
}

type countingNotifier struct {
	mu     sync.Mutex
	events []notify.NotifyEvent
}

func (n *countingNotifier) Notify(_ context.Context, ev notify.NotifyEvent) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, ev)
	return nil
}

func (n *countingNotifier) RequestApproval(context.Context, *types.Incident, string) error {
	return nil
}

func (n *countingNotifier) storeOlder() int {
	return n.count(notify.EventStoreOlder, notify.StoreOlderMessage)
}

func (n *countingNotifier) storeOther() int {
	return n.count(notify.EventStoreOther, notify.StoreOtherMessage)
}

func (n *countingNotifier) count(kind notify.EventKind, message string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, ev := range n.events {
		if ev.Kind == kind && ev.Message == message {
			count++
		}
	}
	return count
}

// start runs what a controller does with the store generation when it
// starts or becomes leader, and returns its gate.
func start(t *testing.T, st generationStore, client *fake.Clientset, notifier notify.Notifier) *safety.Gate {
	t.Helper()
	gate, err := startGate(st, client, notifier)
	if err != nil {
		t.Fatal(err)
	}
	return gate
}

func startGate(st generationStore, client *fake.Clientset, notifier notify.Notifier) (*safety.Gate, error) {
	return startGateLog(st, client, notifier, io.Discard)
}

func startGateLog(st generationStore, client *fake.Clientset, notifier notify.Notifier, w io.Writer) (*safety.Gate, error) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(w, nil))
	gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1})
	if err := gate.RestoreAndPersist(ctx, st, log); err != nil {
		return nil, err
	}
	ctrl := controller.New(st, nil, nil, gate, nil, nil, nil, notifier, log)
	tracker := storegen.New(st, client.CoordinationV1().Leases(testLeaseNamespace), testLease, nil)
	return gate, checkStoreGeneration(ctx, tracker, ctrl, log)
}

// copyRows is a backup of the rows the store ID, the store generation and
// the pause live in; putting them back is a restore.
type copyRows map[string][]byte

func backup(t *testing.T, st generationStore) copyRows {
	t.Helper()
	rows := copyRows{}
	for _, kind := range []string{"store_identity", "store_generation", "pause"} {
		payload, err := st.LoadSafetyState(context.Background(), kind)
		if err != nil {
			t.Fatal(err)
		}
		rows[kind] = payload
	}
	return rows
}

func restore(t *testing.T, st generationStore, rows copyRows) {
	t.Helper()
	for kind, payload := range rows {
		if payload == nil && kind == "store_identity" {
			continue
		}
		if payload == nil {
			payload = []byte(`{"paused":false}`)
			if kind == "store_generation" {
				payload = []byte("0")
			}
		}
		if err := st.SaveSafetyState(context.Background(), kind, payload); err != nil {
			t.Fatal(err)
		}
	}
}

func testStoreGeneration(t *testing.T, open func(t *testing.T) generationStore) {
	ctx := context.Background()

	t.Run("first installation, restarts and a change of leader", func(t *testing.T) {
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		for range 3 {
			if gate := start(t, st, client, notifier); gate.Paused() {
				t.Fatal("paused without an older store")
			}
		}
		if n := notifier.storeOlder(); n != 0 {
			t.Fatalf("%d notices, want none", n)
		}
	})

	t.Run("upgrade from a version without the copy", func(t *testing.T) {
		st, notifier := open(t), &countingNotifier{}
		holder := "controller-0"
		client := fake.NewClientset(&coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: testLease, Namespace: testLeaseNamespace},
			Spec:       coordinationv1.LeaseSpec{HolderIdentity: &holder},
		})
		if gate := start(t, st, client, notifier); gate.Paused() || notifier.storeOlder() != 0 {
			t.Fatal("upgrade paused automation")
		}
	})

	// The Lease is owned by the installation and deleted with it, so a new
	// installation of the same name with a clean store finds no copy.
	t.Run("reinstall after the Lease went with the installation", func(t *testing.T) {
		st, notifier := open(t), &countingNotifier{}
		start(t, st, fake.NewClientset(), notifier)
		if gate := start(t, st, fake.NewClientset(), notifier); gate.Paused() || notifier.storeOlder() != 0 {
			t.Fatal("a missing copy paused automation")
		}
	})

	t.Run("older store pauses once until resume", func(t *testing.T) {
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		start(t, st, client, notifier)
		rows := backup(t, st)
		start(t, st, client, notifier)

		restore(t, st, rows)
		gate := start(t, st, client, notifier)
		if !gate.Paused() || !gate.PausedForOlderStore() || notifier.storeOlder() != 1 {
			t.Fatalf("after restore: paused=%v older=%v notices=%d", gate.Paused(), gate.PausedForOlderStore(), notifier.storeOlder())
		}
		// A restart before resume keeps the pause and sends nothing more.
		gate = start(t, st, client, notifier)
		if !gate.PausedForOlderStore() || notifier.storeOlder() != 1 {
			t.Fatalf("restart after restore: older=%v notices=%d", gate.PausedForOlderStore(), notifier.storeOlder())
		}
		if err := gate.SetPaused(ctx, false, "alice"); err != nil {
			t.Fatal(err)
		}
		if gate = start(t, st, client, notifier); gate.Paused() || notifier.storeOlder() != 1 {
			t.Fatalf("after resume: paused=%v notices=%d", gate.Paused(), notifier.storeOlder())
		}
	})

	t.Run("a stop after the pause and before the generation is raised", func(t *testing.T) {
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		start(t, st, client, notifier)
		rows := backup(t, st)
		start(t, st, client, notifier)
		restore(t, st, rows)
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1})
		if err := gate.RestoreAndPersist(ctx, st, log); err != nil {
			t.Fatal(err)
		}
		if err := controller.New(st, nil, nil, gate, nil, nil, nil, notifier, log).PauseForOlderStore(ctx); err != nil {
			t.Fatal(err)
		}
		// The store is still behind its copy; the next start pauses again
		// but sends no second notice.
		if gate = start(t, st, client, notifier); !gate.PausedForOlderStore() || notifier.storeOlder() != 1 {
			t.Fatalf("older=%v notices=%d", gate.PausedForOlderStore(), notifier.storeOlder())
		}
	})

	// The store of another installation was used further than this one: its
	// generation is higher, so only its ID tells it apart.
	t.Run("another installation's store pauses with its own reason once until resume", func(t *testing.T) {
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		start(t, st, client, notifier)
		other := open(t)
		otherClient := fake.NewClientset()
		for range 5 {
			start(t, other, otherClient, notifier)
		}
		gate := start(t, other, client, notifier)
		if !gate.Paused() || !gate.PausedForOtherStore() || gate.PausedForOlderStore() || notifier.storeOther() != 1 || notifier.storeOlder() != 0 {
			t.Fatalf("other store: paused=%v other=%v older=%v notices other=%d older=%d",
				gate.Paused(), gate.PausedForOtherStore(), gate.PausedForOlderStore(), notifier.storeOther(), notifier.storeOlder())
		}
		gate = start(t, other, client, notifier)
		if !gate.PausedForOtherStore() || notifier.storeOther() != 1 {
			t.Fatalf("restart: other=%v notices=%d", gate.PausedForOtherStore(), notifier.storeOther())
		}
		if err := gate.SetPaused(ctx, false, "alice"); err != nil {
			t.Fatal(err)
		}
		if gate = start(t, other, client, notifier); gate.Paused() || notifier.storeOther() != 1 {
			t.Fatalf("after resume: paused=%v notices=%d", gate.Paused(), notifier.storeOther())
		}
		// The copy is now the other store's: the first store is the other
		// one in turn.
		if gate = start(t, st, client, notifier); !gate.PausedForOtherStore() || gate.PausedForOlderStore() || notifier.storeOther() != 2 || notifier.storeOlder() != 0 {
			t.Fatalf("first store back: other=%v older=%v notices other=%d older=%d",
				gate.PausedForOtherStore(), gate.PausedForOlderStore(), notifier.storeOther(), notifier.storeOlder())
		}
	})

	// A store written by a release without the ID, used further than the
	// copy says, is compared by generation only and is not paused.
	t.Run("a store without an ID ahead of a copy with an ID runs", func(t *testing.T) {
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		start(t, st, client, notifier)
		start(t, st, client, notifier)
		ahead := open(t)
		if err := ahead.SaveSafetyState(ctx, "store_generation", []byte("9")); err != nil {
			t.Fatal(err)
		}
		gate := start(t, ahead, client, notifier)
		if gate.Paused() || notifier.storeOlder() != 0 || notifier.storeOther() != 0 {
			t.Fatalf("paused=%v notices older=%d other=%d", gate.Paused(), notifier.storeOlder(), notifier.storeOther())
		}
		id, err := ahead.LoadSafetyState(ctx, "store_identity")
		if err != nil {
			t.Fatal(err)
		}
		lease, err := client.CoordinationV1().Leases(testLeaseNamespace).Get(ctx, testLease, metav1.GetOptions{})
		if err != nil || len(id) == 0 || lease.Annotations[storegen.IDAnnotation] != string(id) {
			t.Fatalf("store ID %q, lease %v, %v", id, lease, err)
		}
	})

	// A store that has no ID yet, such as an empty one, is compared by
	// generation only.
	t.Run("an empty store under a copy with an ID is older, not other", func(t *testing.T) {
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		start(t, st, client, notifier)
		start(t, st, client, notifier)
		gate := start(t, open(t), client, notifier)
		if !gate.PausedForOlderStore() || gate.PausedForOtherStore() || notifier.storeOlder() != 1 || notifier.storeOther() != 0 {
			t.Fatalf("older=%v other=%v notices older=%d other=%d",
				gate.PausedForOlderStore(), gate.PausedForOtherStore(), notifier.storeOlder(), notifier.storeOther())
		}
	})

	// A version without IDs (rolled back to) writes only the generation;
	// the ID it leaves on the Lease is still checked after the upgrade.
	t.Run("a copy written by a version without IDs keeps the ID", func(t *testing.T) {
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		start(t, st, client, notifier)
		leases := client.CoordinationV1().Leases(testLeaseNamespace)
		lease, err := leases.Get(ctx, testLease, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		id := lease.Annotations[storegen.IDAnnotation]
		lease.Annotations[storegen.Annotation] = "40"
		if _, err := leases.Update(ctx, lease, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		other := open(t)
		start(t, other, fake.NewClientset(), notifier)
		if gate := start(t, other, client, notifier); !gate.PausedForOtherStore() || id == "" {
			t.Fatalf("other=%v, lease ID %q", gate.PausedForOtherStore(), id)
		}
	})

	// A copy of the ID that is not a valid ID is left out: the generations
	// are still compared, one warning names the annotation but not its
	// value, and the copy takes the store's ID again.
	t.Run("a malformed ID copy is left out and replaced", func(t *testing.T) {
		const bad = "zz-not-a-store-id"
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		start(t, st, client, notifier)
		rows := backup(t, st)
		start(t, st, client, notifier)
		leases := client.CoordinationV1().Leases(testLeaseNamespace)
		spoil := func() {
			t.Helper()
			lease, err := leases.Get(ctx, testLease, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			lease.Annotations[storegen.IDAnnotation] = bad
			if _, err := leases.Update(ctx, lease, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		startLogged := func() *safety.Gate {
			t.Helper()
			var buf bytes.Buffer
			gate, err := startGateLog(st, client, notifier, &buf)
			if err != nil {
				t.Fatal(err)
			}
			out := buf.String()
			warning := `level=WARN msg="Cannot tell whether this is the workflow store this controller last used; not pausing for another store" err="annotation ` +
				storegen.IDAnnotation + ` is not a 128-bit hex value"`
			if strings.Count(out, warning) != 1 || strings.Count(out, storegen.IDAnnotation) != 1 || strings.Contains(out, bad) {
				t.Fatalf("log:\n%s", out)
			}
			return gate
		}
		leaseID := func() string {
			t.Helper()
			lease, err := leases.Get(ctx, testLease, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			return lease.Annotations[storegen.IDAnnotation]
		}
		id, err := st.LoadSafetyState(ctx, "store_identity")
		if err != nil || len(id) == 0 {
			t.Fatalf("store ID %q, %v", id, err)
		}

		spoil()
		if gate := startLogged(); gate.Paused() || notifier.storeOlder() != 0 || notifier.storeOther() != 0 {
			t.Fatalf("current store: paused=%v notices older=%d other=%d", gate.Paused(), notifier.storeOlder(), notifier.storeOther())
		}
		if got := leaseID(); got != string(id) {
			t.Fatalf("lease ID %q, want the store's", got)
		}

		restore(t, st, rows)
		spoil()
		gate := startLogged()
		if !gate.PausedForOlderStore() || gate.PausedForOtherStore() || notifier.storeOlder() != 1 || notifier.storeOther() != 0 {
			t.Fatalf("older store: older=%v other=%v notices older=%d other=%d",
				gate.PausedForOlderStore(), gate.PausedForOtherStore(), notifier.storeOlder(), notifier.storeOther())
		}
		if got := leaseID(); got != string(id) {
			t.Fatalf("lease ID %q, want the store's", got)
		}

		// With the copy replaced, the next start compares the IDs again.
		other := open(t)
		start(t, other, fake.NewClientset(), notifier)
		if gate := start(t, other, client, notifier); !gate.PausedForOtherStore() || notifier.storeOther() != 1 {
			t.Fatalf("another store after the copy was replaced: other=%v notices=%d", gate.PausedForOtherStore(), notifier.storeOther())
		}
	})

	// A copy of the generation that is not a number is left out: one
	// warning quotes the value but holds no ID, the next raise replaces the
	// copy, and the IDs are still compared.
	t.Run("a generation copy that is not a number is left out and replaced", func(t *testing.T) {
		const bad = "not-a-number"
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		start(t, st, client, notifier)
		leases := client.CoordinationV1().Leases(testLeaseNamespace)
		spoil := func() {
			t.Helper()
			lease, err := leases.Get(ctx, testLease, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			lease.Annotations[storegen.Annotation] = bad
			if _, err := leases.Update(ctx, lease, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		id, err := st.LoadSafetyState(ctx, "store_identity")
		if err != nil || len(id) == 0 {
			t.Fatalf("store ID %q, %v", id, err)
		}

		spoil()
		var buf bytes.Buffer
		gate, err := startGateLog(st, client, notifier, &buf)
		if err != nil {
			t.Fatal(err)
		}
		out := buf.String()
		warning := `level=WARN msg="The store generation on the controller's Lease is not a number or is too large, so this start cannot tell whether the workflow store is older than the one this controller last used; not pausing for an older store. The value is replaced when the generation is next raised" err="annotation ` +
			storegen.Annotation + `=\"` + bad + `\" is not a number"`
		if strings.Count(out, warning) != 1 || strings.Count(out, "level=WARN") != 1 || strings.Contains(out, string(id)) {
			t.Fatalf("log:\n%s", out)
		}
		if gate.Paused() || notifier.storeOlder() != 0 || notifier.storeOther() != 0 {
			t.Fatalf("paused=%v notices older=%d other=%d", gate.Paused(), notifier.storeOlder(), notifier.storeOther())
		}
		generation, err := st.LoadSafetyState(ctx, "store_generation")
		if err != nil {
			t.Fatal(err)
		}
		lease, err := leases.Get(ctx, testLease, metav1.GetOptions{})
		if err != nil || lease.Annotations[storegen.Annotation] != string(generation) || lease.Annotations[storegen.IDAnnotation] != string(id) {
			t.Fatalf("lease %v, %v; store generation %s", lease.Annotations, err, generation)
		}

		// Another installation's store under such a copy is still noticed.
		other := open(t)
		start(t, other, fake.NewClientset(), notifier)
		spoil()
		if gate := start(t, other, client, notifier); !gate.PausedForOtherStore() || gate.PausedForOlderStore() || notifier.storeOther() != 1 || notifier.storeOlder() != 0 {
			t.Fatalf("other store: other=%v older=%v notices other=%d older=%d",
				gate.PausedForOtherStore(), gate.PausedForOlderStore(), notifier.storeOther(), notifier.storeOlder())
		}
	})

	// A copy too far ahead to be raised past is left out like one that is
	// not a number; the largest copy believed pauses once, and after resume
	// the raises go on past it without a second pause.
	t.Run("a generation copy too far ahead is left out, the largest believed pauses once", func(t *testing.T) {
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		start(t, st, client, notifier)
		leases := client.CoordinationV1().Leases(testLeaseNamespace)
		setCopy := func(value string) {
			t.Helper()
			lease, err := leases.Get(ctx, testLease, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			lease.Annotations[storegen.Annotation] = value
			if _, err := leases.Update(ctx, lease, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		inStep := func() {
			t.Helper()
			generation, err := st.LoadSafetyState(ctx, "store_generation")
			if err != nil {
				t.Fatal(err)
			}
			lease, err := leases.Get(ctx, testLease, metav1.GetOptions{})
			if err != nil || lease.Annotations[storegen.Annotation] != string(generation) {
				t.Fatalf("lease %v, %v; store generation %s", lease.Annotations, err, generation)
			}
		}

		const tooLarge = "18446744073709551615"
		setCopy(tooLarge)
		var buf bytes.Buffer
		gate, err := startGateLog(st, client, notifier, &buf)
		if err != nil {
			t.Fatal(err)
		}
		out := buf.String()
		warning := `level=WARN msg="The store generation on the controller's Lease is not a number or is too large, so this start cannot tell whether the workflow store is older than the one this controller last used; not pausing for an older store. The value is replaced when the generation is next raised" err="annotation ` +
			storegen.Annotation + `=\"` + tooLarge + `\" is too large"`
		if strings.Count(out, warning) != 1 || strings.Count(out, "level=WARN") != 1 {
			t.Fatalf("log:\n%s", out)
		}
		if gate.Paused() || notifier.storeOlder() != 0 || notifier.storeOther() != 0 {
			t.Fatalf("paused=%v notices older=%d other=%d", gate.Paused(), notifier.storeOlder(), notifier.storeOther())
		}
		inStep()

		setCopy("9223372036854775807")
		gate = start(t, st, client, notifier)
		if !gate.PausedForOlderStore() || gate.PausedForOtherStore() || notifier.storeOlder() != 1 {
			t.Fatalf("largest copy believed: older=%v other=%v notices=%d", gate.PausedForOlderStore(), gate.PausedForOtherStore(), notifier.storeOlder())
		}
		inStep()
		if err := gate.SetPaused(ctx, false, "alice"); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			buf.Reset()
			gate, err = startGateLog(st, client, notifier, &buf)
			if err != nil {
				t.Fatal(err)
			}
			if gate.Paused() || notifier.storeOlder() != 1 || strings.Contains(buf.String(), "level=WARN") {
				t.Fatalf("after resume: paused=%v notices=%d log:\n%s", gate.Paused(), notifier.storeOlder(), buf.String())
			}
			inStep()
		}
	})

	t.Run("restored store that was already paused", func(t *testing.T) {
		st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
		gate := start(t, st, client, notifier)
		if err := gate.SetPaused(ctx, true, "alice"); err != nil {
			t.Fatal(err)
		}
		rows := backup(t, st)
		start(t, st, client, notifier)
		restore(t, st, rows)
		if gate = start(t, st, client, notifier); !gate.PausedForOlderStore() || notifier.storeOlder() != 1 {
			t.Fatalf("older=%v notices=%d", gate.PausedForOlderStore(), notifier.storeOlder())
		}
	})
}

func TestStoreGenerationSQLite(t *testing.T) {
	testStoreGeneration(t, func(t *testing.T) generationStore {
		st, err := storesqlite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	})
}

func TestStoreGenerationPostgres(t *testing.T) {
	dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("PostgreSQL test DSN not set")
	}
	testStoreGeneration(t, func(t *testing.T) generationStore {
		ctx := context.Background()
		schemaDSN := storetest.PostgresSchema(t, dsn)
		st, err := postgres.Open(ctx, schemaDSN)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	})
}

// A snapshot from the backup endpoint, restored as the database file, is
// recognised: the endpoint raises the generation after writing it. The
// snapshot holds the store as it was when it began, so a write in progress
// meanwhile is not in it and leaves the generation it carries as it was.
func TestStoreGenerationSQLiteSnapshot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	live := filepath.Join(dir, "live.db")
	st, err := storesqlite.Open(live)
	if err != nil {
		t.Fatal(err)
	}
	client, notifier := fake.NewClientset(), &countingNotifier{}
	start(t, st, client, notifier)
	snapshot := filepath.Join(dir, "snapshot.db")
	now := time.Now()
	during := &types.Incident{
		ID:             "inc-during-snapshot",
		Target:         types.Target{Node: "node-a", GPUIndex: -1, PCIAddr: "0000:3b:00"},
		Class:          types.ClassFellOffBus,
		State:          types.StateOpen,
		SignalSeen:     1,
		OpenedAt:       now,
		UpdatedAt:      now,
		StateChangedAt: now,
	}
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		if err := tx.CreateIncident(ctx, during); err != nil {
			return err
		}
		snapshotCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return st.BackupTo(snapshotCtx, snapshot)
	}); err != nil {
		t.Fatalf("a snapshot during a write: %v", err)
	}
	if err := storegen.New(st, client.CoordinationV1().Leases(testLeaseNamespace), testLease, nil).Advance(ctx); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	restored, err := storesqlite.Open(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	if gate := start(t, restored, client, notifier); !gate.PausedForOlderStore() || notifier.storeOlder() != 1 {
		t.Fatalf("restored snapshot: older=%v notices=%d", gate.PausedForOlderStore(), notifier.storeOlder())
	}
	incidents, err := restored.ListIncidents(ctx, store.IncidentFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, inc := range incidents {
		if inc.ID == during.ID {
			t.Fatal("the snapshot holds a write committed after it began")
		}
	}
}

// A copy restored while the controller runs, after the leader found its
// store without tables: the leader writes none of its safety state or
// generation into the copy and exits when the store is usable again, and the
// restart pauses for the older store, as after a restore with the controller
// stopped.
func TestRestoreUnderRunningLeaderPostgres(t *testing.T) {
	dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("PostgreSQL test DSN not set")
	}
	ctx := context.Background()
	schemaDSN := storetest.PostgresSchema(t, dsn)
	open := func(t *testing.T) *postgres.Store {
		t.Helper()
		st, err := postgres.Open(ctx, schemaDSN)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}
	st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
	writes := &safetyWrites{runtimeStore: st}
	start(t, writes, client, notifier)
	rows := backup(t, st)

	// The leader: its gate and generation write through writes.
	gate := start(t, writes, client, notifier)
	tracker := storegen.New(writes, client.CoordinationV1().Leases(testLeaseNamespace), testLease, nil)
	log, sink := schemaLog()
	ended := &exits{}
	w := &storeSchemaWatch{checker: st, api: &recordingFence{}, log: log, writes: writes, exit: ended.exit,
		mark: &schemaMark{leases: client.CoordinationV1().Leases(testLeaseNamespace), name: testLease, pod: "controller-a"}}
	w.check(ctx)

	var schema string
	if err := st.SQL.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`DROP SCHEMA ` + schema + ` CASCADE`, `CREATE SCHEMA ` + schema} {
		if _, err := st.SQL.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	w.check(ctx)
	if !writes.stopped.Load() || len(ended.errs) != 0 {
		t.Fatalf("after the drop: writes stopped %v, exits %v", writes.stopped.Load(), ended.errs)
	}

	// The restore: tables made again by an Open, the older rows put back.
	restore(t, open(t), rows)
	if err := gate.SetPaused(ctx, true, "alice"); !errors.Is(err, errSafetyWritesStopped) {
		t.Fatalf("pause after the restore = %v, want refused", err)
	}
	if err := tracker.Advance(ctx); !errors.Is(err, errSafetyWritesStopped) {
		t.Fatalf("generation raise after the restore = %v, want refused", err)
	}
	if got := backup(t, st); !maps.EqualFunc(got, rows, bytes.Equal) {
		t.Fatalf("restored rows changed under the leader: %q, want %q", got, rows)
	}

	w.check(ctx)
	if len(ended.errs) != 1 || !errors.Is(ended.errs[0], errStoreUsableAgain) || !strings.Contains(sink.take(), storeschema.LeaderRestartLog) {
		t.Fatalf("exits when the copy is usable = %v", ended.errs)
	}
	if gate := start(t, open(t), client, notifier); !gate.Paused() || !gate.PausedForOlderStore() || notifier.storeOlder() != 1 {
		t.Fatalf("restart after the restore: paused=%v older=%v notices=%d", gate.Paused(), gate.PausedForOlderStore(), notifier.storeOlder())
	}
}

// Without a backup: a restart on the database that lost its tables begins
// with new, empty ones, and pauses for the older store while the Lease keeps
// the generation copy.
func TestRestartOnALostStorePausesPostgres(t *testing.T) {
	dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("PostgreSQL test DSN not set")
	}
	ctx := context.Background()
	schemaDSN := storetest.PostgresSchema(t, dsn)
	open := func(t *testing.T) *postgres.Store {
		t.Helper()
		st, err := postgres.Open(ctx, schemaDSN)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}
	st, client, notifier := open(t), fake.NewClientset(), &countingNotifier{}
	start(t, st, client, notifier)

	var schema string
	if err := st.SQL.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`DROP SCHEMA ` + schema + ` CASCADE`, `CREATE SCHEMA ` + schema} {
		if _, err := st.SQL.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	restarted := open(t)
	for kind, payload := range backup(t, restarted) {
		if payload != nil {
			t.Fatalf("the restart found %s state %q, want new, empty tables", kind, payload)
		}
	}
	if gate := start(t, restarted, client, notifier); !gate.Paused() || !gate.PausedForOlderStore() || gate.PausedForOtherStore() || notifier.storeOlder() != 1 {
		t.Fatalf("restart on the lost store: paused=%v older=%v other=%v notices=%d", gate.Paused(), gate.PausedForOlderStore(), gate.PausedForOtherStore(), notifier.storeOlder())
	}
}

// Two replicas opening a new PostgreSQL store at once end up with one store
// ID, and neither pauses.
func TestConcurrentFirstStartsPostgres(t *testing.T) {
	dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("PostgreSQL test DSN not set")
	}
	ctx := context.Background()
	for round := range 5 {
		schemaDSN := storetest.PostgresSchema(t, dsn)
		client, notifier := fake.NewClientset(), &countingNotifier{}
		stores := make([]*postgres.Store, 2)
		for i := range stores {
			st, err := postgres.Open(ctx, schemaDSN)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			stores[i] = st
		}
		gates := make([]*safety.Gate, len(stores))
		var wg sync.WaitGroup
		for i, st := range stores {
			wg.Add(1)
			go func() {
				defer wg.Done()
				gate, err := startGate(st, client, notifier)
				if err != nil {
					t.Error(err)
				}
				gates[i] = gate
			}()
		}
		wg.Wait()
		if t.Failed() {
			t.FailNow()
		}
		for i, gate := range gates {
			if gate.Paused() {
				t.Fatalf("round %d: replica %d paused", round, i)
			}
		}
		id, err := stores[0].LoadSafetyState(ctx, "store_identity")
		if err != nil {
			t.Fatal(err)
		}
		lease, err := client.CoordinationV1().Leases(testLeaseNamespace).Get(ctx, testLease, metav1.GetOptions{})
		if err != nil || len(id) == 0 || lease.Annotations[storegen.IDAnnotation] != string(id) {
			t.Fatalf("round %d: store ID %q, lease %v, %v", round, id, lease, err)
		}
		if len(notifier.events) != 0 {
			t.Fatalf("round %d: notices %v", round, notifier.events)
		}
	}
}
