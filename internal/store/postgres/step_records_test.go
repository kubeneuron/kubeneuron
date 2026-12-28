// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestExecutedStepRecordsConformance(t *testing.T) {
	storetest.ExecutedStepRecords(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}

func TestReasonIsNoExecutedStepConformance(t *testing.T) {
	storetest.ReasonIsNoExecutedStep(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}

func TestLaterRowKeepsResolutionConformance(t *testing.T) {
	storetest.LaterRowKeepsResolution(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}
