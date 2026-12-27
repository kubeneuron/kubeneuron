// SPDX-License-Identifier: Apache-2.0

// Package storeexit holds the termination messages the SQLite controller
// writes when its workflow store does not open. The controller writes them and
// the operator repeats them in the installation's Ready condition; both take
// them from here so that what one writes the other recognises.
package storeexit

import (
	"fmt"
	"regexp"
	"strings"
)

// OpenFailed is the termination message when the store did not open for a
// reason other than a refusal or a confirmed rollback. The cause goes
// to the controller log only.
const OpenFailed = "could not open the workflow store; the log of the stopped controller has the cause " +
	"(kubectl logs --previous on the controller Pod). If the volume filled up during a migration, enlarge it (spec.workflowStore.sqlite.size)"

const earlierImages = "Images of an earlier version open this store only if its schema is not newer than theirs; " +
	"if it is newer, going back to them needs a restore of a backup taken before the upgrade"

// NotEnoughSpace reports the schema at this start. Earlier starts may
// already have committed migrations that older images cannot read.
func NotEnoughSpace(need, free string, schema int) string {
	return "not enough free space to migrate the workflow store: the migration needs about " + need +
		", the volume has " + free + " free. Nothing was migrated in this start; the store is at schema " +
		fmt.Sprintf("%04d", schema) + ". Enlarge the volume (spec.workflowStore.sqlite.size). " + earlierImages
}

// RolledBack names the failed migration and the recorded schema. The log keeps the cause.
func RolledBack(migration, schema int) string {
	return fmt.Sprintf("migration %04d", migration) + " of the workflow store failed and was rolled back; the store is at schema " +
		fmt.Sprintf("%04d", schema) + ". The log of the stopped controller has the cause " +
		"(kubectl logs --previous on the controller Pod). If the volume filled up, enlarge it " +
		"(spec.workflowStore.sqlite.size); at its next start the controller checks the free space of an " +
		"existing store again before it goes on with the migration. " + earlierImages
}

// Quote the same sentences the controller writes. Allow substitutions
// only for a four-digit schema and the two rounded sizes.
func sentence(message string) *regexp.Regexp {
	pattern := strings.ReplaceAll(regexp.QuoteMeta(message), "SIZE", `[0-9]+(\.[0-9])? (MiB|GiB)`)
	return regexp.MustCompile("^" + strings.ReplaceAll(pattern, "0000", `[0-9]{4}`) + "$")
}

var (
	notEnoughSpace = sentence(NotEnoughSpace("SIZE", "SIZE", 0))
	rolledBack     = sentence(RolledBack(0, 0))
)

// Recognised reports whether message is one of the sentences above.
func Recognised(message string) bool {
	return message == OpenFailed || notEnoughSpace.MatchString(message) || rolledBack.MatchString(message)
}
