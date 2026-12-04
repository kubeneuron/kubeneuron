// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestActionLeaseConformance(t *testing.T) {
	open := func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core }
	storetest.ActionLeases(t, open)
	storetest.AcceleratorReports(t, open)
	storetest.EventOutbox(t, open)
}
