// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

// The controller's gate finds the transactional write on the store it is given.
var _ safety.PauseAuditStore = (*Store)(nil)

func TestPauseAuditConformance(t *testing.T) {
	storetest.PauseAudit(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core }, nil)
}
