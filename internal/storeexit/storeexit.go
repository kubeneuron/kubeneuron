// SPDX-License-Identifier: Apache-2.0

// Package storeexit holds the termination messages the SQLite controller
// writes when its workflow store does not open. The controller writes them and
// the operator repeats them in the installation's Ready condition; both take
// them from here so that what one writes the other recognises.
package storeexit

import "regexp"

// OpenFailed is the termination message when the store did not open for a
// reason other than space. The cause is SQLite's or the file system's text,
// so it goes to the controller log only.
const OpenFailed = "could not open the workflow store; the log of the stopped controller has the cause " +
	"(kubectl logs --previous on the controller Pod). If the volume filled up during a migration, enlarge it (spec.workflowStore.sqlite.size)"

// NotEnoughSpace is the termination message when a migration was refused for
// want of space. need and free are sizes as the controller rounds them, such
// as "2.5 GiB" or "301 MiB".
func NotEnoughSpace(need, free string) string {
	return "not enough free space to migrate the workflow store: the migration needs about " + need +
		", the volume has " + free + " free. The store is unchanged. " +
		"Enlarge the volume (spec.workflowStore.sqlite.size) or set the previous images again"
}

var notEnoughSpace = regexp.MustCompile(`^not enough free space to migrate the workflow store: ` +
	`the migration needs about [0-9]+(\.[0-9])? (MiB|GiB), the volume has [0-9]+(\.[0-9])? (MiB|GiB) free\. ` +
	`The store is unchanged\. Enlarge the volume \(spec\.workflowStore\.sqlite\.size\) or set the previous images again$`)

// Recognised reports whether message is one of the sentences above, with
// sizes in place of need and free and nothing else.
func Recognised(message string) bool {
	return message == OpenFailed || notEnoughSpace.MatchString(message)
}
