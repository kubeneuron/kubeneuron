// SPDX-License-Identifier: Apache-2.0

// Package storeschema holds what the controller says when its workflow
// database answers without the schema the store opened with: the mark it
// keeps on its Lease, which the operator reads into the installation's
// status, and the texts of the API, the status and the log. Both sides take
// them from here so that what one writes the other recognises.
package storeschema

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/store"
)

// Annotation is the mark on the controller's Lease. The leader sets it when
// it finds the store unusable. The mark stays while that leader runs, also
// once the store is usable again, which ends the leader's process; the next
// leader removes it when its first read finds the store usable.
const Annotation = "kubeneuron.io/workflow-store-schema"

// PodAnnotation names the controller Pod that wrote Annotation. The operator
// takes the mark only while that Pod runs and, when the Lease has a holder,
// holds it: a controller image older than this mark that replaced the
// writer, or took the lead from it, does not remove it.
const PodAnnotation = "kubeneuron.io/workflow-store-schema-pod"

// Marks of Annotation. A mark is a fixed token, followed for OtherVersion by
// the two schema versions: "other-schema-version/<found>/<expected>".
const (
	// NoTables: the database has no schema_version table.
	NoTables = "no-tables"
	// OtherVersion: the database is at another schema version than the one
	// the controller opened it at.
	OtherVersion = "other-schema-version"
)

// Mark is the mark for err from CheckSchema, "" when err does not say the
// store is unusable.
func Mark(err error) string {
	var head *store.SchemaHeadError
	switch {
	case errors.Is(err, store.ErrNoTables):
		return NoTables
	case errors.As(err, &head):
		return OtherVersion + "/" + strconv.Itoa(head.Found) + "/" + strconv.Itoa(head.Opened)
	}
	return ""
}

// parse splits a mark into its token and, for OtherVersion, the versions
// found and expected. ok is false for a mark this binary does not write.
func parse(mark string) (token string, found, expected int, ok bool) {
	if mark == NoTables {
		return NoTables, 0, 0, true
	}
	parts := strings.Split(mark, "/")
	if len(parts) != 3 || parts[0] != OtherVersion {
		return "", 0, 0, false
	}
	found, okFound := version(parts[1])
	expected, okExpected := version(parts[2])
	if !okFound || !okExpected {
		return "", 0, 0, false
	}
	return OtherVersion, found, expected, true
}

// version reads a schema version written by strconv.Itoa, nothing else.
func version(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > maxVersion || strconv.Itoa(n) != s {
		return 0, false
	}
	return n, true
}

// maxVersion bounds the versions a mark may carry into a message.
const maxVersion = 1 << 20

// APIBody is the body of the 503 a store route answers while the store is
// unusable.
const APIBody = "the workflow store is not usable: it has no schema_version table that the controller's connection can see, or its schema version is not the one the controller started with. The controller log says which. This request needs the store and is refused while that is so"

// ReadyMessage is the installation's Ready condition message for a mark, ""
// for no mark. A mark this binary does not write gets UnknownReadyMessage,
// without its value.
func ReadyMessage(mark string) string {
	if mark == "" {
		return ""
	}
	token, found, expected, ok := parse(mark)
	switch {
	case !ok:
		return UnknownReadyMessage
	case token == NoTables:
		return "the workflow store has no schema_version table that the controller's connection can see. Requests that need the store are refused. If the tables are gone, restore the store before you restart the controller Pods; see the restore steps in docs/operations.md"
	}
	return fmt.Sprintf("the workflow store is at schema version %d, and the controller started with version %d. Requests that need the store are refused. The controller brings an older store to its version only when it starts, and it does not start on a newer one", found, expected)
}

// UnknownReadyMessage is the Ready condition message for a mark this binary
// does not write, such as one a newer controller wrote.
const UnknownReadyMessage = "the controller reports that the workflow store is not usable. Requests that need the store are refused. See the controller log"

// LeaderLog is the leader's warning when its store turns unusable, logged
// once per change of mark.
func LeaderLog(mark string) string {
	token, found, expected, _ := parse(mark)
	if token == NoTables {
		return "the workflow store has no schema_version table that this controller's connection can see. Requests that need the store are answered 503 while that is so. A controller that starts on a database without its tables creates new, empty ones, so restore the store before you restart the controller Pods: see the restore steps in docs/operations.md"
	}
	return fmt.Sprintf("the workflow store is at schema version %d, and this controller started with version %d. Requests that need the store are answered 503 while that is so", found, expected)
}

// LeaderRestartLog is the leader's line when its store is usable again after
// it was found unusable, just before the controller exits to start again.
const LeaderRestartLog = "the workflow store is usable again. This controller exits now and starts again, so that its pause, cooldowns and store generation come from the store"

// WritesStoppedError is the error of a pause, cooldown, flap history or store
// generation write once the leader found its store unusable.
const WritesStoppedError = "the workflow store was found unusable, so this controller does not write its pause, cooldowns, flap history or store generation to it until it has started again"

// StandbyLog is the standby's warning when it is not ready because of its
// store's schema, logged once per change.
func StandbyLog(mark string) string {
	token, found, expected, _ := parse(mark)
	if token == NoTables {
		return "this standby is not ready: the workflow store has no schema_version table that this controller's connection can see. If the tables are gone, restore the store: see \"Restore a PostgreSQL backup\" in docs/operations.md"
	}
	return fmt.Sprintf("this standby is not ready: the workflow store is at schema version %d, and this controller started with version %d", found, expected)
}

// StandbyUsableLog is the standby's line when its store is usable again.
const StandbyUsableLog = "this standby finds the workflow store usable again"

// FullSchemaLog is the controller's line when it opens a workflow store with
// no recorded schema version and applies the full schema, as on a database
// without the workflow tables or on a first installation.
const FullSchemaLog = "the workflow store had no recorded schema version; applied the full schema"
