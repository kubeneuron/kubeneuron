// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
)

// ErrNoTables means the database answers but holds no KubeNeuron tables: it
// was emptied or replaced by an empty one after the store opened.
var ErrNoTables = errors.New("store: the database has no KubeNeuron tables")

// SchemaHeadError means the database answers but its newest applied
// migration is not the one the store opened with: it was replaced by a
// database another binary migrated, or by an older copy.
type SchemaHeadError struct {
	// Found is the newest migration recorded in the database, 0 for none.
	Found int
	// Opened is the newest migration when the store opened.
	Opened int
}

func (e *SchemaHeadError) Error() string {
	return fmt.Sprintf("store: the database is at schema version %d, the store opened at %d", e.Found, e.Opened)
}

// SchemaChecker is a store that can tell whether its database still holds
// the schema it opened with. Migrations run only when a store opens, so a
// running store never creates its tables again: an emptied database stays
// visible.
type SchemaChecker interface {
	// CheckSchema returns nil when the schema is the one the store opened
	// with, ErrNoTables or a *SchemaHeadError when it is not, and any other
	// error when the database could not be asked.
	CheckSchema(ctx context.Context) error
}

// SchemaUnusable reports whether err from CheckSchema says the database
// answered with a schema the store cannot use, as opposed to not answering.
func SchemaUnusable(err error) bool {
	var head *SchemaHeadError
	return errors.Is(err, ErrNoTables) || errors.As(err, &head)
}
