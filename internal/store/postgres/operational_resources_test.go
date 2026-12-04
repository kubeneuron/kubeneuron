// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestOperationalResourceConformance(t *testing.T) {
	storetest.OperationalResources(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
	storetest.OperationalTx(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}
