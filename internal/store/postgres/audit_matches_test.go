// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestAuditMatchesConformance(t *testing.T) {
	storetest.AuditMatches(t, openTestStore(t).Core)
}
