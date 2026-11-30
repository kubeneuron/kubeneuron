// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

// The controller finds the preview write with its audit entry on this store.
var _ store.ImpactPreviewStore = (*Store)(nil)

func TestDecisionAuditConformance(t *testing.T) {
	storetest.DecisionAudit(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}
