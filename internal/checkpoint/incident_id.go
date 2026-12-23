// SPDX-License-Identifier: Apache-2.0

package checkpoint

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// maxNodeNameLength is the longest name Kubernetes gives an object.
const maxNodeNameLength = 253

// maxIncidentIDLength is the longest incident ID the controller makes:
// <class>-<node>-<8 hex digits>.
const maxIncidentIDLength = types.MaxClassLength + 1 + maxNodeNameLength + 1 + 8

// maxStoredIncidentIDLength bounds an ID that is looked up although this
// release does not make such IDs. rc.1 and rc.2 had no bound of their own, so
// it is only chosen far above what anyone would type as a fault class.
const maxStoredIncidentIDLength = 4096

var incidentIDCharacters = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// IsIncidentID says whether id has the form of the IDs this release makes.
// Anyone who may write a workload can write its annotations, so an ID read from
// one is checked before it is logged.
func IsIncidentID(id string) bool {
	return len(id) <= maxIncidentIDLength && incidentIDCharacters.MatchString(id)
}

// MayBeStoredIncidentID says whether a store may hold an incident with this ID.
// 1.0.0-rc.1 and rc.2 took any text as a fault class, and the class is part of
// the ID. So an ID that is not IsIncidentID can still be the ID of an incident,
// but only the store can tell: until it does, id is not trusted. It is logged
// in neither case.
func MayBeStoredIncidentID(id string) bool {
	return id != "" && len(id) <= maxStoredIncidentIDLength && utf8.ValidString(id) && !strings.Contains(id, "\x00")
}
