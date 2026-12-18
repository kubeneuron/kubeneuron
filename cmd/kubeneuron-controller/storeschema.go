// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/util/retry"

	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/storeschema"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// storeSchemaInterval is how often the leader reads its store's schema
// version. Until the next read after a loss, store routes answer the error
// of their query.
const storeSchemaInterval = 10 * time.Second

// storeSchemaTimeout bounds one read.
const storeSchemaTimeout = 5 * time.Second

// schemaMark keeps storeschema.Annotation on the controller's Lease, where
// the operator reads it into the installation's Ready condition.
type schemaMark struct {
	leases coordinationclient.LeaseInterface
	name   string
	// pod is this replica's Pod name, written beside the mark.
	pod string
}

// set writes value with this Pod's name, removing both for "". The Lease is renewed
// every few seconds, so a conflict is read again. A Lease that does not
// exist yet is left alone: for a mark, the next read tries again; for "",
// there is nothing to remove, as a Lease created later carries no mark.
func (m *schemaMark) set(ctx context.Context, value string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		lease, err := m.leases.Get(ctx, m.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			if value == "" {
				return nil
			}
			return errNoLease
		}
		if err != nil {
			return err
		}
		pod := m.pod
		if value == "" {
			pod = ""
		}
		if lease.Annotations[storeschema.Annotation] == value && lease.Annotations[storeschema.PodAnnotation] == pod {
			return nil
		}
		if value == "" {
			delete(lease.Annotations, storeschema.Annotation)
			delete(lease.Annotations, storeschema.PodAnnotation)
		} else {
			if lease.Annotations == nil {
				lease.Annotations = map[string]string{}
			}
			lease.Annotations[storeschema.Annotation] = value
			lease.Annotations[storeschema.PodAnnotation] = pod
		}
		_, err = m.leases.Update(ctx, lease, metav1.UpdateOptions{})
		return err
	})
}

// errNoLease is set's answer for a mark while the Lease does not exist yet.
var errNoLease = errors.New("the controller Lease does not exist yet")

type storeFence interface{ SetStoreUnusable(bool) }

// safetyWrites is the store as the safety gate, the flap detector and the
// store generation write to it. From the moment the leader finds the store
// unusable until the process ends it writes none of that state, so that a
// copy restored meanwhile keeps its own pause, cooldowns, flap history and
// generation for the restart to read, and the generation still tells the
// copy is older. A write already under way when the store is found unusable
// is not waited for: it met the same unusable store.
type safetyWrites struct {
	runtimeStore
	stopped atomic.Bool
}

// errSafetyWritesStopped is the answer to a safety state write once the
// store was found unusable.
var errSafetyWritesStopped = errors.New(storeschema.WritesStoppedError)

func (s *safetyWrites) stop() { s.stopped.Store(true) }

func (s *safetyWrites) SaveSafetyState(ctx context.Context, kind string, payload []byte) error {
	if s.stopped.Load() {
		return errSafetyWritesStopped
	}
	return s.runtimeStore.SaveSafetyState(ctx, kind, payload)
}

func (s *safetyWrites) CreateSafetyState(ctx context.Context, kind string, payload []byte) ([]byte, error) {
	if s.stopped.Load() {
		return nil, errSafetyWritesStopped
	}
	return s.runtimeStore.CreateSafetyState(ctx, kind, payload)
}

func (s *safetyWrites) ReplaceSafetyState(ctx context.Context, kind string, old, payload []byte) (bool, error) {
	if s.stopped.Load() {
		return false, errSafetyWritesStopped
	}
	return s.runtimeStore.ReplaceSafetyState(ctx, kind, old, payload)
}

// SaveSafetyStateWithAudit writes through a store that keeps the audit event
// with the state, and the state alone through one that does not, as the gate
// does.
func (s *safetyWrites) SaveSafetyStateWithAudit(ctx context.Context, kind string, payload []byte, event *types.OperationalAuditEvent) error {
	if s.stopped.Load() {
		return errSafetyWritesStopped
	}
	if audited, ok := s.runtimeStore.(safety.PauseAuditStore); ok {
		return audited.SaveSafetyStateWithAudit(ctx, kind, payload, event)
	}
	return s.runtimeStore.SaveSafetyState(ctx, kind, payload)
}

