// SPDX-License-Identifier: Apache-2.0

// Package storegen tells whether the workflow store is older than the one the
// controller last used, for example after a restore from a backup.
//
// The store keeps a generation number that the controller raises; a copy of
// it lives in an annotation on the controller's Lease, which a restore of the
// store does not touch. The store is always written first, its generation
// only rises and the copy is never lowered, so a store in use is never behind
// its copy, also when a leader that lost the Lease raises late. A store behind
// its copy was replaced by an older one. A copy that is not a number, or
// further ahead than raises can take it, was set by other means; it is left
// out and replaced.
//
// The store also keeps a random ID, created once and copied to the same
// Lease. A store that has an ID other than the copy is not the store the
// controller last used at all: another installation's or another database.
// Copies of one store share its ID, so the ID does not tell them apart.
package storegen

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
)

// Annotation holds the copy of the store generation on the Lease.
const Annotation = "kubeneuron.io/store-generation"

const stateKind = "store_generation"

// maxCopy is the largest copy believed when it is ahead of the store. Raises
// add one every few minutes, so none ever writes a copy this far ahead; a copy
// above it was set by other means, and raising past it could run out of
// numbers. A copy the store has reached is believed at any size.
const maxCopy = math.MaxInt64

// IDAnnotation holds the copy of the store ID on the Lease.
const IDAnnotation = "kubeneuron.io/store-id"

const idKind = "store_identity"

// Store is the part of the workflow store that holds the generation and the
// ID.
type Store interface {
	LoadSafetyState(ctx context.Context, kind string) ([]byte, error)
	// CreateSafetyState stores payload unless a row of the kind exists and
	// returns the row's payload.
	CreateSafetyState(ctx context.Context, kind string, payload []byte) ([]byte, error)
	// ReplaceSafetyState stores payload if the kind's row still holds old,
	// or, for a nil old, if there is no row of the kind, and reports whether
	// it did.
	ReplaceSafetyState(ctx context.Context, kind string, old, payload []byte) (bool, error)
}

// Tracker compares and raises the store generation and its copy.
type Tracker struct {
	// mu serialises the read-then-write of Advance: the periodic raise and
	// the one after a backup run concurrently, and a late writer must not
	// put an older number into the store after a newer one reached the copy.
	mu     sync.Mutex
	store  Store
	leases coordinationclient.LeaseInterface
	name   string
	owner  *metav1.OwnerReference
}

// New returns a Tracker that keeps the copy on the named Lease. A non-nil
// owner is added to the Lease's owner references, so the copy is deleted
// with the installation and a new installation of the same name does not
// find it.
func New(store Store, leases coordinationclient.LeaseInterface, lease string, owner *metav1.OwnerReference) *Tracker {
	return &Tracker{store: store, leases: leases, name: lease, owner: owner}
}

// ErrNoCopy means the Lease could not be read, so nothing can be said about
// the store.
var ErrNoCopy = errors.New("store generation copy is unavailable")

// errOtherInstallation marks a copy owned by another installation of the
// same name, whose Lease garbage collection has not removed yet.
var errOtherInstallation = fmt.Errorf("%w: the Lease belongs to an earlier installation", ErrNoCopy)

// Result is what Check found.
type Result struct {
	// Other says the store has an ID other than the copy: it is not the store
	// the controller last used. The generations are then not compared.
	Other bool
	// Older says the store is behind its copy.
	Older bool
	// IDErr is set when the store's ID could not be read or created, or the
	// copy of it on the Lease is not a valid ID; the generations are still
	// compared.
	IDErr error
	// GenerationErr is set when the copy of the generation on the Lease is
	// not a number or too large; the store is then not found older, and Advance replaces
	// the copy. It holds the copy's value but no ID.
	GenerationErr error
}

// Check compares the store with its copy on the Lease. A store without an ID
// gets one, and is then only compared by generation: a store from a version
// without IDs, a restored backup taken before the first ID, and an empty
// store all start without one. A missing copy (first installation, an
// upgrade from a version without it, a deleted Lease) is neither older nor
// other. A copy of the ID that is not a valid ID is left out like a missing
// one and reported in IDErr, and a copy of the generation that is not a
// number or too large likewise in GenerationErr; Advance replaces both. A Lease that
// cannot be read returns ErrNoCopy.
func (t *Tracker) Check(ctx context.Context) (Result, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var res Result
	// The copy is read before the store: every raise writes the store first,
	// so a raise by another controller between the two reads (a leader that
	// lost the Lease while raising) cannot make the store look older.
	c, copyErr := t.copied(ctx)
	stored, err := t.stored(ctx)
	if err != nil {
		return res, err
	}
	id, hadID, err := t.ensureID(ctx)
	if err != nil {
		res.IDErr = err
	}
	if copyErr != nil {
		return res, copyErr
	}
	if c.badID && res.IDErr == nil {
		res.IDErr = errBadIDCopy
	}
	if hadID && c.id != "" && c.id != id {
		res.Other = true
		return res, nil
	}
	c.limit(stored)
	res.GenerationErr = c.generationErr
	res.Older = c.hasGeneration && stored < c.generation
	return res, nil
}

