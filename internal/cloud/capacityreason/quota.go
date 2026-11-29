// SPDX-License-Identifier: Apache-2.0

package capacityreason

import (
	"fmt"
	"regexp"
)

// NamedQuota is a quota a cloud named when it refused a machine: its name as
// the provider writes it, and the region it limits, or "" for a quota of all
// regions. A provider sets it only from a refusal it parsed, never from a
// guess.
type NamedQuota struct {
	Name   string
	Region string
}

// A quota's name and region go into texts for the operator and into
// notifications, so they hold only the characters such names use.
var (
	quotaName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	quotaRegion = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

// Valid reports whether q names a quota that may be shown.
func (q *NamedQuota) Valid() bool {
	return q != nil && quotaName.MatchString(q.Name) && (q.Region == "" || quotaRegion.MatchString(q.Region))
}

// UsedUp says that a valid q is used up, where it applies.
func (q *NamedQuota) UsedUp() string {
	where := "for all regions"
	if q.Region != "" {
		where = "in region " + q.Region
	}
	return fmt.Sprintf("quota %s %s is used up", q.Name, where)
}

// Guidance is the operator's next action for a valid q.
func (q *NamedQuota) Guidance() string {
	return "The cloud refused a new node: " + q.UsedUp() + ". Request an increase of this quota from the cloud provider."
}
