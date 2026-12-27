// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestPlanReadsConformance(t *testing.T) {
	storetest.PlanReads(t, openTestStore(t).Core)
}