// Older reports whether the store is behind its copy, as Check does.
func (t *Tracker) Older(ctx context.Context) (bool, error) {
	res, err := t.Check(ctx)
	return res.Older, err
}

// Advance raises the generation past both the store and its copy, writing
// the store first and then the copy.
//
// Raises by separate controllers are not serialised: a leader that lost the
// Lease can still be raising while the next one does. The store is replaced
// only if it still holds what was read, else read again, and the copy is
// never lowered, so a late raise puts neither behind the other's.
func (t *Tracker) Advance(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	var next uint64
	var id string
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		stored, payload, err := t.storedPayload(ctx)
		if err != nil {
			return err
		}
		c, err := t.copied(ctx)
		if errors.Is(err, errOtherInstallation) {
			c, err = leaseCopy{}, nil
		}
		if err != nil {
			return err
		}
		c.limit(stored)
		// The copy takes the store's ID, so a store with another ID is
		// adopted here, after Check. A store without a valid ID leaves the
		// copy's as is.
		id, err = t.storedID(ctx)
		if err != nil {
			id = ""
		}
		base := max(stored, c.generation)
		if base == math.MaxUint64 {
			return fmt.Errorf("store generation %d cannot be raised", base)
		}
		next = base + 1
		replaced, err := t.store.ReplaceSafetyState(ctx, stateKind, payload, []byte(strconv.FormatUint(next, 10)))
		if err != nil {
			return fmt.Errorf("save store generation: %w", err)
		}
		if replaced {
			break
		}
	}
	// The leader election client updates the same Lease, so a write can
	// meet a newer version once; read it again and retry.
	for attempt := 0; ; attempt++ {
		err := t.writeCopy(ctx, next, id)
		if !apierrors.IsConflict(err) || attempt == 2 {
			return err
		}
	}
}

func (t *Tracker) stored(ctx context.Context) (uint64, error) {
	n, _, err := t.storedPayload(ctx)
	return n, err
}

// storedPayload reads the stored generation and the payload it was read
// from; a nil payload when the store has none.
func (t *Tracker) storedPayload(ctx context.Context) (uint64, []byte, error) {
	payload, err := t.store.LoadSafetyState(ctx, stateKind)
	if err != nil {
		return 0, nil, fmt.Errorf("load store generation: %w", err)
	}
	if payload == nil {
		return 0, nil, nil
	}
	n, err := strconv.ParseUint(string(payload), 10, 64)
	if err != nil {
		return 0, nil, fmt.Errorf("decode store generation: %w", err)
	}
	return n, payload, nil
}

// storedID reads the store's ID; "" when it has none.
func (t *Tracker) storedID(ctx context.Context) (string, error) {
	payload, err := t.store.LoadSafetyState(ctx, idKind)
	if err != nil {
		return "", fmt.Errorf("load store ID: %w", err)
	}
	if payload == nil {
		return "", nil
	}
	if !validID(string(payload)) {
		return "", errors.New("the stored store ID is not a 128-bit hex value")
	}
	return string(payload), nil
}

// ensureID returns the store's ID, creating one when it has none; hadID says
// the store had it before this call. Of two callers creating it at once,
// both get the one stored first.
func (t *Tracker) ensureID(ctx context.Context) (id string, hadID bool, err error) {
	id, err = t.storedID(ctx)
	if err != nil || id != "" {
		return id, id != "", err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", false, fmt.Errorf("create store ID: %w", err)
	}
	payload, err := t.store.CreateSafetyState(ctx, idKind, []byte(hex.EncodeToString(raw[:])))
	if err != nil {
		return "", false, fmt.Errorf("create store ID: %w", err)
	}
	if !validID(string(payload)) {
		return "", false, errors.New("the stored store ID is not a 128-bit hex value")
	}
	return string(payload), false, nil
}

func validID(id string) bool {
	raw, err := hex.DecodeString(id)
	return err == nil && len(raw) == 16 && id == strings.ToLower(id)
}

// errBadIDCopy names the annotation but not its value.
var errBadIDCopy = fmt.Errorf("annotation %s is not a 128-bit hex value", IDAnnotation)

// leaseCopy is what the Lease holds of the store.
type leaseCopy struct {
	generation    uint64
	hasGeneration bool
	id            string
	// badID says the ID annotation is there but not a valid ID; id is then
	// empty.
	badID bool
	// generationErr says the generation annotation is there but not a
	// number or too large; hasGeneration is then false.
	generationErr error
	// value is the generation annotation as read.
	value string
}