// errStoreUsableAgain ends the process when the store is usable again after
// it was found unusable; main exits non-zero on it without logging it again.
var errStoreUsableAgain = errors.New(storeschema.LeaderRestartLog)

// storeSchemaWatch is the leader's view of its store's schema.
type storeSchemaWatch struct {
	checker store.SchemaChecker
	api     storeFence
	mark    *schemaMark // nil without a Lease
	// writes is stopped when the store is found unusable; nil writes
	// nothing.
	writes *safetyWrites
	// exit ends the process when the store is usable again after it was
	// found unusable: the restart opens the store, checks its generation and
	// reads its state, as after a restore with the controller stopped.
	exit func(error)
	log  *slog.Logger
	// value is the last mark read, "" for usable; known is false until a
	// read answered. marked is false until the Lease carries value, or
	// value is "" and there is no Lease; the Lease is not read again until
	// value changes. exiting is set once exit was called.
	value   string
	known   bool
	marked  bool
	exiting bool
}

// check reads the schema once. A store that does not answer changes nothing:
// the API and the Lease keep what the last answer said. A store that is
// usable again after it was found unusable ends the process, with the store
// routes still fenced and the mark still on the Lease: the next leader's
// first read removes it.
func (w *storeSchemaWatch) check(ctx context.Context) {
	if w.exiting {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, storeSchemaTimeout)
	err := w.checker.CheckSchema(readCtx)
	cancel()
	value := storeschema.Mark(err)
	if err != nil && value == "" {
		return
	}
	if w.known && w.value != "" && value == "" {
		w.exiting = true
		w.log.Error(storeschema.LeaderRestartLog)
		w.exit(errStoreUsableAgain)
		return
	}
	if !w.known || value != w.value {
		if value != "" {
			if w.writes != nil {
				w.writes.stop()
			}
			w.log.Warn(storeschema.LeaderLog(value), "err", err)
		}
		w.api.SetStoreUnusable(value != "")
		w.value, w.known, w.marked = value, true, false
	}
	if w.mark != nil && !w.marked {
		if err := w.mark.set(ctx, w.value); err != nil {
			if ctx.Err() == nil && !errors.Is(err, errNoLease) {
				w.log.Warn("Marking the workflow store schema on the controller Lease failed", "err", err)
			}
			return
		}
		w.marked = true
	}
}

// run checks every interval until ctx ends.
func (w *storeSchemaWatch) run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		w.check(ctx)
	}
}

// watchStoreSchema checks st's schema once, so that store routes are fenced
// before the leader serves them, then keeps checking until ctx ends. A store
// without a schema check is not watched.
func watchStoreSchema(ctx context.Context, st any, api storeFence, mark *schemaMark, writes *safetyWrites, exit func(error), log *slog.Logger) {
	checker, ok := st.(store.SchemaChecker)
	if !ok {
		return
	}
	w := &storeSchemaWatch{checker: checker, api: api, mark: mark, writes: writes, exit: exit, log: log}
	w.check(ctx)
	go w.run(ctx, storeSchemaInterval)
}

// standbySchemaCheck is the standby's readiness part for its store's
// schema: an error while the store answers without the schema it opened
// with, logged once per change. A store that does not answer is the ping's
// to report.
type standbySchemaCheck struct {
	checker store.SchemaChecker
	log     *slog.Logger
	mu      sync.Mutex
	value   string
}

func (c *standbySchemaCheck) check(ctx context.Context) error {
	err := c.checker.CheckSchema(ctx)
	value := storeschema.Mark(err)
	if err != nil && value == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if value != c.value {
		if value != "" {
			c.log.Warn(storeschema.StandbyLog(value), "err", err)
		} else {
			c.log.Info(storeschema.StandbyUsableLog)
		}
		c.value = value
	}
	if value != "" {
		return err
	}
	return nil
}