// limit leaves out a copy ahead of the store by more than maxCopy allows.
func (c *leaseCopy) limit(stored uint64) {
	if c.hasGeneration && c.generation > stored && c.generation > maxCopy {
		c.generation, c.hasGeneration = 0, false
		c.generationErr = fmt.Errorf("annotation %s=%s is too large", Annotation, shownValue(c.value))
	}
}

// shownValue quotes an annotation value for an error, cut to its first 64
// characters so that a long pasted value does not reach the log whole.
func shownValue(v string) string {
	if utf8.RuneCountInString(v) > 64 {
		return fmt.Sprintf("%.64q...", v)
	}
	return strconv.Quote(v)
}

func (t *Tracker) copied(ctx context.Context) (leaseCopy, error) {
	var c leaseCopy
	lease, err := t.leases.Get(ctx, t.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return c, nil
	}
	if err != nil {
		return c, fmt.Errorf("%w: %v", ErrNoCopy, err)
	}
	if t.owner != nil && t.ownedByOther(lease) {
		return c, errOtherInstallation
	}
	if value, ok := lease.Annotations[IDAnnotation]; ok {
		if validID(value) {
			c.id = value
		} else {
			c.badID = true
		}
	}
	value, ok := lease.Annotations[Annotation]
	if !ok {
		return c, nil
	}
	c.value = value
	n, err := strconv.ParseUint(value, 10, 64)
	// ParseUint stops at the first digit past the range, so the rest of
	// the value is checked for digits before calling it too large.
	if errors.Is(err, strconv.ErrRange) && strings.Trim(value, "0123456789") == "" {
		c.generationErr = fmt.Errorf("annotation %s=%s is too large", Annotation, shownValue(value))
		return c, nil
	}
	if err != nil {
		c.generationErr = fmt.Errorf("annotation %s=%s is not a number", Annotation, shownValue(value))
		return c, nil
	}
	c.generation, c.hasGeneration = n, true
	return c, nil
}

// writeCopy writes generation n and, when not empty, the store ID to the
// Lease.
func (t *Tracker) writeCopy(ctx context.Context, n uint64, id string) error {
	value := strconv.FormatUint(n, 10)
	lease, err := t.leases.Get(ctx, t.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// Without leader election nobody else creates the Lease; it then
		// only carries the copy.
		created := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
			Name: t.name, Annotations: map[string]string{Annotation: value},
		}}
		if id != "" {
			created.Annotations[IDAnnotation] = id
		}
		t.own(created)
		_, err = t.leases.Create(ctx, created, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return apierrors.NewConflict(coordinationv1.Resource("leases"), t.name, err)
		}
		return err
	}
	if err != nil {
		return err
	}
	if lease.Annotations == nil {
		lease.Annotations = map[string]string{}
	}
	// A higher copy was written by a raise that reached the store first; a
	// late raise keeps it, so a snapshot taken between the two is still
	// found older. Another installation's copy is not this store's, and a
	// copy above maxCopy was not written by a raise.
	if have, err := strconv.ParseUint(lease.Annotations[Annotation], 10, 64); err == nil && have > n && have <= maxCopy &&
		(t.owner == nil || !t.ownedByOther(lease)) {
		value = lease.Annotations[Annotation]
	}
	lease.Annotations[Annotation] = value
	if id != "" {
		lease.Annotations[IDAnnotation] = id
	}
	t.own(lease)
	// Only the annotation and owner references change; the holder and renew
	// time are written back as read, and a renewal in between is a conflict.
	_, err = t.leases.Update(ctx, lease, metav1.UpdateOptions{})
	return err
}

// own makes this installation the Lease's KubeNeuron owner, replacing an
// earlier installation's reference: left beside it, that reference would
// let garbage collection delete the Lease of the new installation.
func (t *Tracker) own(lease *coordinationv1.Lease) {
	if t.owner == nil {
		return
	}
	refs := []metav1.OwnerReference{*t.owner}
	for _, ref := range lease.OwnerReferences {
		if !isInstallation(ref) {
			refs = append(refs, ref)
		}
	}
	lease.OwnerReferences = refs
}

func (t *Tracker) ownedByOther(lease *coordinationv1.Lease) bool {
	for _, ref := range lease.OwnerReferences {
		if isInstallation(ref) && ref.UID != t.owner.UID {
			return true
		}
	}
	return false
}

func isInstallation(ref metav1.OwnerReference) bool {
	return ref.Kind == "KubeNeuron" && strings.HasPrefix(ref.APIVersion, "kubeneuron.io/")
}
